package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// probeRepoGoneOrigin's "metadata never moved" recovery blocks (one for
// core.bare=true hybrids, one for core.worktree redirects) confirm a live
// origin is still present via os.Stat of its metadata. A non-ENOENT stat
// failure (EACCES/EIO/ESTALE) on that metadata is neither a match nor a
// conclusive absence: per the file's own contract ("an unreadable path is
// unknown and must fail closed") it must surface an unknown error that
// retains the archive, never fold into the deletion-authorizing ErrRepoGone.
// These tests inject such failures through the repoGoneOriginStat seam and pin
// the fail-closed verdict for each of the recovery block's stat call sites,
// plus the ENOENT fall-through that must still authorize as conclusive.

// repoGoneOriginStatError makes every recovery-block metadata stat of path
// return err, while every other path takes the real filesystem stat. It
// mirrors statErrorAt: the caller must not read the failure as either the
// absent answer or a same-file confirmation.
func repoGoneOriginStatError(t *testing.T, path string, err error) {
	t.Helper()
	original := repoGoneOriginStat
	repoGoneOriginStat = func(p string) (os.FileInfo, error) {
		if p == path {
			return nil, err
		}
		return original(p)
	}
	t.Cleanup(func() { repoGoneOriginStat = original })
}

func setupHybridBareOrigin(t *testing.T, repoPath string) {
	t.Helper()
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	// core.bare=true on a non-bare layout keeps metadata at repoPath/.git
	// while rev-parse --is-bare-repository answers "true". The bare-branch
	// recovery block is the only path that classifies this live origin present.
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.bare", "true").CombinedOutput(); err != nil {
		t.Fatalf("set core.bare: %v (%s)", err, out)
	}
}

