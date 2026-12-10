package session

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// Adopting a pre-seeded workspace (#5571 W11): when provision_cmd's record
// carries "workspace_seed", the clone that would normally create the session's
// workspace is replaced by verifying and adopting the checkout the provisioned
// host already holds — a snapshot's copy of the project with its dependencies
// installed and its builds done. Everything downstream of the workspace step
// (repo-local git identity, the agent-server, hooks) then runs in the seed
// exactly as it would in the clone.
//
// The two scripts below run over the provisioned host's ssh session.
//
// The check prints ONE verdict line on stdout:
//
//	MISSING      — the path does not exist
//	NOTDIR       — the path exists but is not a directory
//	NOTREPO      — not a git working tree (includes a bare repo and a .git leaf)
//	NOTROOT <r>  — inside a work tree but not at its root <r>
//	NOWRITE      — the ssh user cannot write the checkout or its git metadata
//	NOORIGIN     — a work tree with no origin remote
//	DIRTY        — tracked or staged changes; untracked files do not count
//	OK <url>     — a clean, writable work tree whose origin is <url>
//
// A verdict other than OK refuses the provision: a seed is the provisioner's
// promise of a pristine snapshot checkout, so anything unexpected — a dirty
// tree, a different origin, a path the user cannot write — means something is
// wrong on the host, and refusing beats adopting it. Git's own diagnostics go
// to stderr, which the caller folds into the error rather than discarding.
//
// The adopt script then points the seed's origin at the session's clone URL
// — verification only proved the two name the same repository, and the seed
// may carry a different transport spelling (ssh where the session is https);
// fetching and pushing through cloneURL is what a fresh clone's origin would
// do, so the persisted credential helper and any configured tokens apply —
// fetches it in place — with an explicit refspec for the archived branch on a
// restore, so a --single-branch seed whose fetch config names only its
// snapshot branch still materializes it — checks out the session's branch —
// created from the default-branch head on a fresh create, resumed at its
// archived commit on a restore — and updates submodules when the checkout has
// them. Untracked build outputs (node_modules, dist, …) are never touched:
// they are what makes the seed worth adopting.

// workspaceSeedCheckScript reports the one-line verdict described above.
func workspaceSeedCheckScript(seed string) string {
	return fmt.Sprintf(
		`d=%s
if [ ! -e "$d" ]; then echo MISSING; exit 0; fi
if [ ! -d "$d" ]; then echo NOTDIR; exit 0; fi
if ! git -C "$d" rev-parse --is-inside-work-tree >/dev/null 2>&1; then echo NOTREPO; exit 0; fi
root=$(git -C "$d" rev-parse --show-toplevel 2>/dev/null)
if [ -z "$root" ] || [ "$root" != "$(cd "$d" && pwd -P)" ]; then echo "NOTROOT $root"; exit 0; fi
gd=$(git -C "$d" rev-parse --absolute-git-dir 2>/dev/null)
if [ ! -w "$d" ] || [ -z "$gd" ] || [ ! -w "$gd" ]; then echo NOWRITE; exit 0; fi
if ! git -C "$d" remote get-url origin >/dev/null 2>&1; then echo NOORIGIN; exit 0; fi
if [ -n "$(git -C "$d" status --porcelain -uno)" ]; then echo DIRTY; exit 0; fi
echo "OK $(git -C "$d" remote get-url origin)"`,
		shellQuote(seed))
}

