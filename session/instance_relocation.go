// The worktree-relocation CLAIM plumbing for archive and restore (#1028): the
// i.mu-guarded accessors that snapshot i.gitWorktree and delegate to the
// GitWorktree relocation-recovery API — consuming and preserving durable
// claims, the repo-gone finalization checkpoint, stalled-record settle and
// fence repair, and the pre-commit destruction-admission gate. Everything
// here follows the same shape: take i.mu (read-locked except where the call
// consumes the record), snapshot the worktree handle, then hand off to gw —
// so every read of i.gitWorktree stays under i.mu like the rest of the
// package. instance_backend.go owns the lifecycle operations that USE the
// claims (archive teardown, worktree restore, archived rename); this file
// owns the claim machinery itself.
package session

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/session/git"
)

// ClaimWorktreeRelocationForRetry atomically consumes any durable recovery record
// and returns the point-in-time directory claim later archive steps must
// revalidate. Resolution never leaves a settled record behind for another reader
// to reinterpret.
func (i *Instance) ClaimWorktreeRelocationForRetry() (git.RelocationClaim, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.gitWorktree == nil {
		return git.RelocationClaim{}, fmt.Errorf("cannot resolve worktree relocation for %q: instance has no worktree", i.Title)
	}
	return i.gitWorktree.ClaimRelocationSource()
}

// PreserveWorktreeRelocationClaimForRetry returns ownership of a consumed
// recovery claim when an earlier archive gate aborts before the worktree use
// boundary. Claims made from record-free state are no-ops.
func (i *Instance) PreserveWorktreeRelocationClaimForRetry(claim git.RelocationClaim) {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw != nil {
		gw.PreserveRelocationClaim(claim)
	}
}

// PreserveWorktreeRelocationClaimAsUnresolved fences a resolved archive when a
// later read-only gate cannot answer. Unlike the ordinary abort helper, it also
// materializes record-free claims so kill cannot read absence as permission.
func (i *Instance) PreserveWorktreeRelocationClaimAsUnresolved(claim git.RelocationClaim) {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw != nil {
		gw.PreserveRelocationClaimAsUnresolved(claim)
	}
}

// PrepareWorktreeRelocationClaimForCleanup persists a resolved archived-path
// identity as a cleanup-only obligation. It is the non-relocating completion
// path used when the origin repo is gone.
func (i *Instance) PrepareWorktreeRelocationClaimForCleanup(claim git.RelocationClaim) error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot prepare worktree cleanup for %q: instance has no worktree", i.Title)
	}
	return gw.PrepareRelocationClaimForCleanup(claim)
}

// SetRepoGoneFinalizationCheckpoint installs the daemon's durable writer for
// the post-content, pre-root cleanup boundary. Kill runs backend teardown outside
// i.mu, so the callback may safely snapshot this instance for persistence.
func (i *Instance) SetRepoGoneFinalizationCheckpoint(checkpoint func() error) func() {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return func() {}
	}
	return gw.SetRepoGoneFinalizationCheckpoint(checkpoint)
}

// SetBranchOwnershipNotify installs the daemon's durable row-persist callback the
// fresh rebuild/create fires the instant its `git branch` succeeds — before the
// unbounded `worktree add` opens the crash window that can otherwise strand an
// af-created branch beside a persisted `false` (#8066 crash window). It takes the
// same func(*Instance) error shape as SetRebuildTeardownNotify: the row write is
// identical, and the git-layer callback closes over this instance so the persist
// reads the freshly-flipped branchCreatedByUs at fire time. The daemon installs
// it at each recover/respawn entry point that persists a session row — the
// lost-restore loop, the manual restore RPC, limit resume, archive restore —
// alongside SetRebuildTeardownNotify.
//
// A nil notify is the explicit waiver, and it is deliberate where it appears:
// the headless agent-server persists no session row a whole-row callback could
// write (the driving daemon owns that row), so its arm stays in-memory only —
// the same posture every create path carries, since no create path installs a
// writer either. Nil must fire nothing rather than refuse, or agent-server
// relaunch would break. The waiver is recorded so a test can pin it as a
// stated decision rather than an undocumented gap.
func (i *Instance) SetBranchOwnershipNotify(notify func(*Instance) error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if notify == nil {
		i.branchOwnershipNotifyWaived = true
		if i.gitWorktree != nil {
			i.gitWorktree.SetBranchOwnershipNotify(nil)
		}
		return
	}
	i.branchOwnershipNotifyWaived = false
	if i.gitWorktree != nil {
		i.gitWorktree.SetBranchOwnershipNotify(func() error { return notify(i) })
	}
}

// BranchOwnershipNotifyInstalledForTest reports whether a durable branch-ownership
// writer is installed on this instance's worktree, so a daemon test can prove a
// recover entry point armed it before the rebuild that can strand a branch.
func (i *Instance) BranchOwnershipNotifyInstalledForTest() bool {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return false
	}
	return gw.HasBranchOwnershipNotify()
}