func setupCoreWorktreeRedirectOrigin(t *testing.T, repoPath string) {
	t.Helper()
	if out, err := exec.Command("git", "init", repoPath).CombinedOutput(); err != nil {
		t.Fatalf("create origin repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", repoPath, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	// core.worktree must point to a path that exists, otherwise the probe
	// fails closed at os.Stat(resolvedPath) rather than reaching recovery.
	redirect := filepath.Join(filepath.Dir(repoPath), "elsewhere")
	if err := os.Mkdir(redirect, 0o755); err != nil {
		t.Fatalf("create redirect target: %v", err)
	}
	if out, err := exec.Command("git", "-C", repoPath, "config", "core.worktree", redirect).CombinedOutput(); err != nil {
		t.Fatalf("set core.worktree: %v (%s)", err, out)
	}
}

// setupNonBareGitfileRedirectedOrigin mirrors the
// StillGoneWhenNonBareGitfileRelocated layout: a recorded directory whose .git
// is a gitfile pointing at an external repository whose config sets
// core.worktree to a redirect path. The probe enters the non-bare recovery
// block, where the metadata stat (recorded/.git, the gitfile) answers but the
// resolved --absolute-git-dir root (external/.git) is the stat whose failure
// the recovery block must fail closed on independently of the metadata stat.
//
// The root is canonicalized because the stat seam matches paths as strings and
// git prints --absolute-git-dir with symlinks resolved: under a symlinked
// TMPDIR (macOS's /var -> /private/var) a fault registered on the unresolved
// external/.git never fires (#8594).
func setupNonBareGitfileRedirectedOrigin(t *testing.T) (recorded, external string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	external = filepath.Join(root, "external")
	recorded = filepath.Join(root, "recorded")
	if out, err := exec.Command("git", "init", external).CombinedOutput(); err != nil {
		t.Fatalf("create external repository: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "config", "user.email", "a@b.c").CombinedOutput(); err != nil {
		t.Fatalf("set author email: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "config", "user.name", "test").CombinedOutput(); err != nil {
		t.Fatalf("set author name: %v (%s)", err, out)
	}
	if out, err := exec.Command("git", "-C", external, "commit", "--allow-empty", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("seed commit: %v (%s)", err, out)
	}
	redirect := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(redirect, 0o755); err != nil {
		t.Fatalf("create redirect target: %v", err)
	}
	if out, err := exec.Command("git", "-C", external, "config", "core.worktree", redirect).CombinedOutput(); err != nil {
		t.Fatalf("set core.worktree: %v (%s)", err, out)
	}
	if err := os.Mkdir(recorded, 0o755); err != nil {
		t.Fatalf("create recorded origin directory: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(recorded, ".git"), []byte("gitdir: "+filepath.Join(external, ".git")+"\n"), 0o644,
	); err != nil {
		t.Fatalf("write gitfile: %v", err)
	}
	return recorded, external
}

func repoGoneWorktree(t *testing.T, repoPath string) *GitWorktree {
	t.Helper()
	gw, err := NewGitWorktreeFromStorage(
		repoPath, filepath.Join(t.TempDir(), "archive"), "repo-gone", "af/repo-gone", "", false, true,
	)
	if err != nil {
		t.Fatalf("restore worktree: %v", err)
	}
	return gw
}

// nonENOENTErrnos are filesystem errors that answered but prove neither
// presence nor absence — the transient EIO/EACCES class a flapping NFS/FUSE
// mount or a concurrent permission change produces on a live origin.
var nonENOENTErrnos = map[string]syscall.Errno{
	"EIO":    syscall.EIO,
	"EACCES": syscall.EACCES,
}

// TestProbeRepoGoneOrigin_BareRecoveryFailsClosedOnNonENOENTMetadataStat pins
// the core.bare=true hybrid recovery block: a transient non-ENOENT stat on the
// live origin's repoPath/.git metadata must surface an unknown error (so the
// archive is retained) rather than fall through to a deletion-authorizing
// ErrRepoGone — the data-loss class the recovery block exists to prevent.
func TestProbeRepoGoneOrigin_BareRecoveryFailsClosedOnNonENOENTMetadataStat(t *testing.T) {
	for name, errno := range nonENOENTErrnos {
		t.Run(name, func(t *testing.T) {
			repoPath := filepath.Join(t.TempDir(), "hybrid")
			setupHybridBareOrigin(t, repoPath)
			gw := repoGoneWorktree(t, repoPath)
			metadataPath := filepath.Join(repoPath, ".git")
			repoGoneOriginStatError(t, metadataPath, &os.PathError{Op: "stat", Path: metadataPath, Err: errno})

			err := probeRepoGoneOrigin(context.Background(), gw)
			if err == nil {
				t.Fatal("a non-ENOENT metadata stat must surface an error, not return nil")
			}
			if errors.Is(err, ErrRepoGone) {
				t.Fatalf("a non-ENOENT stat on a live hybrid bare origin must fail closed, not authorize deletion: %v", err)
			}
			if !strings.Contains(err.Error(), "metadata") {
				t.Fatalf("expected a repository-metadata inspection error, got: %v", err)
			}
		})
	}
}

// TestProbeRepoGoneOrigin_BareRecoveryStillGoneOnENOENTMetadataStat guards the
// fail-closed fix against over-broadening: when repoPath/.git is conclusively
// absent (ENOENT), the recovery hypothesis is false and the origin stays
// conclusively gone, so the existing ErrRepoGone fall-through must remain.
func TestProbeRepoGoneOrigin_BareRecoveryStillGoneOnENOENTMetadataStat(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "hybrid")
	setupHybridBareOrigin(t, repoPath)
	gw := repoGoneWorktree(t, repoPath)
	metadataPath := filepath.Join(repoPath, ".git")
	repoGoneOriginStatError(t, metadataPath, &os.PathError{Op: "stat", Path: metadataPath, Err: syscall.ENOENT})

	err := probeRepoGoneOrigin(context.Background(), gw)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("conclusive ENOENT on the metadata stat must keep the origin gone: %v", err)
	}
}

// TestProbeRepoGoneOrigin_NonBareRecoveryFailsClosedOnNonENOENTMetadataStat
// pins the core.worktree redirect recovery block's metadata stat call site: a
// transient non-ENOENT stat on repoPath/.git must fail closed.
func TestProbeRepoGoneOrigin_NonBareRecoveryFailsClosedOnNonENOENTMetadataStat(t *testing.T) {
	for name, errno := range nonENOENTErrnos {
		t.Run(name, func(t *testing.T) {
			repoPath := filepath.Join(t.TempDir(), "origin")
			setupCoreWorktreeRedirectOrigin(t, repoPath)
			gw := repoGoneWorktree(t, repoPath)
			metadataPath := filepath.Join(repoPath, ".git")
			repoGoneOriginStatError(t, metadataPath, &os.PathError{Op: "stat", Path: metadataPath, Err: errno})

			err := probeRepoGoneOrigin(context.Background(), gw)
			if err == nil {
				t.Fatal("a non-ENOENT metadata stat must surface an error, not return nil")
			}
			if errors.Is(err, ErrRepoGone) {
				t.Fatalf("a non-ENOENT stat on a live core.worktree origin must fail closed, not authorize deletion: %v", err)
			}
			if !strings.Contains(err.Error(), "metadata") {
				t.Fatalf("expected a repository-metadata inspection error, got: %v", err)
			}
		})
	}
}

// TestProbeRepoGoneOrigin_NonBareRecoveryFailsClosedOnNonENOENTResolvedStat
// pins the core.worktree redirect recovery block's resolved-metadata stat call
// site: a transient non-ENOENT stat on the --absolute-git-dir root must fail
// closed independently of the metadata stat (which answered the gitfile).
func TestProbeRepoGoneOrigin_NonBareRecoveryFailsClosedOnNonENOENTResolvedStat(t *testing.T) {
	for name, errno := range nonENOENTErrnos {
		t.Run(name, func(t *testing.T) {
			recorded, external := setupNonBareGitfileRedirectedOrigin(t)
			gw := repoGoneWorktree(t, recorded)
			resolvedPath := filepath.Join(external, ".git")
			repoGoneOriginStatError(t, resolvedPath, &os.PathError{Op: "stat", Path: resolvedPath, Err: errno})

			err := probeRepoGoneOrigin(context.Background(), gw)
			if err == nil {
				t.Fatal("a non-ENOENT resolved-metadata stat must surface an error, not return nil")
			}
			if errors.Is(err, ErrRepoGone) {
				t.Fatalf("a non-ENOENT stat on the resolved metadata root must fail closed, not authorize deletion: %v", err)
			}
			if !strings.Contains(err.Error(), "resolved metadata root") {
				t.Fatalf("expected a resolved-metadata-root inspection error, got: %v", err)
			}
		})
	}
}

// TestProbeRepoGoneOrigin_NonBareRecoveryStillGoneOnENOENTMetadataStat guards
// the fail-closed fix against over-broadening: when repoPath/.git is
// conclusively absent (ENOENT), the redirect hypothesis is false and the
// origin stays conclusively gone.
func TestProbeRepoGoneOrigin_NonBareRecoveryStillGoneOnENOENTMetadataStat(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "origin")
	setupCoreWorktreeRedirectOrigin(t, repoPath)
	gw := repoGoneWorktree(t, repoPath)
	metadataPath := filepath.Join(repoPath, ".git")
	repoGoneOriginStatError(t, metadataPath, &os.PathError{Op: "stat", Path: metadataPath, Err: syscall.ENOENT})

	err := probeRepoGoneOrigin(context.Background(), gw)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("conclusive ENOENT on the metadata stat must keep the origin gone: %v", err)
	}
}

// TestProbeRepoGoneOrigin_NonBareRecoveryStillGoneOnENOENTResolvedStat guards
// the resolved-stat fix against over-broadening: when the --absolute-git-dir
// root is conclusively absent (ENOENT), the moved metadata is gone and the
// origin stays conclusively gone.
func TestProbeRepoGoneOrigin_NonBareRecoveryStillGoneOnENOENTResolvedStat(t *testing.T) {
	recorded, external := setupNonBareGitfileRedirectedOrigin(t)
	gw := repoGoneWorktree(t, recorded)
	resolvedPath := filepath.Join(external, ".git")
	repoGoneOriginStatError(t, resolvedPath, &os.PathError{Op: "stat", Path: resolvedPath, Err: syscall.ENOENT})

	err := probeRepoGoneOrigin(context.Background(), gw)
	if !errors.Is(err, ErrRepoGone) {
		t.Fatalf("conclusive ENOENT on the resolved metadata root must keep the origin gone: %v", err)
	}
}

// TestValidateRelocationCleanupAdmission_TransientStatFailureRefusesKill pins
// the end-to-end consequence chain at the layer that consumes the probe verdict:
// a cleanup-ready archived session whose recorded origin is a live hybrid bare
// origin, whose recovery-block metadata stat transiently fails (EIO). Before
// the fix the probe folded the EIO into ErrRepoGone, so admission admitted the
// kill and CleanupClaimedRepoGone would delete the archive — the only copy of
// uncommitted work. With the fix the probe reports an unknown error, so
// admission must refuse with ErrRelocateStateUnknown (fail closed) and retain
// both the archived worktree and the cleanup authorization for retry.
func TestValidateRelocationCleanupAdmission_TransientStatFailureRefusesKill(t *testing.T) {
	gw, claim, worktree := repoGoneCleanupClaim(t)
	gw.PreserveRelocationClaim(claim)
	repoPath := gw.GetRepoPath()
	setupHybridBareOrigin(t, repoPath)
	metadataPath := filepath.Join(repoPath, ".git")
	repoGoneOriginStatError(t, metadataPath, &os.PathError{Op: "stat", Path: metadataPath, Err: syscall.EIO})

	err := gw.ValidateRelocationCleanupAdmission()
	if err == nil {
		t.Fatal("a transient stat failure on a live origin must refuse kill admission; the archive (only copy of uncommitted work) would be deleted")
	}
	if errors.Is(err, ErrRepoGone) {
		t.Fatalf("a transient stat failure must not authorize deletion as conclusively gone: %v", err)
	}
	if !errors.Is(err, ErrRelocateStateUnknown) {
		t.Fatalf("admission must classify the transient failure as an unknown that retains the archive, got: %v", err)
	}
	if strings.Contains(err.Error(), "exists again") {
		t.Fatalf("the origin's metadata stat never answered present; admission must not report it exists again, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(worktree, "work.txt")); statErr != nil {
		t.Fatalf("refused admission must retain the archived worktree: %v", statErr)
	}
	if recovery, ok := gw.GetRelocationRecovery(); !ok || recovery.State != RelocationRecoveryCleanupReady {
		t.Fatalf("refused admission must retain cleanup authorization for retry; ok=%v recovery=%+v", ok, recovery)
	}
}