// workspaceSeedCheckVerdict turns a check run's stdout into a refusal, or nil
// when the verdict is OK and the seed's origin is this session's own.
func (w *sandboxWorkspace) workspaceSeedCheckVerdict(seed, out string) error {
	verdict := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) != "" {
			verdict = strings.TrimSpace(line)
		}
	}
	if strings.HasPrefix(verdict, "OK ") {
		origin := strings.TrimSpace(strings.TrimPrefix(verdict, "OK "))
		if !sameGitRemoteURL(origin, w.spec.CloneURL) {
			return fmt.Errorf("workspace_seed %q is a checkout of %q, not this session's origin %q; refusing to adopt it",
				seed, origin, w.spec.CloneURL)
		}
		return nil
	}
	if strings.HasPrefix(verdict, "NOTROOT") {
		if root := strings.TrimSpace(strings.TrimPrefix(verdict, "NOTROOT")); root != "" {
			return fmt.Errorf("workspace_seed %q is inside the checkout rooted at %q — it must name the checkout's root, not a subdirectory", seed, root)
		}
		return fmt.Errorf("workspace_seed %q is inside a git work tree but not at its root — it must name the checkout's root", seed)
	}
	switch verdict {
	case "MISSING":
		return fmt.Errorf("workspace_seed %q does not exist on the provisioned host", seed)
	case "NOTDIR":
		return fmt.Errorf("workspace_seed %q is not a directory", seed)
	case "NOTREPO":
		return fmt.Errorf("workspace_seed %q is not a git working tree", seed)
	case "NOWRITE":
		return fmt.Errorf("workspace_seed %q is not writable by the ssh user", seed)
	case "NOORIGIN":
		return fmt.Errorf("workspace_seed %q has no origin remote to compare against this session's %q",
			seed, w.spec.CloneURL)
	case "DIRTY":
		return fmt.Errorf("workspace_seed %q has uncommitted changes; a seed must be a pristine checkout, so a dirty one is refused rather than discarded",
			seed)
	}
	return fmt.Errorf("the provisioned host's answer about workspace_seed %q was not understood: %q", seed, out)
}

