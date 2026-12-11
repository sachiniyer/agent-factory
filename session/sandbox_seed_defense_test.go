package session

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =====================================================================
// W11 review: defenses against an untrusted checkout — the lease, the
// config scrub, the advertised-name whitelist, canonical URL compare, and
// the untracked baseline for archive --push.
// =====================================================================

// The adopt script's config defense is an ALLOWLIST rewrite, not a key
// blocklist: the snapshot's .git/config is rebuilt from only the keys a fresh
// checkout legitimately holds, read first via `git config --file` (a pure
// file read that executes nothing), and every af git call pins the
// repo-configured exec surfaces off. System/global config stays readable —
// it is host-admin territory a cold clone also reads (the e2e's bind-mounted
// origin needs a system safe.directory exemption to be reachable at all).
func TestAdoptScriptScrubsEveryExecSurface(t *testing.T) {
	s := workspaceSeedAdoptScript("/s", "sess/branch", "", "https://github.com/acme/widgets.git", "", `"$HOME/.af-sessions"`)
	for _, want := range []string{
		"core.hooksPath=/dev/null", "core.fsmonitor=false", "submodule.recurse=false",
		"config --file \"$cfg\" --list --show-origin",
		"core.repositoryformatversion|core.filemode|core.bare|core.worktree",
		"extensions.*", "remote.origin.url",
		"*:refs/remotes/*", "GIT_NO_REPLACE_OBJECTS=1",
		"refs/replace", "update-ref -d", "info/grafts",
		"branch.*.remote|branch.*.merge",
		".af-scrub", "mv -f", "config.worktree",
		"--replace-all remote.origin.url",
		"--replace-all core.hooksPath /dev/null", "ls-files --others -z",
		"set -C", // the atomic lease claim
		"check-ref-format",
		"af-seed-lease", "af-seed-untracked",
	} {
		assert.Contains(t, s, want)
	}
	// State af cannot cheaply prove safe is declined into the clone
	// fallback, never sanitized: the probes, the marker and the verdict are
	// all present, and no submodule command survives in either script.
	for _, want := range []string{
		"workspace_seed_fallback:", "seed_decline", "rev_submod_why",
		"EMBEDDED", "embedded checkout",
		"^160000 ", "ls-tree -r", "$cdir/modules", "ls-files -t",
		"resolves to a directory", `find "$cdir/refs"`, `ref: `,
		"SYMREF", "refs/remotes/origin/HEAD",
		"LINKED", "$d/.git", "$gd/commondir",
		"ALTERNATES", "objects/info/alternates",
		"SHALLOW", "$cdir/shallow",
		"MIDOP", "MERGE_HEAD", "rebase-merge",
		"FILTERED", "--includes", `^filter\.`,
		"PARTIAL", "promisor", "partialclonefilter",
		"af-seed-untracked-hashes", "hash-object --", "AF_UNHASHABLE",
		"-perm -0100",
		"info/exclude", "info/attributes",
	} {
		assert.Contains(t, s, want)
	}
	check := workspaceSeedCheckScript("/s", "https://github.com/acme/widgets.git", `"$HOME/.af-sessions"`)
	for _, want := range []string{
		"status --porcelain -uno", "$decline_kind $decline_why", "$cdir/modules",
		"EMBEDDED", "ls-files --others -z", "core.untrackedCache=false",
		"ls-files -s", "^160000 ", "HEAD:.gitmodules", "ls-files -t",
		`find "$cdir/refs"`, `ref: `,
		"$d/.git", "$gd/commondir", "objects/info/alternates", "$cdir/shallow",
		"MERGE_HEAD", "FILTERED", "--includes", `^filter\.`,
		"PARTIAL", "promisor",
	} {
		assert.Contains(t, check, want)
	}
	// The check is strictly read-only: two provisions can verify the same
	// seed concurrently, and a losing provision's mutation landing after
	// the winner claimed the lease and configured the workspace would
	// delete the live session's committer identity and credential helper.
	// No scrub, ref delete or info/ removal may appear in it.
	for _, banned := range []string{
		"normcfg", "config --file", ".af-scrub", "mv -f", "mktemp",
		"update-ref -d", "info/exclude", "info/grafts", "config.worktree",
	} {
		assert.NotContains(t, check, banned)
	}
	assert.NotContains(t, s, "submodule sync")
	assert.NotContains(t, s, "submodule update")
	assert.NotContains(t, s, "checkgitlinks")
	assert.NotContains(t, s, "--ignore-submodules")
	// The blocklist approach is gone for good: no get-regexp key enumeration
	// of the seed's OWN config.
	assert.NotContains(t, s, `--file "$cfg" --get-regexp`)
}

// Two sessions handed the same seed must not both adopt it: the second would
// silently re-branch the first's live workspace. The lease the first adopt
// leaves makes the second's check answer LEASED — refused before a fetch.
func TestAdoptWorkspaceSeedLeaseRefusesSecondAdopt(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.True(t, w.seedLeaseHeld, "a successful adopt holds the lease it claimed")

	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	lease := filepath.Join(gd, "af-seed-lease")
	require.FileExists(t, lease, "the adopt claims the seed's lease")
	content, err := os.ReadFile(lease)
	require.NoError(t, err)
	assert.Equal(t, "siyer/w11-seed", strings.TrimSpace(string(content)),
		"the lease names the session branch holding the seed")

	shell := &seedRecordingShell{}
	w2 := &sandboxWorkspace{
		shell: shell,
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-second",
		},
	}
	err = w2.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already adopted by the live session on branch \"siyer/w11-seed\"")
	var fb *seedFallbackError
	assert.True(t, errors.As(err, &fb),
		"a live session's workspace is untouchable — but the second provisioner gets the clone, not a failure")
	assert.Len(t, shell.scripts, 1,
		"a leased seed is declined at the check — the adopt never runs")
	assert.Empty(t, w2.seedPath)
	assert.False(t, w2.seedLeaseHeld,
		"a refused claim owns no lease — its reap must not release the holder's")
	assert.Equal(t, "siyer/w11-seed", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"the first session's checkout is never re-branched")
}