// BranchOwnershipNotifyWaivedForTest reports whether this instance recorded the
// explicit nil waiver — the headless agent-server's stated reason it installs
// no durable branch-ownership writer. Test-only: it lets a test pin the waiver
// as a decision (removing the SetBranchOwnershipNotify(nil) call turns it red)
// rather than asserting a nil that is also the zero value.
func (i *Instance) BranchOwnershipNotifyWaivedForTest() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.branchOwnershipNotifyWaived
}

// WorktreeRelocationRecovery snapshots the durable relocation lifecycle — a
// recovery record or an active consumed claim, projected to record form — for
// this instance's worktree. Deliberately not gated on started: destruction
// admission runs against archived instances, whose runtime is inert.
func (i *Instance) WorktreeRelocationRecovery() (git.RelocationRecovery, bool) {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return git.RelocationRecovery{}, false
	}
	return gw.GetRelocationRecovery()
}

// SettleStalledWorktreeRelocationForAbsentPath clears an identity-unknown
// stalled relocation record once its pathname conclusively answers ENOENT.
// See GitWorktree.SettleStalledRelocationForAbsentPath.
func (i *Instance) SettleStalledWorktreeRelocationForAbsentPath() error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot settle stalled worktree relocation for %q: instance has no worktree", i.Title)
	}
	return gw.SettleStalledRelocationForAbsentPath()
}

// RestoreStalledWorktreeFenceAfterFailedSettle re-materializes the reclaimable
// stalled fence after a failed settle. See
// GitWorktree.RestoreStalledFenceAfterFailedSettle.
func (i *Instance) RestoreStalledWorktreeFenceAfterFailedSettle() error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot restore stalled worktree fence for %q: instance has no worktree", i.Title)
	}
	return gw.RestoreStalledFenceAfterFailedSettle()
}

// SetRelocationSettleNotify installs the callback invoked (outside i.mu) when
// the respawn path settles a recovery record — the same daemon-installed
// persist shape as SetOwedOnCompleteNotify, consumed at exactly one edge:
// after SettleWorktreeRelocationClaim clears the in-memory record and before
// the spawn proceeds (#5295 review).
func (i *Instance) SetRelocationSettleNotify(notify func(*Instance) error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.relocationSettleNotify = notify
}

// RelocationSettleNotifyForTest is the installed respawn persist callback, so a
// daemon test can prove a route installs one around its re-spawn.
func (i *Instance) RelocationSettleNotifyForTest() func(*Instance) error {
	return i.relocationSettleNotifyFn()
}

// relocationSettleNotifyFn reads the installed callback under the lock for
// the respawn edge; a nil return means fire nothing.
func (i *Instance) relocationSettleNotifyFn() func(*Instance) error {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.relocationSettleNotify
}

// SettleWorktreeRelocationClaim revalidates a consumed recovery claim and
// releases its ownership without relocating anything. The kill admission
// producer uses it when a reclaimed stalled record turns out to need no
// cleanup authority because the origin repository answered present.
func (i *Instance) SettleWorktreeRelocationClaim(claim git.RelocationClaim) error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot settle worktree relocation for %q: instance has no worktree", i.Title)
	}
	return gw.SettleRelocationClaim(claim)
}

// RestoreWorktreeRelocation reinstates a recovery record the destruction
// admission discharged in memory when the kill's durable commit never landed —
// the tombstone failed, so the on-disk row still carries the record and this
// process's instance must keep the identity fence with it. See
// GitWorktree.RestoreRelocationRecovery.
func (i *Instance) RestoreWorktreeRelocation(recovery git.RelocationRecovery) error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot restore worktree relocation for %q: instance has no worktree", i.Title)
	}
	return gw.RestoreRelocationRecovery(recovery)
}

// ValidateWorktreeDestructionAdmission is the pre-commit guard. The local
// backend separately consumes and revalidates the exact cleanup identity before
// pane teardown; it must not repeat the origin-path admission after the durable
// kill has committed.
func (i *Instance) ValidateWorktreeDestructionAdmission() error {
	i.mu.RLock()
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return nil
	}
	// An identity-unknown stall over a conclusively absent path guards nothing
	// and must not make the kill inadmissible forever (#5102).
	gw.SettleAbsentIdentityUnknownStall()
	// An identity-qualified move_unknown/claim_stale record whose primary and
	// alternate candidates are BOTH conclusively absent guards nothing either:
	// the captured device/inode identity can never be re-established and no
	// candidate remains to arbitrate, so retaining it would leave the row
	// permanently undeletable (#6333 twin). Discharge so the kill tombstone
	// persists the record-free state and the record-free absent-worktree
	// teardown settles the missing path.
	gw.SettleAbsentCandidateRecord()
	path, recovery, unresolved := gw.RelocationSnapshot()
	if !unresolved || recovery.State == git.RelocationRecoveryCleanupStalled {
		return nil
	}
	if recovery.State == git.RelocationRecoveryCleanupReady ||
		recovery.State == git.RelocationRecoveryCleanupFinalizing {
		if err := gw.ValidateRelocationCleanupAdmission(); err != nil {
			return fmt.Errorf("cleanup worktree in state %s at %s is not admissible for repo-gone kill: %w", recovery.State, path, err)
		}
		return nil
	}
	return fmt.Errorf(
		"worktree recovery state %s is unresolved at %s; retry archive or restore before destructive cleanup",
		recovery.State, path,
	)
}
