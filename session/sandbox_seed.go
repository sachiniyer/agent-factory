package session

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/session/git"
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
//	LEASED <b>   — a live session on branch <b> already adopted this seed
//	NOORIGIN     — a work tree with no origin remote
//	DIRTY        — tracked or staged changes; untracked files do not count
//	OK <u> [<u>] — a clean, writable work tree; the last fields are the seed's
//	              origin URL and this session's clone URL, each resolved to its
//	              canonical path on the host when it names a directory (a
//	              symlinked /var must compare equal to its /private/var target)
//
// A verdict other than OK refuses the provision: a seed is the provisioner's
// promise of a pristine snapshot checkout, so anything unexpected — a dirty
// tree, a different origin, a path the user cannot write, a live sibling
// session — means something is wrong on the host, and refusing beats adopting
// it. Git's own diagnostics go to stderr, which the caller folds into the
// error rather than discarding.
//
// The adopt script then claims the seed's single-session lease, scrubs the
// repo-local config the snapshot carried (the checkout is not trusted — see
// the script comments), repoints origin at the session's clone URL, fetches
// it in place — with an explicit refspec for the archived branch on a
// restore, so a --single-branch seed whose fetch config names only its
// snapshot branch still materializes it — checks out the session's branch —
// created from the default-branch head on a fresh create, resumed at its
// archived commit on a restore — records the untracked set for archive --push,
// and updates submodules when the checkout has them. Untracked build outputs
// (node_modules, dist, …) are never touched: they are what makes the seed
// worth adopting.

// workspaceSeedGitcDef is the shell function af's git in the seed runs
// through: the checkout's repo-local config is not trusted, so hooksPath and
// fsmonitor are pinned off for every call (no repo-configured exec may fire)
// and submodule recursion is pinned off (a fetch/checkout/status must never
// descend into a submodule worktree on its own — the explicit submodule
// commands below carry their own flags). -c propagates through
// GIT_CONFIG_PARAMETERS into submodule children. System and global config
// are NOT dropped: they are the host admin's own layer — outside the
// checkout the threat model distrusts — and legitimate hosts carry real
// configuration there (safe.directory exemptions for bind-mounted mirrors,
// corporate CAs, proxies, url.*.insteadOf mirrors) that the cold clone this
// adopt replaces would read exactly the same way; the -c pins still outrank
// every layer for the exec surfaces they name.
const workspaceSeedGitcDef = `gitc() { GIT_NO_REPLACE_OBJECTS=1 git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c submodule.recurse=false -C "$d" "$@"; }
`