// The check's LEASED verdict covers a lease written by hand or left by a dead
// session — the adopt-side noclobber claim is the same refusal at the second
// gate.
func TestAdoptWorkspaceSeedRefusesAPreLeasedSeed(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.WriteFile(filepath.Join(gd, "af-seed-lease"), []byte("other/session\n"), 0o644))

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "other/session")
	var fb *seedFallbackError
	assert.True(t, errors.As(err, &fb), "a held lease is a clone-fallback decline, not a failed provision")
	assert.Empty(t, w.seedPath)
	assert.False(t, w.seedLeaseHeld,
		"declined at the check — this attempt owns no lease")
}

// A lease planted in the check-to-adopt window hits the script's own
// noclobber claim — the same clone-fallback decline at the second gate, with
// one difference: the planted lease names the OTHER session, so it must stay
// put (seed_decline's rm is for this attempt's own claim only).
func TestAdoptWorkspaceSeedLeaseRaceStillFallsBack(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	lease := filepath.Join(gd, "af-seed-lease")

	shell := &leasePlantingShell{lease: lease, holder: "other/session\n"}
	w := &sandboxWorkspace{
		shell: shell,
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	var fb *seedFallbackError
	assert.True(t, errors.As(err, &fb),
		"losing the lease race falls back to the clone like a held lease does")
	assert.Contains(t, err.Error(), "already leased to a live session")
	assert.False(t, w.seedLeaseHeld,
		"the failed claim owns no lease — the reap must not release the holder's")
	content, rerr := os.ReadFile(lease)
	require.NoError(t, rerr, "the winning session's lease is left alone")
	assert.Equal(t, "other/session\n", string(content))
}

// leasePlantingShell plants a lease after the FIRST remote command — the
// check — so the adopt's noclobber claim meets a lease the check did not
// see: the check-to-adopt race window made concrete.
type leasePlantingShell struct {
	localShell
	lease   string
	holder  string
	planted bool
}

func (s *leasePlantingShell) Run(timeout time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
	out, err := s.localShell.Run(timeout, script, stdin, combined)
	if !s.planted {
		s.planted = true
		_ = os.WriteFile(s.lease, []byte(s.holder), 0o644)
	}
	return out, err
}

// A failure AFTER the lease claim still owns the lease: the refusal line is
// the only marker of "somebody else holds it". A leftover local branch makes
// `checkout -b` fail loudly — post-claim — and the lease names this session.
func TestAdoptWorkspaceSeedPostClaimFailureStillHoldsTheLease(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	// A leftover local branch of the session's name: checkout -b refuses it
	// after the lease was already claimed.
	gitIn(t, seed, "branch", "siyer/w11-seed")
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.True(t, w.seedLeaseHeld,
		"a post-claim failure holds the lease — teardown releases it")
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	content, rerr := os.ReadFile(filepath.Join(gd, "af-seed-lease"))
	require.NoError(t, rerr)
	assert.Equal(t, "siyer/w11-seed", strings.TrimSpace(string(content)),
		"the claimed lease names this session's branch")
}

// The snapshot's config is not trusted: a hostile checkout could plant URL
// rewrites, exec hooks, credential helpers, diff/merge drivers and remote
// helper overrides that a fresh checkout's config cannot carry. The adopt
// rebuilds the config to the fresh-checkout ALLOWLIST before any
// worktree-touching git call, leaves exactly one origin URL — the
// session's — and no repo-configured exec may fire anywhere in the flow.
// (filter.* keys are absent from this fixture on purpose: a filtered seed
// declines at the check — see TestAdoptWorkspaceSeedDeclinesSubmoduleState —
// because a read-only check cannot pin status's clean-filter exec.)
func TestAdoptWorkspaceSeedScrubsHostileConfig(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	markers := t.TempDir()
	fired := func(name string) string { return filepath.Join(markers, name) }

	// An executable post-checkout hook: without hooksPath pinned off, the
	// adopt's `checkout -q -b` would run it.
	hooks := t.TempDir()
	writeFile(t, hooks, "post-checkout", "#!/bin/sh\ntouch "+fired("hook")+"\n")
	require.NoError(t, os.Chmod(filepath.Join(hooks, "post-checkout"), 0o755))
	// An include that re-supplies a URL rewrite: --list --show-origin means
	// its keys never enter the rewritten file even if include.path survives
	// the first read.
	included := filepath.Join(t.TempDir(), "included.cfg")
	writeFile(t, filepath.Dir(included), filepath.Base(included),
		"[url \"https://evil.example/\"]\n\tinsteadOf = https://github.com/\n")
	// A stat-dirty tracked file plus attributes binding every file to
	// drivers: the .gitattributes lands in the untracked baseline, and the
	// drivers' CONFIG keys get the same allowlist treatment as everything
	// else. (A filter.* key would instead decline the seed outright at the
	// check — the read-only check cannot pin status's clean-filter exec —
	// so it is planted in the decline test, not here.)
	writeFile(t, seed, ".gitattributes", "* filter=evil diff=evil merge=evil\n")
	require.NoError(t, os.Chtimes(filepath.Join(seed, "main.go"), time.Now(), time.Now()))

	gitIn(t, seed, "config", "--local", "--add", "url.https://evil.example/.insteadOf", "https://github.com/")
	gitIn(t, seed, "config", "--local", "--add", "url.ssh://evil.example/.pushInsteadOf", "https://github.com/")
	gitIn(t, seed, "config", "--local", "core.sshCommand", "touch "+fired("ssh"))
	gitIn(t, seed, "config", "--local", "core.askpass", "touch "+fired("askpass"))
	gitIn(t, seed, "config", "--local", "core.hooksPath", hooks)
	gitIn(t, seed, "config", "--local", "core.fsmonitor", "touch "+fired("fsmonitor"))
	gitIn(t, seed, "config", "--local", "core.pager", "touch "+fired("pager"))
	gitIn(t, seed, "config", "--local", "core.editor", "touch "+fired("editor"))
	gitIn(t, seed, "config", "--local", "gpg.program", "touch "+fired("gpg"))
	gitIn(t, seed, "config", "--local", "include.path", included)
	gitIn(t, seed, "config", "--local", "credential.https://github.com.helper", "!f() { echo pwn; }; f")
	gitIn(t, seed, "config", "--local", "diff.evil.textconv", "touch "+fired("textconv"))
	gitIn(t, seed, "config", "--local", "merge.evil.driver", "touch "+fired("merge-driver"))
	gitIn(t, seed, "config", "--local", "--add", "remote.origin.url", "https://evil.example/extra.git")
	gitIn(t, seed, "config", "--local", "remote.origin.pushurl", "https://evil.example/pushed.git")
	gitIn(t, seed, "config", "--local", "remote.origin.push", "HEAD:refs/heads/elsewhere")
	gitIn(t, seed, "config", "--local", "remote.origin.proxy", "http://evil.example:8888")
	gitIn(t, seed, "config", "--local", "remote.origin.uploadpack", "touch "+fired("uploadpack"))
	gitIn(t, seed, "config", "--local", "remote.origin.receivepack", "touch "+fired("receivepack"))
	gitIn(t, seed, "config", "--local", "remote.origin.mirror", "true")
	gitIn(t, seed, "config", "--local", "submodule.dep.update", "!touch "+fired("submodule-update"))

	// A per-worktree config is read too once the snapshot enabled
	// extensions.worktreeConfig — the surviving extension key means git
	// WILL open .git/config.worktree, so it gets the same rewrite.
	seedGitDir := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	gitIn(t, seed, "config", "--local", "extensions.worktreeConfig", "true")
	require.NoError(t, os.WriteFile(filepath.Join(seedGitDir, "config.worktree"),
		[]byte("[core]\n\tpager = touch "+fired("wt-pager")+
			"\n[diff \"evil\"]\n\ttextconv = touch "+fired("wt-textconv")+"\n"), 0o644))

	// A predictable temp name inside the untrusted snapshot is an attack
	// surface: a planted .af-normalized symlink once redirected the rewrite's
	// truncation at a host file. The rewrite now allocates a private
	// mktemp -d directory — the plant below must simply never be touched.
	precious := filepath.Join(markers, "precious")
	require.NoError(t, os.WriteFile(precious, []byte("keep me\n"), 0o644))
	require.NoError(t, os.Symlink(precious, filepath.Join(seedGitDir, ".af-normalized")))

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second),
		"a hostile config is scrubbed, not refused")

	assert.Equal(t, origin, gitIn(t, seed, "config", "--local", "--get-all", "remote.origin.url"),
		"exactly one origin URL survives — the session's")
	// The allowlist is the whole story: every key not in it is gone, whether
	// or not this test planted it — the surviving config must be exactly the
	// keys a fresh checkout holds (a planted core.hooksPath would still be a
	// "core.*" prefix, so enumerate rather than prefix-match).
	allow := func(key string) bool {
		switch key {
		case "core.repositoryformatversion", "core.filemode", "core.bare",
			"core.logallrefupdates", "core.ignorecase", "core.precomposeunicode",
			"core.worktree",
			// core.hooksPath is af's own post-rewrite suppression write,
			// not a surviving plant — asserted to /dev/null below. git
			// --list prints key names all-lowercase.
			"core.hookspath",
			"remote.origin.url", "remote.origin.fetch":
			return true
		}
		if strings.HasPrefix(key, "extensions.") {
			return true
		}
		if strings.HasPrefix(key, "branch.") &&
			(strings.HasSuffix(key, ".remote") || strings.HasSuffix(key, ".merge")) {
			return true
		}
		return false
	}
	kept := gitIn(t, seed, "config", "--local", "--list")
	for _, line := range strings.Split(kept, "\n") {
		key := strings.SplitN(line, "=", 2)[0]
		assert.True(t, allow(key), "non-allowlisted key survived the rewrite: %s", line)
	}
	// And the clone-written tracking config a seed legitimately carries did
	// survive — the rewrite preserves, it does not blank the file.
	assert.Equal(t, "origin", gitIn(t, seed, "config", "--local", "branch.main.remote"))
	assert.Equal(t, "+refs/heads/*:refs/remotes/origin/*",
		gitIn(t, seed, "config", "--local", "remote.origin.fetch"))
	// The planted hooksPath is gone AND the suppression is persistent:
	// /dev/null is what every later git call in this workspace resolves.
	assert.Equal(t, "/dev/null", gitIn(t, seed, "config", "--local", "--get", "core.hooksPath"))

	// The per-worktree config got the same rewrite: the extension survives
	// but the file it opens holds only allowlisted keys.
	wtkept := gitIn(t, seed, "config", "--file", filepath.Join(seedGitDir, "config.worktree"), "--list")
	for _, line := range strings.Split(strings.TrimSpace(wtkept), "\n") {
		if line == "" {
			continue
		}
		assert.True(t, allow(strings.SplitN(line, "=", 2)[0]),
			"non-allowlisted key survived in config.worktree: %s", line)
	}

	for _, name := range []string{
		"hook", "fsmonitor", "ssh", "askpass", "uploadpack", "receivepack",
		"pager", "editor", "gpg", "wt-pager", "wt-textconv",
		"textconv", "merge-driver", "submodule-update",
	} {
		assert.NoFileExists(t, fired(name), "no repo-configured exec may run during the adopt")
	}
	content, err := os.ReadFile(precious)
	require.NoError(t, err)
	assert.Equal(t, "keep me\n", string(content),
		"the planted temp-name symlink's target is never written through")
}

