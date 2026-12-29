package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// The Go side of seed adoption (#5571 W11): verify the provisioned host's
// pre-seeded checkout, adopt it when it passes, and fall back to the cold
// clone when it declines — a seed is only an optimisation. The shell the
// check and adopt run on the remote host, the verdict vocabulary those
// scripts answer with, and the lease-release fragment all live in
// sandbox_seed_scripts.go.

// seedFallbackError is a seed refusal that falls back to the cold clone: the
// seed's state could not be cheaply proven safe (today: ANY submodule
// state, or a sparse index), and a seed is only an optimisation — the clone
// the record would have produced anyway is always the safe answer. The
// caller distinguishes it from a hard refusal with errors.As.
type seedFallbackError struct {
	seed   string
	reason string
}

func (e *seedFallbackError) Error() string {
	return fmt.Sprintf("workspace_seed %q: %s; falling back to a clean clone", e.seed, e.reason)
}

// workspaceSeedFallbackMarker is the adopt script's stderr prefix for a
// decline that falls back to the clone — the post-check window's equivalent
// of the check's SUBMODULE verdict (seed state planted after the check, or
// submodule state the fetched target revision carries). Other declines stay
// hard failures.
const workspaceSeedFallbackMarker = "workspace_seed_fallback:"

// seedFromBundle streams spec.SeedBundlePath into the session dir and fetches
// spec.SeedRefs from it as local refs of the cloned workspace (W7.9). A no-op
// when no bundle was given, so every ordinary create is unchanged.
func (w *sandboxWorkspace) seedFromBundle(timeout time.Duration) error {
	if w.spec.SeedBundlePath == "" {
		return nil
	}
	if len(w.spec.SeedRefs) == 0 {
		return fmt.Errorf("seeding the remote workspace: a bundle was given with no refs to fetch")
	}
	f, err := os.Open(w.spec.SeedBundlePath)
	if err != nil {
		return fmt.Errorf("seeding the remote workspace: %w", err)
	}
	defer f.Close()
	dst := w.SeedBundlePath()
	if out, err := w.shell.Run(timeout, "cat > "+shellQuote(dst), f, true); err != nil {
		return fmt.Errorf("streaming the seed bundle to the remote failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	args := make([]string, 0, len(w.spec.SeedRefs))
	for _, ref := range w.spec.SeedRefs {
		args = append(args, shellQuote(ref+":"+ref))
	}
	// git refuses to fetch into the branch a non-bare repo has checked out, and
	// the clone has the origin's default branch checked out — the very branch a
	// session working on it brings (#5685). When the clone's HEAD is born, detach
	// HEAD first: the clone was made a moment ago and is clean, so this moves
	// nothing on disk, and the session's worktree is created later by the
	// agent-server on its own branch.
	//
	// An unborn HEAD (empty origin) needs the --update-head-ok spelling: git
	// treats an unborn branch as occupied, so a plain fetch into it is refused
	// outright. But that is NOT the "no checkout to protect" case an earlier
	// comment claimed — if the seed brings the very branch HEAD is unborn on
	// (the #5685 case), the fetch "borns" it: HEAD comes to point at the seeded
	// commit while the index and worktree still reflect the empty pre-seed
	// state, and the branch is left checked out in the clone's own tree. The
	// downstream `git worktree add <branch>` (session/git/worktree_ops.go) is
	// then refused with "'<branch>' is already used by worktree at
	// '.../workspace'", and the staged deletions the stale index shows mean a
	// later commit in the clone silently empties the branch. So after that
	// fetch, apply the same detach + reset cleanup the born arm gets — but ONLY
	// once HEAD is actually born: seeding a non-matching branch leaves HEAD
	// unborn, where `checkout --detach` fails ("You are on a branch yet to be
	// born") and the pre-seed state is already correct. `reset --hard` resyncs
	// the index/worktree to the seeded commit, clearing the phantom staged
	// deletions, and detaching frees the branch for the agent-server's later
	// `worktree add`.
	ws := shellQuote(w.WorkspacePath())
	script := fmt.Sprintf(
		"if git -C %[1]s rev-parse -q --verify HEAD >/dev/null; then git -C %[1]s checkout -q --detach && git -C %[1]s fetch %[2]s %[3]s; "+
			"else git -C %[1]s fetch --update-head-ok %[2]s %[3]s && if git -C %[1]s rev-parse -q --verify HEAD >/dev/null; then git -C %[1]s checkout -q --detach && git -C %[1]s reset -q --hard; fi; "+
			"fi && rm -f %[2]s",
		ws, shellQuote(dst), strings.Join(args, " "))
	if out, err := w.shell.Run(timeout, script, nil, true); err != nil {
		return fmt.Errorf("seeding the remote workspace from the move bundle failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// overlayMoveWorktree creates a moved session's linked worktree on its branch
// and lays the snapshot's uncommitted work over it (#8656), then marks it
// adopted so the agent-server binds it and starts no agent of its own. A no-op
// unless the spec carries a move overlay.
func (w *sandboxWorkspace) overlayMoveWorktree(timeout time.Duration) error {
	if w.spec.MoveOverlay == "" {
		return nil
	}
	wt := w.SessionDir + "/" + moveWorktreeSubdir
	script := fmt.Sprintf("git -C %s worktree add -q %s %s && cd %s && { %s\n}",
		shellQuote(w.WorkspacePath()), shellQuote(wt), shellQuote(w.spec.Branch), shellQuote(wt), w.spec.MoveOverlay)
	if out, err := w.shell.Run(timeout, script, nil, true); err != nil {
		return fmt.Errorf("creating the moved session's worktree on the sandbox failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	w.adoptedWorktree = wt
	return nil
}

// SeedBundlePath is where the seed bundle is staged inside the session dir.
func (w *sandboxWorkspace) SeedBundlePath() string { return w.SessionDir + "/seed.bundle" }

// provisionWorkspace gives the session its workspace: the adopted seed when
// provision_cmd named one and it verifies, the cold clone otherwise — and
// the cold clone TOO when the seed declines, since a seed is only an
// optimisation: state af cannot cheaply prove safe never fails the provision
// or gets sanitized piecemeal; it falls back with a one-line reason in the
// log. The lease acquisition fact is carried either way, so the reap
// releases only what this attempt actually claimed.
func (p *sandboxProvisioner) provisionWorkspace(w *sandboxWorkspace) error {
	if w.spec.WorkspaceSeed == "" {
		return w.cloneWorkspace(sshProvisionStepTimeout, sshShortStepTimeout)
	}
	if err := w.adoptWorkspaceSeed(sshProvisionStepTimeout, sshShortStepTimeout); err != nil {
		p.seedLeaseHeld = w.seedLeaseHeld
		var fb *seedFallbackError
		if !errors.As(err, &fb) {
			return err
		}
		log.WarningLog.Printf("sandbox provision: %v", err)
		return w.cloneWorkspace(sshProvisionStepTimeout, sshShortStepTimeout)
	}
	p.seedLeaseHeld = w.seedLeaseHeld
	return nil
}

// WorkspacePath is the session workspace's location: the clone inside the
// session directory, or the adopted seed's own path when provision_cmd named
// one — the seed IS the workspace, not a staging area to copy out of.
func (w *sandboxWorkspace) WorkspacePath() string {
	if w.seedPath != "" {
		return w.seedPath
	}
	return w.SessionDir + "/" + sshWorkspaceSubdir
}

// seedLeaseBranchOf is the branch this attempt's adoption lease names — the
// session branch on a create, the archived one on a restore. Persisted in
// the cleanup record so a restarted reap can still satisfy the lease's
// content guard; the in-memory field covers the restored-record path.
func (p *sandboxProvisioner) seedLeaseBranchOf() string {
	if p.seedLeaseBranch != "" {
		return p.seedLeaseBranch
	}
	if p.spec.RestoreBranch != "" {
		return p.spec.RestoreBranch
	}
	return p.spec.Branch
}

// workspaceSeedFallbackReason extracts the marker's reason from an adopt
// run's combined output — "" when the run declined for another reason.
func workspaceSeedFallbackReason(out string) string {
	reason := ""
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, workspaceSeedFallbackMarker); i >= 0 {
			reason = strings.TrimSpace(line[i+len(workspaceSeedFallbackMarker):])
		}
	}
	return reason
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
		// A live session's workspace is untouchable — but a seed is only an
		// optimisation, so the second session gets the clone, not a failed
		// provision.
		reason := "already adopted by a live session"
		if holder := strings.TrimSpace(strings.TrimPrefix(verdict, "LEASED")); holder != "" {
			reason = fmt.Sprintf("already adopted by the live session on branch %q", holder)
		}
		return &seedFallbackError{seed: seed, reason: reason}
	}
	if strings.HasPrefix(verdict, "NOTROOT") {
		if root := strings.TrimSpace(strings.TrimPrefix(verdict, "NOTROOT")); root != "" {
			return fmt.Errorf("workspace_seed %q is inside the checkout rooted at %q — it must name the checkout's root, not a subdirectory", seed, root)
		}
		return fmt.Errorf("workspace_seed %q is inside a git work tree but not at its root — it must name the checkout's root", seed)
	}
	switch verdict {
	// The legitimate-but-unusable states fall back to the clone too: a
	// tweaked golden image, an init+fetch seed with no origin, or a seed the
	// image rotated away between archive and restore all give the clone the
	// same workspace it would have built — refusing buys nothing.
	case "MISSING":
		return &seedFallbackError{seed: seed, reason: "no longer exists on the provisioned host"}
	case "NOORIGIN":
		return &seedFallbackError{seed: seed, reason: fmt.Sprintf("no origin remote to compare against this session's %q", w.spec.CloneURL)}
	case "DIRTY":
		return &seedFallbackError{seed: seed, reason: "uncommitted changes"}
	case "NOTDIR":
		return fmt.Errorf("workspace_seed %q is not a directory", seed)
	case "NOTREPO":
		return fmt.Errorf("workspace_seed %q is not a git working tree", seed)
	case "NOWRITE":
		return fmt.Errorf("workspace_seed %q is not writable by the ssh user", seed)
	}
	for _, kind := range []string{"SUBMODULE", "SPARSE", "SYMREF", "LINKED", "ALTERNATES", "SHALLOW", "MIDOP", "EMBEDDED", "FILTERED", "PARTIAL", "RUNTIME"} {
		if verdict == kind || strings.HasPrefix(verdict, kind+" ") {
			reason := strings.TrimSpace(strings.TrimPrefix(verdict, kind))
			if reason == "" {
				reason = "unverifiable seed state"
			}
			return &seedFallbackError{seed: seed, reason: reason}
		}
	}
	return fmt.Errorf("the provisioned host's answer about workspace_seed %q was not understood: %q", seed, out)
}

// adoptWorkspaceSeed verifies the record's pre-seeded checkout on the
// provisioned host and, when it passes, claims the seed's lease, fetches
// origin, and checks out the session's branch in it. On success the
// workspace's path is the seed's, so the agent-server and every later step
// run against the adopted checkout. Any refusal — missing, relative,
// unwritable, not a work tree, a different origin, uncommitted changes, a
// live sibling session's lease — aborts the provision; the check-stage
// verdicts run before anything in the seed is modified, so a seed refused
// there is left exactly as found. One refusal is different: submodule state
// returns a seedFallbackError, which the caller answers with the cold clone
// (a seed is an optimisation, never a requirement). An ADOPT-stage failure
// is different again: the lease, the rewritten origin, and the config scrub
// have already landed — see docs/remote-hooks.md for the mutation contract.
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
	out, err := w.shell.Run(shortTimeout, workspaceSeedCheckScript(seed, w.spec.CloneURL, sessionRootDir(w.spec)), nil, false)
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
	if err := w.provisionCredential(); err != nil {
		return err
	}
	adoptScript := workspaceSeedAdoptScript(seed, checkout, w.spec.RestoreBranch, w.spec.CloneURL,
		gitPersistCredentialCommand(w.spec.CloneURL, seed), sessionRootDir(w.spec))
	if w.cloneCredential != "" {
		// The adopt's fetches authenticate exactly like the clone path — see
		// credentialEnvExports for the transient mechanism.
		adoptScript = credentialEnvExports(w.spec.CloneURL) + adoptScript
	}
	out, err = w.runCredentialedGit(cloneTimeout, adoptScript)
	if err != nil {
		// The claim is the script's first mutation and its ONLY refusal that
		// leaves the lease in somebody else's hands: a failure carrying the
		// refusal line never claimed, but any other failure got past the
		// noclobber create — the lease names this session, and the reap must
		// be allowed to release it.
		w.seedLeaseHeld = !strings.Contains(string(out), workspaceSeedLeaseRefusal)
		if reason := workspaceSeedFallbackReason(string(out)); reason != "" {
			return &seedFallbackError{seed: seed, reason: reason}
		}
		return fmt.Errorf("adopting workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	w.seedLeaseHeld = true
	w.seedPath = seed
	// The create arm continued origin's branch of this name (#5571 W8.7).
	w.continuedOriginBranch = w.spec.RestoreBranch == "" && strings.Contains(string(out), originBranchContinuedMarker)
	return nil
}