// workspaceSeedConfigScrub first refuses any registered submodule whose .git
// pointer leaves the seed's own git dir, then rewrites EVERY config git can
// read inside the seed to ONLY the keys a fresh checkout legitimately holds.
// A blocklist cannot win here — filter.*.clean/smudge, diff.*.textconv,
// merge.*.driver, core.pager, core.editor, gpg.program, url.*.insteadOf,
// include*, credential.*.helper, remote.*.uploadpack/receivepack/proxy/
// pushurl/push and more all reach exec or redirect surfaces af's
// fetch/checkout/status/submodule calls will hit — so the config is rebuilt
// instead of audited, and not just the top one: status descends into
// initialized submodules (and recursive submodule commands always do), so
// every config under $cdir/modules and every config.worktree gets the same
// treatment. `git config --file --list` is a pure file read: it executes
// nothing, and --show-origin lets only entries that came FROM that file
// survive (include-supplied keys can never enter the rewrite).
// submodule.*.update/ignore are deliberately absent — update may name a shell
// command. core.worktree stays: a relocated gitdir (a submodule's modules/
// entry, a linked worktree's) needs it to find its checkout back.
const workspaceSeedConfigScrub = `cdir=$(gitc rev-parse --git-common-dir 2>/dev/null)
case "$cdir" in /*) ;; *) cdir="$d/$cdir";; esac
preal=$(cd "$d" && pwd -P)
creal=$(cd "$cdir" && pwd -P)
# A registered submodule's .git FILE is a pointer — af's recursive submodule
# commands and status's descent read the config it names, so it must resolve
# under the common git dir whose configs the rewrite below normalizes. A
# pointer outside — or an embedded .git directory, whose config is equally
# unnormalized — would hand an unscrubbed exec surface to both.
checkgitlinks() {
  [ -f "$1/.gitmodules" ] || return 0
  # name-only first, then a --get per name: the value could hold spaces a
  # key<space>value split would mangle, and IFS must stay unset so a space in
  # the submodule's own name does not truncate the key.
  gitc config --file "$1/.gitmodules" --name-only --get-regexp '^submodule\..*\.path$' 2>/dev/null |
  while IFS= read -r key; do
    [ -n "$key" ] || continue
    name=${key#submodule.}; name=${name%.path}
    rel=$(gitc config --file "$1/.gitmodules" --get "submodule.$name.path" 2>/dev/null) || continue
    [ -n "$rel" ] || continue
    case $rel in /*|'..'|../*|*/../*|*/..)
      echo "workspace_seed: submodule path escapes the checkout: $rel"; exit 1 ;;
    esac
    rp=$(cd "$1/$rel" 2>/dev/null && pwd -P) || continue
    case $rp in "$preal"/*) ;; *)
      echo "workspace_seed: submodule $rel resolves outside the checkout — declining"; exit 1 ;;
    esac
    gf="$rp/.git"
    [ -e "$gf" ] || [ -L "$gf" ] || continue
    if [ -d "$gf" ] && [ ! -L "$gf" ]; then
      echo "workspace_seed: submodule $rel is an embedded repo, not an absorbed checkout — declining"; exit 1
    fi
    if [ -L "$gf" ]; then
      tgt=$(cd -- "$gf" 2>/dev/null && pwd -P)
    else
      tgt=$(sed -n 's/^gitdir:[[:space:]]*//p' "$gf" | sed -n '1p')
      case $tgt in /*) ;; *) tgt="$rp/$tgt";; esac
      tgt=$(cd -- "$tgt" 2>/dev/null && pwd -P)
    fi
    case $tgt in "$creal"|"$creal/"*) ;; *)
      echo "workspace_seed: $gf resolves outside the checkout's git dir — declining"; exit 1 ;;
    esac
    checkgitlinks "$rp" || exit 1
  done
}
checkgitlinks "$d" || exit 1
# The rewrite, over every config file git can reach: the common one, a
# per-worktree config.worktree (the main worktree's sits beside it; a linked
# worktree's lives under $cdir/worktrees/<name>/), and every initialized
# submodule's config under $cdir/modules. A symlinked config's read is still
# a pure file read, and mv replaces the link itself with a regular file.
normcfg() {
  cfg="$1"
  [ -f "$cfg" ] || [ -L "$cfg" ] || return 0
  cfgdir=${cfg%/*}
  if [ ! -w "$cfgdir" ]; then
    echo "workspace_seed: cannot normalize $cfg — its directory is not writable; declining"; return 1
  fi
  # The replacement is written inside a fresh private (0700) mktemp -d
  # directory — created inside the config's own directory so the mv is a
  # same-filesystem atomic rename. Neither the dir nor the file inside it
  # has a name the snapshot could have pre-planted: a predictable
  # .af-normalized would have let a planted symlink redirect the
  # truncation at a host file.
  newdir=$(mktemp -d "$cfgdir/.af-scrub.XXXXXX") || return 1
  newcfg="$newdir/config"
  git config --file "$cfg" --list --show-origin 2>/dev/null | \
  while IFS="$(printf '\t')" read -r src kv; do
    [ "$src" = "file:$cfg" ] || continue
    case "$kv" in *=*) v=${kv#*=};; *) v=true;; esac
    case "${kv%%=*}" in
      remote.origin.fetch)
        # Only tracking-namespace destinations survive. A refspec whose DST
        # is outside refs/remotes/* — refs/heads/* overwriting the seed's own
        # local branches (the session branch the restore guard reads AFTER a
        # fetch), refs/replace/* smuggling replacement objects in — is not a
        # shape a fresh checkout writes and is dropped outright.
        case "$v" in *:refs/remotes/*)
          gitc config --file "$newcfg" --add "remote.origin.fetch" "$v" ;;
        esac ;;
      core.repositoryformatversion|core.filemode|core.bare|core.worktree|\
core.logallrefupdates|core.ignorecase|core.precomposeunicode|\
extensions.*|remote.origin.url|\
branch.*.remote|branch.*.merge|submodule.*.url|submodule.*.active)
        gitc config --file "$newcfg" --add "${kv%%=*}" "$v" ;;
    esac
  done
  # No allowlisted keys at all still means a (empty) normalized config —
  # gitc --add only creates the file when something survived.
  [ -f "$newcfg" ] || : > "$newcfg"
  if mv -f "$newcfg" "$cfg"; then
    rmdir "$newdir"
  else
    rm -f "$newcfg"; rmdir "$newdir"; return 1
  fi
}
{
  printf '%s\n' "$cdir/config" "$cdir/config.worktree"
  if [ -d "$cdir/worktrees" ]; then
    find "$cdir/worktrees" -name 'config.worktree' \( -type f -o -type l \) -print
  fi
  if [ -d "$cdir/modules" ]; then
    find "$cdir/modules" -name config \( -type f -o -type l \) -print
  fi
} | while IFS= read -r cfg; do
  normcfg "$cfg" || { echo "workspace_seed: could not normalize $cfg — declining"; exit 1; }
done || exit 1
# Replace refs and grafts are not config keys — no rewrite reaches them, and
# a planted refs/replace/<sha> makes every read (this probe, the checkout,
# the agent's own git calls for the life of the workspace) materialize
# different content under the real SHA. A fresh clone has none, so delete
# them outright; GIT_NO_REPLACE_OBJECTS in gitc already covers the interim
# and the fetch-destination filter above keeps new ones out.
gitc for-each-ref --format='%(refname)' refs/replace 2>/dev/null | \
while IFS= read -r rr; do
  [ -z "$rr" ] && continue
  gitc update-ref -d "$rr" || exit 1
done || { echo "workspace_seed: could not drop inherited replace refs — declining"; exit 1; }
rm -f "$cdir/info/grafts"
`