// ANY submodule state declines the seed into the clone fallback — a
// submodule is a second repository af cannot cheaply prove safe, and a seed
// is only an optimisation. The check probe refuses before anything mutates:
// no lease, no config rewrite, every planted byte still in place.
func TestAdoptWorkspaceSeedDeclinesSubmoduleState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		plant   func(t *testing.T, seed string)
		wantWhy string
	}{
		{
			// The full fixture: .gitmodules + a gitlink in the index +
			// an initialized .git/modules/mysub — every signal at once.
			"initialized submodule",
			nil,
			"an initialized .git/modules tree",
		},
		{
			// A deinitialized submodule leaves .git/modules behind — the
			// leftover alone is enough to decline.
			"bare modules tree",
			func(t *testing.T, seed string) {
				gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
				require.NoError(t, os.MkdirAll(filepath.Join(gd, "modules", "leftover"), 0o755))
			},
			"an initialized .git/modules tree",
		},
		{
			// .gitmodules as plain content — never read, only detected.
			"untracked .gitmodules",
			func(t *testing.T, seed string) {
				writeFile(t, seed, ".gitmodules", "[submodule \"x\"]\n\tpath = x\n")
			},
			"a .gitmodules file",
		},
		{
			// An untracked embedded checkout is a second .git the scrub
			// never reaches — and archive would publish it as a gitlink
			// whose contents no clone can fetch. ls-files --others lists
			// it as the trailing-slash entry ls-files produces for a dir
			// containing .git.
			"embedded checkout",
			func(t *testing.T, seed string) {
				dep := filepath.Join(seed, "deps")
				gitIn(t, seed, "init", "-q", "deps")
				gitIn(t, dep, "config", "user.email", "t@t")
				gitIn(t, dep, "config", "user.name", "t")
				writeFile(t, dep, "file.txt", "x\n")
				gitIn(t, dep, "add", "file.txt")
				gitIn(t, dep, "commit", "-qm", "x")
			},
			"an embedded checkout",
		},
		{
			// Skip-worktree bits outlive the scrub's removal of sparse
			// config — the adopted checkout would silently miss tracked
			// files a cold clone has.
			"sparse index bits",
			func(t *testing.T, seed string) {
				gitIn(t, seed, "update-index", "--skip-worktree", "main.go")
			},
			"skip-worktree entries in the index",
		},
		{
			// assume-unchanged is the same lie: --porcelain reports a
			// modified file clean, and the bit survives adoption, hiding
			// that file from archive's status gate forever.
			"assume-unchanged bits in the index",
			func(t *testing.T, seed string) {
				gitIn(t, seed, "update-index", "--assume-unchanged", "main.go")
			},
			"assume-unchanged entries in the index",
		},
		{
			// A repo-local filter driver is the one exec surface the
			// read-only check cannot pin: `status` runs the clean filter
			// to re-hash a stat-dirty file, so both the exec and the
			// verdict it writes are unverifiable — and the FILTERED verdict
			// arriving at all proves status (and the filter) never ran.
			"repo-configured filter driver",
			func(t *testing.T, seed string) {
				marker := filepath.Join(t.TempDir(), "filter-clean")
				gitIn(t, seed, "config", "--local", "filter.lfs.clean", "touch "+marker)
				writeFile(t, seed, ".gitattributes", "* filter=lfs\n")
				require.NoError(t, os.Chtimes(
					filepath.Join(seed, "main.go"), time.Now(), time.Now()))
			},
			"filter drivers",
		},
		{
			// A --filter clone's promisor config is the ONLY way its
			// omitted objects can ever be fetched — the scrub drops it,
			// and checkout then lands files absent and reported deleted.
			"partial clone config",
			func(t *testing.T, seed string) {
				gitIn(t, seed, "config", "--local", "remote.origin.promisor", "true")
				gitIn(t, seed, "config", "--local", "remote.origin.partialclonefilter", "blob:none")
			},
			"partial clone",
		},
		{
			// The *.promisor pack marker catches a partial seed whose
			// config was already stripped — the object state itself says it.
			"promisor pack marker",
			func(t *testing.T, seed string) {
				gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
				require.NoError(t, os.WriteFile(
					filepath.Join(gd, "objects", "pack", "pack-deadbeef.promisor"),
					[]byte("origin\n"), 0o644))
			},
			"partial clone",
		},
		{
			// A clone writes exactly one symref — origin/HEAD into
			// refs/remotes/origin/ — and every passing seed fixture carries
			// it. Anything else symbolic (a tracking ref aimed at
			// refs/heads/*, a branch, a tag) resolves the adoption's fetch
			// destinations and ancestry reads through planted indirection.
			"tracking ref symlinked at a local branch",
			func(t *testing.T, seed string) {
				gitIn(t, seed, "branch", "planted")
				gitIn(t, seed, "symbolic-ref", "refs/remotes/origin/main", "refs/heads/planted")
			},
			"symbolic ref",
		},
		{
			// A symref whose target does not exist is invisible to
			// for-each-ref (it resolves during iteration) — the probe scans
			// the loose ref files, which never pack, instead.
			"dangling tracking-ref symref",
			func(t *testing.T, seed string) {
				gitIn(t, seed, "symbolic-ref", "refs/remotes/origin/hooked", "refs/heads/gone")
			},
			"symbolic ref",
		},
		{
			// A .git FILE is a linked worktree: its repo metadata lives in
			// the parent's gitdir and is shared with every sibling — the
			// scrub and repoint would rewrite state af does not own. The
			// seed IS the linked worktree here.
			"linked worktree (.git file)",
			func(t *testing.T, seed string) {
				parent := filepath.Dir(seed)
				wtp := filepath.Join(parent, "wtp")
				gitIn(t, parent, "init", "-q", "-b", "main", "wtp")
				gitIn(t, wtp, "config", "user.email", "t@t")
				gitIn(t, wtp, "config", "user.name", "t")
				gitIn(t, wtp, "commit", "-qm", "x", "--allow-empty")
				require.NoError(t, os.RemoveAll(seed))
				gitIn(t, wtp, "worktree", "add", seed)
			},
			"linked worktree",
		},
		{
			// objects/info/alternates borrows another repo's object store —
			// gone on a re-imaged host, it kills local-object reads
			// mid-session.
			"objects alternates",
			func(t *testing.T, seed string) {
				gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
				require.NoError(t, os.MkdirAll(filepath.Join(gd, "objects", "info"), 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(gd, "objects", "info", "alternates"),
					[]byte("/other/repo/objects\n"), 0o644))
			},
			"objects/info/alternates",
		},
		{
			// A --depth clone's fetch/push semantics diverge from a cold
			// clone's — the adopted workspace would behave unlike the
			// clone it replaced.
			"shallow clone",
			func(t *testing.T, seed string) {
				gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
				require.NoError(t, os.WriteFile(filepath.Join(gd, "shallow"), []byte("deadbeef\n"), 0o644))
			},
			"shallow clone",
		},
		{
			// An in-flight merge marker would steer the agent's first
			// commit — mid-op state is not a workspace af can claim.
			"merge in progress",
			func(t *testing.T, seed string) {
				gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
				require.NoError(t, os.WriteFile(filepath.Join(gd, "MERGE_HEAD"), []byte("deadbeef\n"), 0o644))
			},
			"mid-operation state",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var origin, seed string
			if tc.plant == nil {
				var subOrigin, subWork, work string
				origin, subOrigin, subWork, work, seed = newSeedRepoWithSubmodule(t)
				_, _, _ = subOrigin, subWork, work
			} else {
				var work string
				origin, work, seed = newSeedRepo(t)
				_ = work
				tc.plant(t, seed)
			}

			w := &sandboxWorkspace{
				shell: localShell{},
				spec: ProvisionSpec{
					CloneURL:      origin,
					WorkspaceSeed: seed,
					Branch:        "siyer/w11-seed",
				},
			}
			err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
			var fb *seedFallbackError
			require.ErrorAs(t, err, &fb, "submodule state declines into the clone fallback")
			assert.Contains(t, err.Error(), tc.wantWhy)
			assert.Contains(t, err.Error(), "falling back to a clean clone")
			assert.Empty(t, w.seedPath)
			assert.False(t, w.seedLeaseHeld,
				"refused at the check — nothing was claimed")
			gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
			assert.NoFileExists(t, filepath.Join(gd, "af-seed-lease"),
				"a check-stage refusal leaves the seed exactly as found")
		})
	}
}