// workspaceSeedAdoptScript repoints the seed's origin at the session's clone
// URL — same repository, but the transport and credentials af was configured
// for, not whatever spelling the snapshot happened to record — then fetches
// it and checks out the session's branch. On a restore the branch is the one
// archive pushed: a seed
// that already holds it locally keeps it when it matches origin's tip and
// fast-forwards to origin's tip when it is strictly behind — but a local tip
// containing work origin does not is refused, because deleting a commit the
// snapshot claims is the session's would lose work af cannot see. On a fresh
// create the branch is created at the default-branch head, and a leftover
// local branch of that name makes checkout fail loudly rather than attach to
// state from a different session.
func workspaceSeedAdoptScript(seed, branch, restoreBranch, cloneURL string) string {
	d := shellQuote(seed)
	b := shellQuote(branch)
	u := shellQuote(cloneURL)
	if restoreBranch != "" {
		return fmt.Sprintf(`set -e
cd %s
# The seed's origin names the same repository but may carry a different
# transport than the session's configured URL (ssh where the session is
# https, with no ssh key to fetch it). Point it at that URL — exactly what
# a fresh clone's origin would hold — before fetching, and drop any pushurl
# the snapshot carried: set-url touches only the fetch URL, while pushes are
# this session's business.
git remote set-url origin %s
git config --unset-all remote.origin.pushurl 2>/dev/null || true
# Fetch ONLY the archived branch, by explicit refspec — the same shape
# fetchRestoreBranch uses for fresh clones. The snapshot's own fetch config
# may name a branch origin has renamed away, and a configured-refspec fetch
# first would die on the dead ref before this branch could be fetched.
if ! git fetch --no-recurse-submodules origin "+refs/heads/%s:refs/remotes/origin/%s" 2>/dev/null; then
  echo "the archived branch %s is not on origin; cannot restore into the seed" >&2
  exit 1
fi
# The rest of origin under the snapshot's own refspec — best effort, for
# the same reason: a renamed-away branch is the seed's own quirk, not a
# reason to refuse. Never recurse into submodules: the snapshot's cached
# submodule URLs may not carry the new gitlinks, so recursion aborts under
# set-e before sync can correct it — update below fetches them after.
git fetch --no-recurse-submodules origin 2>/dev/null || true
# Fully qualified refs in every comparison: a snapshot could carry a tag
# with the session branch's name, and unqualified revs would resolve to the
# tag — passing or failing the ancestry check on the wrong commit.
if git rev-parse -q --verify "refs/heads/%s" >/dev/null 2>&1; then
  if [ "$(git rev-parse "refs/heads/%s")" = "$(git rev-parse "refs/remotes/origin/%s")" ]; then
    git checkout -q %s
  elif git merge-base --is-ancestor "refs/heads/%s" "refs/remotes/origin/%s"; then
    git checkout -q -B %s "refs/remotes/origin/%s"
  else
    echo "the seed's branch %s has commits origin/%s does not contain; refusing to overwrite them" >&2
    exit 1
  fi
else
  git checkout -q -b %s "refs/remotes/origin/%s"
fi
# A checked-out gitlink commit may name a URL the snapshot's submodule
# config predates — sync before updating, or update asks the old remote
# for a ref only the new one has.
if [ -f .gitmodules ]; then git submodule sync --recursive; git submodule update --init --recursive; fi`,
			// Bare command arguments take the shell-quoted name; operands
			// already inside double quotes take it plain.
			d, u,
			branch, branch,
			branch,
			branch,
			branch, branch,
			b,
			branch, branch,
			b, branch,
			branch, branch,
			b, branch)
	}
	return fmt.Sprintf(`set -e
cd %s
# The seed's origin names the same repository but may carry a different
# transport than the session's configured URL — repoint it at that URL
# before fetching, matching a fresh clone's origin — and drop any pushurl
# the snapshot carried, which set-url leaves untouched.
git remote set-url origin %s
git config --unset-all remote.origin.pushurl 2>/dev/null || true
# Resolve the session branch's base from the remote's CURRENTLY advertised
# HEAD, fetched by explicit refspec — before anything touches the snapshot's
# own fetch config, which a --single-branch seed narrows to a branch origin
# may have renamed away since; a configured-refspec fetch first would die
# on the dead ref. The fetch that produces the base is REQUIRED — if no
# fetch can reach origin, the tracking refs are unverifiably stale and must
# not quietly authorize the session (a cold clone would fail loudly here).
defref=$(git ls-remote --symref origin HEAD 2>/dev/null | sed -n 's/^ref: refs\/heads\/\([^[:space:]]*\).*/\1/p' | head -n1)
if [ -n "$defref" ]; then
  if ! git fetch --no-recurse-submodules origin "+refs/heads/$defref:refs/remotes/origin/$defref" 2>/dev/null; then
    echo "cannot fetch origin's advertised default $defref into the seed" >&2
    exit 1
  fi
  # the origin/HEAD a fresh clone writes — fetch alone never updates it
  git symbolic-ref refs/remotes/origin/HEAD "refs/remotes/origin/$defref" 2>/dev/null || true
  # the rest of origin under the snapshot's own refspec — best effort:
  # a renamed-away branch is the seed's quirk, not a reason to refuse
  git fetch --no-recurse-submodules origin 2>/dev/null || true
elif ! git fetch --no-recurse-submodules origin 2>/dev/null; then
  # no HEAD advertisement to fetch explicitly — the configured fetch IS
  # the required one
  echo "cannot reach origin; refusing to adopt the seed" >&2
  exit 1
fi
# --no-recurse-submodules on every fetch: cached submodule URLs may not
# carry the new gitlinks, so recursion aborts under set-e before sync can
# correct it — update below fetches them after.
# Qualified refs only: an unqualified origin/HEAD would resolve a
# seed-local tag or branch of that name ahead of the remote-tracking ref
# the fetch just refreshed, silently branching the session off wrong work.
base=$(git rev-parse -q --verify refs/remotes/origin/HEAD 2>/dev/null || \
  git rev-parse -q --verify refs/remotes/origin/main 2>/dev/null || \
  git rev-parse -q --verify refs/remotes/origin/master 2>/dev/null || true)
if [ -z "$base" ]; then
  echo "the seed's origin has no default branch to create %s from" >&2
  exit 1
fi
git checkout -q -b %s "$base"
if [ -f .gitmodules ]; then git submodule sync --recursive; git submodule update --init --recursive; fi`,
		d, u, branch, b)
}