// workspaceSeedLeaseRefusal is the adopt script's claim-stage refusal line —
// the ONLY line that distinguishes "another session holds the lease" from a
// post-claim failure. adoptWorkspaceSeed greps for it to decide whether this
// attempt owns the lease its teardown may later release.
const workspaceSeedLeaseRefusal = "the seed is already leased to a live session; refusing to re-branch its workspace"

// workspaceSeedCheckScript reports the one-line verdict described above.
// Every git call runs through gitc (hooks, fsmonitor and submodule
// recursion pinned off), and the config is rewritten to the allowlist before `status`
// or any worktree-touching git call runs — a planted filter.*.clean would
// execute on the status itself otherwise.
func workspaceSeedCheckScript(seed, cloneURL string) string {
	return fmt.Sprintf(
		`d=%s
if [ ! -e "$d" ]; then echo MISSING; exit 0; fi
if [ ! -d "$d" ]; then echo NOTDIR; exit 0; fi
%sif ! gitc rev-parse --is-inside-work-tree >/dev/null 2>&1; then echo NOTREPO; exit 0; fi
root=$(gitc rev-parse --show-toplevel 2>/dev/null)
if [ -z "$root" ] || [ "$root" != "$(cd "$d" && pwd -P)" ]; then echo "NOTROOT $root"; exit 0; fi
gd=$(gitc rev-parse --absolute-git-dir 2>/dev/null)
cdir=$(gitc rev-parse --git-common-dir 2>/dev/null)
case "$cdir" in /*) ;; *) cdir="$d/$cdir";; esac
if [ ! -w "$d" ] || [ -z "$gd" ] || [ ! -w "$gd" ] || [ -z "$cdir" ] || [ ! -w "$cdir" ]; then echo NOWRITE; exit 0; fi
if [ -f "$gd/%s" ]; then echo "LEASED $(cat "$gd/%s" 2>/dev/null)"; exit 0; fi
%sif ! gitc remote get-url origin >/dev/null 2>&1; then echo NOORIGIN; exit 0; fi
# --ignore-submodules=dirty: the probe never scans submodule worktree
# content (the rewrite above already removed every exec surface a descend
# could hit, but there is no reason to stat it), while a recorded gitlink
# whose HEAD drifted still reads as dirt.
if [ -n "$(gitc status --porcelain -uno --ignore-submodules=dirty)" ]; then echo DIRTY; exit 0; fi
# A URL that names a directory resolves to its canonical path right here on
# the host, so a path crossing a symlink (/var to /private/var, a linked
# checkout dir) compares equal to the same directory spelled differently.
canonurl() {
  (
    cd "$d" || exit 0
    case "$1" in
      file://*) p=${1#file://}; if [ -d "$p" ]; then cd "$p" && printf 'file://%%s\n' "$(pwd -P)"; else printf '%%s\n' "$1"; fi ;;
      *) if [ -d "$1" ]; then cd "$1" && pwd -P; else printf '%%s\n' "$1"; fi ;;
    esac
  )
}
printf 'OK\t%%s\t%%s\n' "$(canonurl "$(gitc remote get-url origin)")" "$(canonurl %s)"`,
		shellQuote(seed), workspaceSeedGitcDef, git.SeedLeaseFileName, git.SeedLeaseFileName,
		workspaceSeedConfigScrub, shellQuote(cloneURL))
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
	if verdict == "OK" || strings.HasPrefix(verdict, "OK ") || strings.HasPrefix(verdict, "OK\t") {
		// The last two tab-separated fields are the canonicalized URLs the
		// script resolved on the host; an older/one-field answer compares
		// against the spec's clone URL as-is.
		parts := strings.Split(strings.TrimSpace(verdict[len("OK"):]), "\t")
		origin := strings.TrimSpace(parts[0])
		want := w.spec.CloneURL
		if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
			want = strings.TrimSpace(parts[1])
		}
		if !sameGitRemoteURL(origin, want) {
			return fmt.Errorf("workspace_seed %q is a checkout of %q, not this session's origin %q; refusing to adopt it",
				seed, origin, want)
		}
		return nil
	}
	if strings.HasPrefix(verdict, "LEASED") {
		if holder := strings.TrimSpace(strings.TrimPrefix(verdict, "LEASED")); holder != "" {
			return fmt.Errorf("workspace_seed %q is already adopted by the live session on branch %q — a seed serves one concurrent session; refusing to re-branch its workspace",
				seed, holder)
		}
		return fmt.Errorf("workspace_seed %q is already adopted by a live session — a seed serves one concurrent session; refusing to re-branch its workspace",
			seed)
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

// workspaceSeedAdoptScript claims the seed's lease, scrubs the untrusted
// repo-local config, points origin at the session's clone URL — same
// repository, but the transport and credentials af was configured for — then
// fetches it and checks out the session's branch. On a restore the branch is
// the one archive pushed: a seed that already holds it locally keeps it when
// it matches origin's tip and fast-forwards to origin's tip when it is
// strictly behind — but a local tip containing work origin does not is
// refused, because deleting a commit the snapshot claims is the session's
// would lose work af cannot see. On a fresh create the branch is created at
// the default-branch head, and a leftover local branch of that name makes
// checkout fail loudly rather than attach to state from a different session.
func workspaceSeedAdoptScript(seed, branch, restoreBranch, cloneURL, persistCmd string) string {
	d := shellQuote(seed)
	b := shellQuote(branch)
	u := shellQuote(cloneURL)
	// The preamble both arms share: claim the lease, then rebuild the
	// snapshot's config to the allowlist before the first fetch or checkout
	// touches it.
	preamble := fmt.Sprintf(`set -e
cd %s
d=%s
# Every git command af runs in the seed goes through gitc: the checkout is
# the provisioner's and its config is NOT trusted, so hooksPath and fsmonitor
# are pinned off for the whole adopt — no repo-configured exec fires here or
# in the submodule children (-c propagates through GIT_CONFIG_PARAMETERS).
# The host's system/global config is honored as a cold clone honors it —
# safe.directory exemptions, CAs and proxies live there, outside the
# untrusted checkout — while the checkout's own config is rebuilt below.
%sgd=$(gitc rev-parse --absolute-git-dir)
# The lease is claimed BEFORE anything else is touched: two sessions handed
# the same seed would each re-branch the other's live workspace without it.
# noclobber makes the create atomic — a second claim fails outright, so the
# check-to-adopt window cannot admit two adopters. The holder is this
# session's branch; teardown (and the daemon-side reap on a failed
# provision) releases it only when the file names that branch.
( set -C; printf '%%s\n' %s > "$gd/%s" ) 2>/dev/null || {
  echo "%s" >&2
  exit 1
}
# Rebuild the config to the allowlist BEFORE the first fetch/checkout —
# the check already rewrote it, but the check-to-adopt window lets a hostile
# host re-plant keys, so the rewrite is idempotent and repeated.
%s# Exactly one origin URL — the session's configured one, what a fresh
# checkout's origin would hold: the snapshot's url value survived the
# allowlist but may spell a transport the session's credentials cannot
# answer.
gitc config --local --replace-all remote.origin.url %s
# Suppress the checkout's own hooks PERSISTENTLY, not just for this script:
# .git/hooks is image content — an executable prepare-commit-msg in the
# snapshot would otherwise run as the remote user on every later commit in
# the bound workspace (archive --push's snapshot commit included), which no
# config rewrite can stop. /dev/null is never a directory, so this resolves
# to "no hooks" for every git call in the workspace forever after — the same
# state a fresh clone's sample-only hooks dir is in.
gitc config --local --replace-all core.hooksPath /dev/null
`, d, d, workspaceSeedGitcDef, b, git.SeedLeaseFileName, workspaceSeedLeaseRefusal, workspaceSeedConfigScrub, u)
	if persistCmd != "" {
		// Same credential-helper persistence the clone writes (#5571 W2.6),
		// re-added AFTER the scrub so it is the only helper in the file: the
		// fetches below and any later pushes authenticate against the
		// environment's GitHub credentials. Only the GitHub URL form gets it.
		preamble += persistCmd + "\n"
	}
	// The shared tail both arms end with: record the untracked baseline for
	// archive --push, then update submodules as a warning, never a refusal.
	epilogue := fmt.Sprintf(`
# Record what the image carried untracked — the baked build outputs —
# so archive --push can keep them out of the snapshot commit instead of
# publishing them (and any baked secrets) to origin. NO --exclude-standard:
# an ignored .env is image content too, and a session that later edits the
# ignore rules must not resurrect it into the push as if it were new work.
gitc ls-files --others -z > "$gd/%s"
# A checked-out gitlink commit may name a URL the snapshot's submodule
# config predates — sync before updating, or update asks the old remote for
# a ref only the new one has. Both are best effort on purpose, matching the
# fresh-checkout path that never inits submodules at all: an unreachable
# submodule remote must not refuse an adoption a cold checkout would have
# survived.
if [ -f .gitmodules ]; then
  gitc submodule sync --recursive || echo "warning: submodule sync failed; the snapshot's submodule state is kept" >&2
  gitc submodule update --init --recursive || echo "warning: submodule update failed; the snapshot's submodule state is kept" >&2
fi`, git.SeedUntrackedBaselineName)
	if restoreBranch != "" {
		return preamble + fmt.Sprintf(`# The rest of origin under the snapshot's own refspec — best effort, and
# FIRST: the snapshot's fetch config is image content, so a preserved refspec
# like +refs/heads/old:refs/remotes/origin/<branch> would map some other
# branch onto the session branch's tracking ref. It must run before the
# explicit fetch below — that fetch decides what origin/<branch> means, and
# its forced refspec makes last write win. A renamed-away branch still dies
# the configured fetch harmlessly: the explicit fetch is what restores need.
# Never recurse into submodules: the snapshot's cached submodule URLs may not
# carry the new gitlinks, so recursion aborts under set-e before sync can
# correct it — update below fetches them after.
gitc fetch --no-recurse-submodules origin 2>/dev/null || true
# Fetch ONLY the archived branch, by explicit refspec — the same shape
# fetchRestoreBranch uses for fresh checkouts. REQUIRED and last, so no
# preserved refspec can overwrite the tracking ref it lands.
if ! gitc fetch --no-recurse-submodules origin "+refs/heads/%s:refs/remotes/origin/%s" 2>/dev/null; then
  echo "the archived branch %s is not on origin; cannot restore into the seed" >&2
  exit 1
fi
# Fully qualified refs in every comparison: a snapshot could carry a tag
# with the session branch's name, and unqualified revs would resolve to the
# tag — passing or failing the ancestry check on the wrong commit.
if gitc rev-parse -q --verify "refs/heads/%s" >/dev/null 2>&1; then
  if [ "$(gitc rev-parse "refs/heads/%s")" = "$(gitc rev-parse "refs/remotes/origin/%s")" ]; then
    gitc checkout -q %s
  elif gitc merge-base --is-ancestor "refs/heads/%s" "refs/remotes/origin/%s"; then
    gitc checkout -q -B %s "refs/remotes/origin/%s"
  else
    echo "the seed's branch %s has commits origin/%s does not contain; refusing to overwrite them" >&2
    exit 1
  fi
else
  gitc checkout -q -b %s "refs/remotes/origin/%s"
fi`,
			// Bare command arguments take the shell-quoted name; operands
			// already inside double quotes take it plain.
			branch, branch,
			branch,
			branch,
			branch, branch,
			b,
			branch, branch,
			b, branch,
			branch, branch,
			b, branch) + epilogue
	}
	return preamble + fmt.Sprintf(`# Resolve the session branch's base from the remote's CURRENTLY advertised
# HEAD, fetched by explicit refspec — before anything touches the snapshot's
# own fetch config, which a --single-branch seed narrows to a branch origin
# may have renamed away since; a configured-refspec fetch first would die
# on the dead ref. The fetch that produces the base is REQUIRED — if no
# fetch can reach origin, the tracking refs are unverifiably stale and must
# not quietly authorize the session (a cold checkout would fail loudly here).
defref=$(gitc ls-remote --symref origin HEAD 2>/dev/null | sed -n 's/^ref: refs\/heads\/\([^[:space:]]*\).*/\1/p' | head -n1)
if [ -n "$defref" ]; then
  # The advertised name is remote-controlled text interpolated into ref
  # arguments below — it must be a plain portable branch name AND a legal
  # ref. The charset test alone lets ".." through, and check-ref-format
  # alone lets shell metachars through ($ is a legal ref char), so it takes
  # both before the name reaches a double-quoted refspec.
  case "$defref" in
    ''|*[!A-Za-z0-9._/-]*)
      echo "origin advertised a default-branch name af will not use: $defref" >&2
      exit 1 ;;
  esac
  if ! gitc check-ref-format "refs/heads/$defref"; then
    echo "origin advertised a default-branch name that is not a valid ref: $defref" >&2
    exit 1
  fi
  # the rest of origin under the snapshot's own refspec — best effort, and
  # FIRST for the same reason as the restore arm: a preserved refspec could
  # map another branch onto origin/$defref, so it must run before the
  # explicit fetch that decides the default's tracking ref
  gitc fetch --no-recurse-submodules origin 2>/dev/null || true
  if ! gitc fetch --no-recurse-submodules origin "+refs/heads/$defref:refs/remotes/origin/$defref" 2>/dev/null; then
    echo "cannot fetch origin's advertised default $defref into the seed" >&2
    exit 1
  fi
  # the origin/HEAD a fresh checkout writes — fetch alone never updates it
  gitc symbolic-ref refs/remotes/origin/HEAD "refs/remotes/origin/$defref" 2>/dev/null || true
elif ! gitc fetch --no-recurse-submodules origin 2>/dev/null; then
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
base=$(gitc rev-parse -q --verify refs/remotes/origin/HEAD 2>/dev/null || \
  gitc rev-parse -q --verify refs/remotes/origin/main 2>/dev/null || \
  gitc rev-parse -q --verify refs/remotes/origin/master 2>/dev/null || true)
if [ -z "$base" ]; then
  echo "the seed's origin has no default branch to create %s from" >&2
  exit 1
fi
gitc checkout -q -b %s "$base"`,
		branch, b) + epilogue
}

// adoptWorkspaceSeed verifies the record's pre-seeded checkout on the
// provisioned host and, when it passes, claims the seed's lease, fetches
// origin, and checks out the session's branch in it. On success the
// workspace's path is the seed's, so the agent-server and every later step
// run against the adopted checkout. Any refusal — missing, relative,
// unwritable, not a work tree, a different origin, uncommitted changes, a
// live sibling session's lease — aborts the provision; the check-stage
// verdicts run before anything in the seed is modified, so a seed refused
// there is left exactly as found. An ADOPT-stage failure is different: the
// lease, the rewritten origin, and the config scrub have already landed —
// see docs/remote-hooks.md for the mutation contract.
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
	out, err := w.shell.Run(shortTimeout, workspaceSeedCheckScript(seed, w.spec.CloneURL), nil, false)
	if err != nil {
		return fmt.Errorf("checking workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	if err := w.workspaceSeedCheckVerdict(seed, string(out)); err != nil {
		return err
	}
	// On a restore the checkout is the archived ref the checkpoint recorded
	// (equal to spec.Branch on every path that reaches here); on a create it is
	// the daemon-named session branch the agent-server will be told --branch.
	checkout := w.spec.Branch
	if w.spec.RestoreBranch != "" {
		checkout = w.spec.RestoreBranch
	}
	w.provisionCredential()
	adoptScript := workspaceSeedAdoptScript(seed, checkout, w.spec.RestoreBranch, w.spec.CloneURL,
		gitPersistCredentialCommand(w.spec.CloneURL, seed))
	if w.cloneCredential != "" {
		// The adopt's fetches authenticate exactly like the clone path — see
		// credentialEnvExports for the transient mechanism.
		adoptScript = credentialEnvExports(w.spec.CloneURL) + adoptScript
	}
	script, stdin := w.credentialedGitScript(adoptScript)
	out, err = w.shell.Run(cloneTimeout, script, stdin, true)
	if err != nil {
		// The claim is the script's first mutation and its ONLY refusal that
		// leaves the lease in somebody else's hands: a failure carrying the
		// refusal line never claimed, but any other failure got past the
		// noclobber create — the lease names this session, and the reap must
		// be allowed to release it.
		w.seedLeaseHeld = !strings.Contains(string(out), workspaceSeedLeaseRefusal)
		return fmt.Errorf("adopting workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	w.seedLeaseHeld = true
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
// which repository the path names, not a cosmetic suffix. A path that
// resolves through symlinks takes its target's identity — /var and
// /private/var spell the same directory, and a clone URL written through a
// linked component names the same repository the seed recorded. Best effort:
// a path that cannot be resolved keeps its raw identity, so a missing path
// never matches a sibling it merely spells similarly.
func fileRemoteIdentity(path string) string {
	p := strings.TrimRight(path, "/")
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return "file:" + p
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