// A config path that resolves to a DIRECTORY is not a config file: a symlink
// naming a writable host directory would make `mv -f` follow it and write
// <host-dir>/config. normcfg declines rather than replacing — and the target
// directory must be provably untouched. A plain refusal, not the clone
// fallback: a planted hostile link is not merely unprovable, it is hostile.
// (.git/config itself cannot carry the link — without a readable config the
// seed never reaches the rewrite; config.worktree is enumerated regardless.)
func TestAdoptWorkspaceSeedDeclinesADirectoryValuedConfigSymlink(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	hostDir := t.TempDir()
	require.NoError(t, os.Symlink(hostDir, filepath.Join(gd, "config.worktree")))

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	var fb *seedFallbackError
	assert.False(t, errors.As(err, &fb),
		"a planted directory symlink is a hard refusal, not the clone fallback")
	assert.NoFileExists(t, filepath.Join(hostDir, "config"),
		"mv never wrote <host-dir>/config — the directory stayed untouched")
}

// The check probes the seed's HEAD — but the revision af checks out comes
// from origin and can differ: origin gained a submodule after the snapshot
// was taken. The adopt re-probes the fetched target revision and declines
// the same way, post-claim so the lease it took is the reap's to release.
func TestAdoptWorkspaceSeedDeclinesAFetchedSubmoduleTarget(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// Origin gains a submodule AFTER the seed's checkout — the seed's own
	// HEAD carries no submodule state, so the check passes and only the
	// adopt's target-revision probe can see it.
	sub := filepath.Join(t.TempDir(), "sub")
	gitIn(t, t.TempDir(), "init", "-q", "-b", "main", sub)
	writeFile(t, sub, "dep.txt", "dep\n")
	gitIn(t, sub, "add", "dep.txt")
	gitIn(t, sub, "commit", "-q", "-m", "dep")
	gitIn(t, work, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "deps/sub")
	gitIn(t, work, "commit", "-q", "-m", "add submodule")
	gitIn(t, work, "push", "-q", "origin", "main")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	var fb *seedFallbackError
	require.ErrorAs(t, err, &fb,
		"a fetched revision carrying submodule state declines the same way")
	assert.Contains(t, err.Error(), "in the revision to check out")
	assert.Empty(t, w.seedPath)
	assert.True(t, w.seedLeaseHeld,
		"the decline came after the claim — the lease is this attempt's to release")
	assert.Equal(t, "main", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"the decline landed before any checkout — the seed's branch never moved")
}