// adoptWorkspaceSeed verifies the record's pre-seeded checkout on the
// provisioned host and, when it passes, fetches origin and checks out the
// session's branch in it. On success the workspace's path is the seed's, so
// the agent-server and every later step run against the adopted checkout.
// Any refusal — missing, relative, unwritable, not a work tree, a different
// origin, uncommitted changes — aborts the provision; nothing in the seed is
// modified before the checks pass, so a refused seed is left exactly as found.
func (w *sandboxWorkspace) adoptWorkspaceSeed(cloneTimeout, shortTimeout time.Duration) error {
	seed := w.spec.WorkspaceSeed
	// Absolute and exactly what it claims to be: starts with "/", holds no
	// backslash (a separator spelling the remote shell would honor but the
	// check's quoting would not), and is already clean — so "//x" (POSIX
	// gives a leading double-slash an implementation-defined meaning),
	// "/a/./b", "/a/../b", "/a//b" and a trailing "/" are all refused rather
	// than adopted under a path af normalized away.
	if len(seed) < 2 || seed[0] != '/' || seed[1] == '/' || seed[1] == '\\' ||
		strings.Contains(seed, "\\") || filepath.Clean(seed) != seed {
		return fmt.Errorf("workspace_seed %q is not a clean absolute path on the provisioned host", seed)
	}
	out, err := w.shell.Run(shortTimeout, workspaceSeedCheckScript(seed), nil, false)
	if err != nil {
		return fmt.Errorf("checking workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	if err := w.workspaceSeedCheckVerdict(seed, string(out)); err != nil {
		return err
	}
	// Same credential-helper persistence the clone writes after it finishes
	// (#5571 W2.6): the fetch below and any later pushes authenticate against
	// the environment's GitHub credentials. Only for the GitHub form; other
	// origins keep the credentials the seed's own remote implies.
	if cmd := gitPersistCredentialCommand(w.spec.CloneURL, seed); cmd != "" {
		if out, err := w.shell.Run(shortTimeout, cmd, nil, true); err != nil {
			return fmt.Errorf("persisting the environment credential for workspace_seed %q on the remote failed: %s: %w",
				seed, strings.TrimSpace(string(out)), err)
		}
	}
	// On a restore the checkout is the archived ref the checkpoint recorded
	// (equal to spec.Branch on every path that reaches here); on a create it is
	// the daemon-named session branch the agent-server will be told --branch.
	checkout := w.spec.Branch
	if w.spec.RestoreBranch != "" {
		checkout = w.spec.RestoreBranch
	}
	out, err = w.shell.Run(cloneTimeout,
		workspaceSeedAdoptScript(seed, checkout, w.spec.RestoreBranch, w.spec.CloneURL), nil, true)
	if err != nil {
		return fmt.Errorf("adopting workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	w.seedPath = seed
	return nil
}

// sameGitRemoteURL reports whether two remote URLs name the same repository
// after normalization — scheme and user-info dropped (the ssh and https
// spellings of one GitHub repo are the same repo), scp-style (host:path) and
// bare local paths covered. For HOSTED spellings ".git" and "/" suffixes fold,
// since they change nothing about which repository the URL reaches; for a
// filesystem path they do NOT — /srv/repo and /srv/repo.git can be two
// repositories, and folding them would authorize adopting the wrong checkout.
// Two URLs that normalize to nothing never match: an unclassifiable answer
// cannot authorize adopting a checkout.
func sameGitRemoteURL(a, b string) bool {
	na, nb := normalizeGitRemoteURL(a), normalizeGitRemoteURL(b)
	return na != "" && na == nb
}

// normalizeGitRemoteURL reduces a git remote URL to a comparable "host/path"
// identity, or "" for an input it cannot classify.
func normalizeGitRemoteURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	if strings.Contains(u, "://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return ""
		}
		if parsed.Scheme == "file" {
			// file:///path/to/repo.git — the path IS the identity, ".git"
			// included: it distinguishes one checkout from its neighbour.
			return fileRemoteIdentity(parsed.Path)
		}
		if parsed.Host == "" {
			return ""
		}
		return strings.ToLower(parsed.Host) + "/" + trimRemoteSuffixes(strings.TrimPrefix(parsed.Path, "/"))
	}
	// scp form [user@]host:path — no "/" may precede the ":", or it is a bare
	// path like /repo.git or ./x:y that a colon test would misread as a host.
	if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") {
		host := u[:i]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		return strings.ToLower(host) + "/" + trimRemoteSuffixes(u[i+1:])
	}
	// A bare local path is the same identity class as file://.
	return fileRemoteIdentity(u)
}

// fileRemoteIdentity is the normalized identity of a filesystem remote path:
// trailing slashes fold, but ".git" stays — on a filesystem it is part of
// which repository the path names, not a cosmetic suffix.
func fileRemoteIdentity(path string) string {
	if p := strings.TrimRight(path, "/"); p != "" {
		return "file:" + p
	}
	return ""
}

// trimRemoteSuffixes drops the spellings that do not change which repository
// a HOSTED URL names: trailing slashes and a terminal ".git". Filesystem
// paths go through fileRemoteIdentity instead — there the suffix means a
// different directory.
func trimRemoteSuffixes(path string) string {
	for {
		t := strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
		if t == path {
			return path
		}
		path = t
	}
}