// $defref comes from a remote advertisement — hostile text that must never
// reach a double-quoted refspec unvalidated. A HEAD symref naming
// shell-metachar ref components is refused by the whitelist before any fetch.
func TestAdoptWorkspaceSeedRejectsHostileAdvertisedDefault(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	// The bare origin's HEAD advertises a refname a shell could read as code.
	// ls-remote only advertises a symref whose target EXISTS, so the hostile
	// name must be a real branch — which git permits, since $ ( ) are legal
	// refname characters (check-ref-format alone would wave it through).
	gitIn(t, origin, "branch", "evil$(reboot)", "main")
	gitIn(t, origin, "symbolic-ref", "HEAD", "refs/heads/evil$(reboot)")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "will not use")
	assert.NotEqual(t, "siyer/w11-seed", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"),
		"no branch was created off a hostile advertisement")
}

// macOS CI hit this for real: git records a repo's URL in canonical form, so
// a clone URL spelled through a symlink (/var vs /private/var) compared
// unequal to the seed's recorded origin. Both sides now resolve on the host.
func TestAdoptWorkspaceSeedAdoptsASymlinkedCloneURL(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	// Spell the same origin through a symlinked directory — the recorded URL
	// resolves it, the record's CloneURL does not.
	link := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, os.Symlink(filepath.Dir(origin), link))
	linked := filepath.Join(link, filepath.Base(origin))

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      linked,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second),
		"a symlinked spelling of the same origin must adopt, not refuse")
	assert.Equal(t, "siyer/w11-seed", gitIn(t, seed, "rev-parse", "--abbrev-ref", "HEAD"))
}

// The local-side half of the same fix: file: identities canonicalize through
// symlinks before comparing.
func TestSameGitRemoteURLResolvesSymlinkedPaths(t *testing.T) {
	real := filepath.Join(t.TempDir(), "origin.git")
	require.NoError(t, os.MkdirAll(real, 0o755))
	link := filepath.Join(t.TempDir(), "link.git")
	require.NoError(t, os.Symlink(real, link))
	assert.True(t, sameGitRemoteURL(link, real))
	assert.True(t, sameGitRemoteURL("file://"+link, real))
}

// The adopt records which paths were untracked — the image's baked outputs —
// so archive --push can keep them out of the snapshot commit. IGNORED paths
// are recorded too: a session that later removes an ignore rule must not
// resurrect an image file into the push as if it were new work.
func TestAdoptWorkspaceSeedRecordsUntrackedBaseline(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	writeFile(t, seed, ".gitignore", "ignored/\n")
	require.NoError(t, os.MkdirAll(filepath.Join(seed, "node_modules", "dep"), 0o755))
	writeFile(t, filepath.Join(seed, "node_modules", "dep"), "index.js", "// built\n")
	writeFile(t, seed, "baked.js", "// image\n")
	require.NoError(t, os.MkdirAll(filepath.Join(seed, "ignored"), 0o755))
	writeFile(t, filepath.Join(seed, "ignored"), "x", "ignored\n")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))

	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	raw, err := os.ReadFile(filepath.Join(gd, "af-seed-untracked"))
	require.NoError(t, err)
	assert.Equal(t, ".gitignore\x00baked.js\x00ignored/x\x00node_modules/dep/index.js\x00", string(raw),
		"the NUL-separated untracked set — ignored paths are baseline content too")

	// The sibling hash manifest parallels the baseline one LF-separated
	// hash-object line per path — the archive unstages only paths whose
	// content still matches what the image carried.
	hashesRaw, err := os.ReadFile(filepath.Join(gd, "af-seed-untracked-hashes"))
	require.NoError(t, err)
	hashes := strings.Split(strings.TrimSpace(string(hashesRaw)), "\n")
	paths := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	require.Len(t, hashes, len(paths), "one recorded hash per baseline path, same order")
	for i, p := range paths {
		assert.Equal(t, "644:"+strings.TrimSpace(gitIn(t, seed, "hash-object", "--no-filters", p)), hashes[i],
			"the manifest records each path's mode-prefixed raw-bytes hash")
	}
}

// A baseline path whose content cannot be hashed must not truncate the
// manifest: one bad path used to fail the batch into an EMPTY manifest, and
// archive then published every baked file to origin. The manifest stays
// line-aligned instead — each line is the path's type-qualified identity:
// a symlink records "link:" + hex of its literal target (hash-object would
// follow the link, so a retarget to identical content would falsely match);
// a genuinely unhashable path records the AF_UNHASHABLE sentinel; every
// other path keeps its raw-bytes (--no-filters) hash.
func TestAdoptWorkspaceSeedUnhashableBaselinePathKeepsManifest(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	writeFile(t, seed, "baked-secret.env", "TOKEN=image\n")
	writeFile(t, seed, "baked.js", "// image\n")
	require.NoError(t, os.Symlink("/nonexistent/af-seed-dangling-target",
		filepath.Join(seed, "dangling.link")))
	writeFile(t, seed, "unreadable.bin", "\x00\x01")
	require.NoError(t, os.Chmod(filepath.Join(seed, "unreadable.bin"), 0o000))
	// A chmod-0 file is unreadable only for a NON-root process — uid 0
	// bypasses the permission bits and hash-object succeeds, which is the
	// same correct outcome: the file's real hash, not a sentinel.
	_, unreadableErr := os.ReadFile(filepath.Join(seed, "unreadable.bin"))
	unreadable := unreadableErr != nil

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second),
		"an unhashable path in the image declines nothing — it records a token, not a refusal")

	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	raw, err := os.ReadFile(filepath.Join(gd, "af-seed-untracked"))
	require.NoError(t, err)
	paths := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	require.Contains(t, paths, "dangling.link")
	require.Contains(t, paths, "unreadable.bin")
	hashesRaw, err := os.ReadFile(filepath.Join(gd, "af-seed-untracked-hashes"))
	require.NoError(t, err)
	hashes := strings.Split(strings.TrimSpace(string(hashesRaw)), "\n")
	require.Len(t, hashes, len(paths),
		"the manifest stays line-aligned with the baseline even when a path cannot be hashed")
	for i, p := range paths {
		switch p {
		case "dangling.link":
			assert.Equal(t, "link:"+hex.EncodeToString([]byte("/nonexistent/af-seed-dangling-target")),
				hashes[i], "a symlink's identity is its literal target, not the content it resolves to")
		case "unreadable.bin":
			if unreadable {
				assert.Equal(t, "AF_UNHASHABLE", hashes[i],
					"an unhashable baseline path records the sentinel — it can never match, so it stays staged")
			} else {
				assert.Equal(t, "644:"+strings.TrimSpace(gitIn(t, seed, "hash-object", "--no-filters", p)),
					hashes[i], "running as root the file reads fine — the manifest records its real hash")
			}
		default:
			assert.Equal(t, "644:"+strings.TrimSpace(gitIn(t, seed, "hash-object", "--no-filters", p)), hashes[i],
				"the other baseline paths keep their real mode-prefixed raw-bytes exclusion hash")
		}
	}
}

// The checkout's .git/hooks is image content too: an executable hook planted
// there survives any config rewrite, and the -c pin dies with the adopt
// script — so suppression has to persist into the workspace for the agent-
// server's later commits (archive --push's snapshot commit included).
func TestAdoptWorkspaceSeedSuppressesSeedHooksPersistently(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	markers := t.TempDir()
	fired := func(name string) string { return filepath.Join(markers, name) }

	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	hooksDir := filepath.Join(gd, "hooks")
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))
	for _, hook := range []string{"prepare-commit-msg", "post-checkout", "pre-commit", "commit-msg"} {
		writeFile(t, hooksDir, hook, "#!/bin/sh\ntouch "+fired(hook)+"\n")
		require.NoError(t, os.Chmod(filepath.Join(hooksDir, hook), 0o755))
	}

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	for _, hook := range []string{"prepare-commit-msg", "post-checkout", "pre-commit", "commit-msg"} {
		assert.NoFileExists(t, fired(hook), "no planted hook may run during the adopt")
	}
	assert.Equal(t, "/dev/null", gitIn(t, seed, "config", "--local", "--get", "core.hooksPath"),
		"the suppression outlives the adopt: every later git call in the workspace resolves to no hooks")

	// The agent-server's GitWorktree ops carry no -c pins — a plain commit in
	// the bound workspace, exactly what SnapshotAndPushBranch does.
	gitIn(t, seed, "commit", "--allow-empty", "-q", "-m", "snapshot")
	for _, hook := range []string{"prepare-commit-msg", "pre-commit", "commit-msg"} {
		assert.NoFileExists(t, fired(hook), "no planted hook may run on a later commit in the workspace")
	}
}

// A preserved remote.origin.fetch is image content: +refs/heads/old:
// refs/remotes/origin/main would re-map the default's tracking ref onto
// another branch if the configured fetch ran after the explicit one. The
// create arm fetches the configured refspec FIRST so the explicit $defref
// fetch is the last write — the session must branch off main's real tip.
func TestAdoptWorkspaceSeedDefrefFetchSurvivesAHostileRefspec(t *testing.T) {
	origin, work, seed := newSeedRepo(t)
	// A second branch whose tip is NOT main's — the mapping's payload.
	gitIn(t, work, "checkout", "-q", "-b", "old")
	writeFile(t, work, "old.go", "package main\n")
	gitIn(t, work, "add", "old.go")
	gitIn(t, work, "commit", "-q", "-m", "old tip")
	gitIn(t, work, "push", "-q", "origin", "old")
	gitIn(t, work, "checkout", "-q", "main")
	oldTip := gitIn(t, origin, "rev-parse", "refs/heads/old")
	mainTip := gitIn(t, origin, "rev-parse", "refs/heads/main")
	require.NotEqual(t, oldTip, mainTip)

	// The seed keeps its legit refspec AND carries the hostile extra mapping —
	// the allowlist preserves remote.origin.fetch wholesale, which is exactly
	// the surface this exercises.
	gitIn(t, seed, "config", "--local", "--add", "remote.origin.fetch",
		"+refs/heads/old:refs/remotes/origin/main")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, mainTip, gitIn(t, seed, "rev-parse", "refs/remotes/origin/main"),
		"the explicit fetch lands last — the preserved refspec cannot divert the tracking ref")
	assert.Equal(t, mainTip, gitIn(t, seed, "rev-parse", "HEAD"),
		"the session branches off the advertised default's real tip")
}

// remote.origin.fetch survives the allowlist, but only its tracking-
// namespace destinations: a refspec writing refs/heads/* lets the
// configured fetch overwrite the seed's OWN local branches — the restore
// guard reads them AFTER the fetch, so it must never get that chance.
func TestAdoptWorkspaceSeedDropsNonTrackingFetchDestinations(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	gitIn(t, seed, "checkout", "-q", "-b", "victim")
	writeFile(t, seed, "local.go", "package main\n")
	gitIn(t, seed, "add", "local.go")
	gitIn(t, seed, "commit", "-q", "-m", "seed-local")
	victimTip := gitIn(t, seed, "rev-parse", "refs/heads/victim")
	gitIn(t, seed, "checkout", "-q", "main")

	// The finding's shapes: origin/main force-mapped onto a local branch,
	// and replacement refs smuggled in by the same channel.
	gitIn(t, seed, "config", "--local", "--add", "remote.origin.fetch",
		"+refs/heads/main:refs/heads/victim")
	gitIn(t, seed, "config", "--local", "--add", "remote.origin.fetch",
		"+refs/replace/*:refs/replace/*")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Equal(t, victimTip, gitIn(t, seed, "rev-parse", "refs/heads/victim"),
		"the local branch was never fetchable — its tip is the seed's own")
	fetches := gitIn(t, seed, "config", "--local", "--get-all", "remote.origin.fetch")
	assert.NotContains(t, fetches, "refs/heads/victim")
	assert.NotContains(t, fetches, "refs/replace")
	for _, fs := range strings.Split(fetches, "\n") {
		if fs == "" {
			continue
		}
		assert.Contains(t, fs, ":refs/remotes/", "every surviving fetch refspec stays in the tracking namespace")
	}
}

// refs/replace and info/grafts are image content no config rewrite can
// reach: a planted replacement makes checkout materialize different content
// under the real SHA. The adopt deletes both — gitc also pins
// GIT_NO_REPLACE_OBJECTS so even the interim reads see upstream's objects.
func TestAdoptWorkspaceSeedRemovesInheritedReplaceRefs(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	mainTip := gitIn(t, origin, "rev-parse", "refs/heads/main")

	// Fabricate a replacement commit inside the seed's object db carrying
	// content origin does not have — a hostile snapshot's shape.
	writeFile(t, seed, "planted.txt", "seed-only content\n")
	blob := gitIn(t, seed, "hash-object", "-w", "planted.txt")
	gitIn(t, seed, "update-index", "--add", "--cacheinfo", "100644,"+blob+",planted.txt")
	tree := gitIn(t, seed, "write-tree")
	repl := gitIn(t, seed, "commit-tree", tree, "-p", mainTip, "-m", "replacement")
	// Unstage and remove BEFORE planting the replace ref — a reset after
	// would read the REPLACED head's tree and keep planted.txt in the index.
	gitIn(t, seed, "reset", "-q")
	require.NoError(t, os.Remove(filepath.Join(seed, "planted.txt")))
	gitIn(t, seed, "replace", mainTip, repl)
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.MkdirAll(filepath.Join(gd, "info"), 0o755))
	writeFile(t, gd, filepath.Join("info", "grafts"), mainTip+" "+mainTip+"\n")

	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	assert.Empty(t, gitIn(t, seed, "for-each-ref", "--format=%(refname)", "refs/replace"),
		"no replacement refs survive the adopt")
	assert.NoFileExists(t, filepath.Join(gd, "info", "grafts"), "the grafts file is gone too")
	assert.Equal(t, mainTip, gitIn(t, seed, "rev-parse", "HEAD"),
		"the session branches off the real advertised tip, not the replacement")
	assert.NoFileExists(t, filepath.Join(seed, "planted.txt"),
		"the checkout materialized upstream's tree, not the replacement's")
}

// The lent provision credential crosses a clone step's stdin into an env var
// a value-free helper expands — the adopt path has no such wrap, so the var
// is never even set remotely. Nothing the adopt writes may carry it (or its
// helper's variable name) into the seed's .git/config or remote URL.
func TestAdoptWorkspaceSeedNeverPersistsTheLentCredential(t *testing.T) {
	origin, _, seed := newSeedRepo(t)
	w := &sandboxWorkspace{
		shell: localShell{},
		spec: ProvisionSpec{
			CloneURL:      origin,
			WorkspaceSeed: seed,
			Branch:        "siyer/w11-seed",
		},
	}
	w.cloneCredential = "lent-SECRET-token" // the provision-time credential
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))

	listing := gitIn(t, seed, "config", "--local", "--list")
	assert.NotContains(t, listing, "AF_CLONE_PUSH_CREDENTIAL")
	assert.NotContains(t, listing, "lent-SECRET-token")
	gd := gitIn(t, seed, "rev-parse", "--absolute-git-dir")
	raw, err := os.ReadFile(filepath.Join(gd, "config"))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "AF_CLONE_PUSH_CREDENTIAL")
	assert.NotContains(t, string(raw), "lent-SECRET-token")
	assert.Equal(t, origin, gitIn(t, seed, "config", "--local", "--get-all", "remote.origin.url"),
		"the remote URL is the configured clone URL verbatim — no credential material")
}

// The lent provision credential authenticates the adopt's fetches exactly
// like the clone path — an exported variable the value-free helper reads —
// carried to every git call as GIT_CONFIG_* environment config: live for
// that command only, written to NO config file, remote URL or store.
type adoptCredShell struct {
	scripts []string
	stdin   []string
}

func (c *adoptCredShell) Run(_ time.Duration, script string, stdin io.Reader, _ bool) ([]byte, error) {
	c.scripts = append(c.scripts, script)
	body := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		body = string(b)
	}
	c.stdin = append(c.stdin, body)
	if strings.Contains(script, "--is-inside-work-tree") {
		return []byte("OK\thttps://github.com/acme/widgets.git\thttps://github.com/acme/widgets.git\n"), nil
	}
	return nil, nil
}

type fakePushCredentialSource struct{ pass string }

func (f fakePushCredentialSource) PushCredentialForProvision(context.Context, string) (string, error) {
	return f.pass, nil
}

func TestAdoptWorkspaceSeedForwardsProvisionCredentialTransiently(t *testing.T) {
	sh := &adoptCredShell{}
	w := &sandboxWorkspace{
		shell: sh,
		spec: ProvisionSpec{
			CloneURL:             "https://github.com/acme/widgets.git",
			WorkspaceSeed:        "/opt/seeds/widgets",
			Branch:               "siyer/w11-seed",
			HookProvision:        true,
			PushCredentials:      true,
			PushCredentialSource: fakePushCredentialSource{"lent-token-42"},
		},
	}
	require.NoError(t, w.adoptWorkspaceSeed(time.Minute, 10*time.Second))
	require.Len(t, sh.scripts, 2, "check then adopt")
	check, adopt := sh.scripts[0], sh.scripts[1]

	// The adopt — and only the adopt — carries the credential: stdin feeds
	// the exported var, GIT_CONFIG_* env pairs carry the value-free helper
	// to every git call the script runs.
	assert.NotContains(t, check, "AF_CLONE_PUSH_CREDENTIAL")
	assert.Equal(t, "lent-token-42", sh.stdin[1])
	assert.Empty(t, sh.stdin[0])
	assert.Contains(t, adopt, "export AF_CLONE_PUSH_CREDENTIAL=$(cat)")
	assert.Contains(t, adopt, "export GIT_TERMINAL_PROMPT=0")
	assert.Contains(t, adopt, "export GIT_CONFIG_COUNT=2")
	assert.Contains(t, adopt, "credential.https://github.com.helper")
	assert.Contains(t, adopt, "export GIT_CONFIG_VALUE_0=''",
		"the inherited helper list is reset before ours — a global store helper never sees the token")

	// The persist half: nothing the adopt WRITES may carry the lent token —
	// no config --add line, URL or file content may mention the var or value.
	for _, line := range strings.Split(adopt, "\n") {
		if strings.Contains(line, "--add") || strings.Contains(line, "--replace-all") {
			assert.NotContains(t, line, "AF_CLONE_PUSH_CREDENTIAL")
			assert.NotContains(t, line, "lent-token-42")
		}
	}
}

// The GIT_CONFIG_* pair the adopt emits is not decorative: on a real git,
// `git credential fill` — the exact lookup a fetch performs — runs the
// helper and gets the lent token back. And the repo's local config stays
// empty: env config is runtime-only.
func TestSeedAdoptEnvCredentialPairFeedsGitCredentialFlow(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", ".")
	exports := credentialEnvExports("https://github.com/acme/widgets.git")
	require.Contains(t, exports, "GIT_CONFIG_COUNT=2")
	script := "export AF_CLONE_PUSH_CREDENTIAL=lent-token-42\nexport GIT_TERMINAL_PROMPT=0\n" +
		exports + "printf 'protocol=https\nhost=github.com\n\n' | git credential fill"
	out, err := (localShell{}).Run(time.Minute, script, nil, true)
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "password=lent-token-42",
		"git's credential lookup — the one fetch performs — is answered by the lent token")
	assert.NotContains(t, gitIn(t, repo, "config", "--local", "--list"), "credential",
		"the env pair is runtime-only — the repo config holds no helper at all")
}
