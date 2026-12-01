// The archived-lifecycle operations on Instance (#1028, #2127): the teardown
// that carries a worktree-relocation claim to its use boundaries, the settled
// Archived state, the worktree restore that re-registers the archive against
// its origin repo, the branch-reclaim and rename that free an archived title
// for reuse, the re-spawn that flips an archive live again, and the restore
// fence pair that covers a restore spanning more than the re-spawn. The claim
// machinery these operations consume lives in instance_relocation.go, which
// documents the split: this file owns the lifecycle operations that USE the
// claims; that file owns the claim plumbing itself.
package session

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/session/git"
)

// ArchiveTeardownWithClaim carries the source claim obtained before teardown to
// the hook and move use boundaries. Each boundary revalidates it independently.
//
// trustLiveGeneration must come from the caller — only daemon/archive.go's
// archiveTeardown, which holds this session's exclusive lifecycle lock for the
// whole call, may pass true (#3413); see closeTabForDestructiveTeardown.
func (i *Instance) ArchiveTeardownWithClaim(dest string, claim git.RelocationClaim, beforeMove func() error, trustLiveGeneration bool) (hookErr, archiveErr error) {
	claimHandled := false
	mode := teardownArchive{
		dest: dest, claim: &claim, claimHandled: &claimHandled,
		beforeMove: beforeMove, hookErr: &hookErr, trustLiveGeneration: trustLiveGeneration,
	}
	archiveErr = i.teardownTabs(mode)
	if !claimHandled {
		i.PreserveWorktreeRelocationClaimForRetry(claim)
	}
	return hookErr, archiveErr
}

// SetArchived flips the instance into the inert Archived state atomically:
// started=false (no tmux binding backs it) and liveness=Archived, clearing any
// in-flight op. Called by the daemon after a successful archive move.
func (i *Instance) SetArchived() {
	i.mu.Lock()
	defer i.mu.Unlock()
	lv, op, resetAt := i.lifecycleStateLocked()
	if i.started {
		i.started = false
		i.touchLocked()
	}
	i.assignLivenessLocked(LiveArchived)
	i.inFlightOp = OpNone
	i.clearAgentModelChangeLocked()
	i.noteStateChangeLocked(lv, op, resetAt)
}

// RestoreArchivedWorktree moves this instance's archived worktree back to dest
// and re-registers it against the origin repo (#1028). Surfaces git.ErrRepoGone
// when the repo has been deleted so the caller can leave the archive intact.
func (i *Instance) RestoreArchivedWorktree(dest string) error {
	claim, err := i.ClaimWorktreeRelocationForRetry()
	if err != nil {
		return err
	}
	return i.RestoreArchivedWorktreeWithClaim(dest, claim)
}

// RestoreArchivedWorktreeWithClaim carries recovery ownership obtained before
// restore admission through to the relocation boundary, avoiding a second
// reader between source resolution and use.
func (i *Instance) RestoreArchivedWorktreeWithClaim(dest string, claim git.RelocationClaim) error {
	return i.restoreArchivedWorktree(dest, claim, RuntimeActionRestoreArchived)
}

// RestoreArchivedWorktreeHeldFencedWithClaim is the move for a caller that already
// holds the restore fence (BeginArchivedRestoreFence). The daemon's local archived
// route raises it before this, so the fence covers the relocate rather than
// starting after it (#3596), and re-validating RuntimeActionRestoreArchived here
// would refuse the operation's own fence.
func (i *Instance) RestoreArchivedWorktreeHeldFencedWithClaim(dest string, claim git.RelocationClaim) error {
	return i.restoreArchivedWorktree(dest, claim, RuntimeActionRestoreArchivedFenced)
}

func (i *Instance) restoreArchivedWorktree(dest string, claim git.RelocationClaim, action RuntimeAction) error {
	i.mu.RLock()
	if err := i.lifecycleViewLocked().ValidateRuntimeAction(action); err != nil {
		i.mu.RUnlock()
		i.PreserveWorktreeRelocationClaimForRetry(claim)
		return err
	}
	gw := i.gitWorktree
	i.mu.RUnlock()
	if gw == nil {
		return fmt.Errorf("cannot restore %q: instance has no worktree", i.Title)
	}
	return gw.RestoreWorktreeToWithClaim(dest, claim)
}

// ArchivedBranchForReclaim reports the branch an archived session is holding
// when — and only when — that branch may safely be renamed aside so a new session
// can take its title (#2127). ok is false whenever it may not be, and the caller
// must then leave the branch alone.
//
// It lives here rather than in the daemon because the archived instance's
// worktree is not reachable through GetGitWorktree: that accessor is gated on
// `started`, which archiving clears, so a caller outside this package cannot ask
// the question at all. Answering it here also keeps every read of gitWorktree
// under i.mu, like the rest of this file.
//
// Four declines, each one a case where renaming the user's branch is worse than
// refusing the create:
//
//   - Not a local worktree (hook/docker/ssh): there is no local branch to move.
//   - No worktree or no recorded branch: nothing to reclaim.
//   - An EXTERNAL worktree (`--here`, or a pre-#930 adopted checkout). af adopted
//     that branch rather than creating it; renaming it is not af's call.
//   - PUBLISHED, or an upstream that could not be determined. A rename desyncs a
//     pushed branch's local name from the remote it tracks and from any open PR.
//     The unknown case declines for the same reason: a probe that cannot answer
//     must not be what authorizes rewriting a user's branch.
func (i *Instance) ArchivedBranchForReclaim() (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.liveness != LiveArchived {
		return "", false
	}
	// capabilitiesLocked, NOT Capabilities: this method already holds i.mu.RLock,
	// and Capabilities re-takes it. sync.RWMutex is not reentrant, so a nested
	// RLock deadlocks against a queued writer (#2006) — and this runs on the
	// m.mu-held create path (reserveCreate -> reclaimArchivedBranchLocked), so the
	// wedge would take the whole daemon create path with it. capabilitiesLocked is
	// the lock-holder variant that exists for exactly this.
	if i.capabilitiesLocked().Workspace != WorkspaceLocalWorktree {
		return "", false
	}
	gw := i.gitWorktree
	if gw == nil || gw.GetBranchName() == "" || gw.IsExternalWorktree() {
		return "", false
	}
	if published, known := gw.BranchIsPublished(); published || !known {
		return "", false
	}
	return gw.GetBranchName(), true
}

// ArchivedCandidateBranchIsFree reports whether `candidate` is a branch name the
// archived session's worktree can be renamed ONTO — free, and confirmed free
// (#2127, P3 on #2465). It exists for the same reason as ArchivedBranchForReclaim:
// the archived worktree is not reachable through GetGitWorktree, so the daemon
// cannot run the check itself.
//
// free is false BOTH when a branch of that name already exists (git refuses to
// rename onto it) and when existence could not be determined — an unknown answer
// is treated as taken, so the reclaim declines rather than renaming onto a name it
// could not rule out.
func (i *Instance) ArchivedCandidateBranchIsFree(candidate string) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	gw := i.gitWorktree
	if gw == nil {
		return false
	}
	exists, ok := gw.BranchExists(candidate)
	return ok && !exists
}

// RenameArchived atomically relocates an archived instance's worktree to dest (a
// new title-keyed archive dir) and updates its Title, so a fresh session can reuse
// the archived session's name (feat: reuse archived name). Both mutations happen
// under i.mu so a concurrent Snapshot/ToInstanceData never observes a torn state
// (new title paired with the old worktree path, or vice versa). Archived instances
// are inert — no async Start/Recover goroutine touches them — so holding i.mu
// across the git move only blocks a brief Snapshot RLock, never a live operation.
//
// The stable id and worktree contents are preserved: only the on-disk directory +
// git's two-way registration move, and only the display title changes.
// On a relocation failure the worktree and title are left untouched and the error
// is surfaced, so the caller can abort the reuse without having half-renamed the
// archived session.
//
// newBranch, when non-empty, moves the BRANCH aside with the title (#2127).
// Freeing the title alone was never enough: archiving relocates the worktree
// rather than removing it (#2013), so the archived session keeps its branch
// checked out, and the new session — which derives that same branch — then failed
// at `git worktree add` on a name the rename was supposed to have freed. Empty
// keeps the branch where it is, which is what a session with no local branch to
// move (a hook/sandbox workspace) needs.
//
// Branch first, worktree second, and the branch is put back if the worktree move
// fails. Both orders leave a window; this one's window is the cheap, exactly
// reversible half — a renamed branch with the worktree still at its old path is
// undone by one more rename, whereas a moved worktree whose branch rename then
// failed would need the bytes moved back to recover.
func (i *Instance) RenameArchived(newTitle, dest, newBranch string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.liveness != LiveArchived {
		return fmt.Errorf("cannot rename session %q: it is not archived", i.Title)
	}
	gw := i.gitWorktree
	if gw == nil {
		// An off-box archive has no daemon-side checkout: its workspace lives on
		// its host and the record's restore pointer is keyed by identity, not by
		// the title. Freeing the title is then a pure record rename, as it is
		// for a local archive after its worktree has moved (#2127, W8.4). A
		// local row with no worktree is still anomalous and still refuses.
		if i.capabilitiesLocked().Workspace == WorkspaceLocalWorktree {
			return fmt.Errorf("cannot rename archived session %q: it has no worktree to relocate", i.Title)
		}
		i.stateEpoch++
		i.Title = newTitle
		i.touchLocked()
		return nil
	}
	// Retire any worktree-missing probe that is out while this rename runs
	// (#5102). The move below empties the recorded path, so a probe whose lstat
	// lands inside it reads ENOENT for af's own move. When the title reuse that
	// called this cannot persist, it calls back in to move the worktree home, and
	// that ABA leaves the gw pointer, the recorded path and OpNone matching the
	// probe's snapshot again over a directory that is present — and a rename moves
	// neither lifecycle axis, so nothing else bumps the epoch the probe's
	// re-qualification compares. Without this bump that stale absence is accepted
	// and stamps a sticky Missing=true on a live archive. One bump per call is
	// enough: i.mu is held for the whole body, so a probe re-qualifies either
	// before this starts (and its lstat preceded the move) or after it ends (and
	// sees the epoch moved). It is bumped before the first step that can touch
	// the worktree rather than after a successful move, because a move that fails
	// partway still had the path empty for a while.
	i.stateEpoch++
	i.touchLocked()
	// Decide how the record follows the rename BEFORE renaming the branch, so a
	// refusal leaves the branch and any checkout of it exactly as they were.
	//
	// MoveWorktree relocates the bytes + repairs git's registration and, on success,
	// updates gw's stored worktree path — all under i.mu here, matching how
	// ToInstanceData reads the worktree path under i.mu.RLock.
	//
	// An archived row whose worktree was deleted outside af has no bytes to move,
	// and MoveWorktree would fail ENOENT — blocking reuse of its own title forever
	// (#5102). Re-aim the record at the new title-keyed path instead, so its
	// basename keeps claiming the renamed title exactly as a moved archive's does;
	// restore then rebuilds there from the kept branch. Only a conclusive Absent
	// takes this route: Unknown falls through to the move, which refuses on its
	// own terms rather than letting a guess discard a worktree that may exist.
	//
	// Absent is also what a user's own `git worktree move` of the archive looks
	// like from the recorded path, and that checkout is intact where git now
	// registers the branch. Re-aiming the record (and renaming the branch under
	// it) would orphan it, and restore would later refuse it as a foreign
	// placement. So the repoint is taken only when git has the branch live
	// nowhere; a live checkout, or a listing that cannot be read, refuses.
	//
	// And a row already flagged worktree-missing recorded that the directory af
	// tracked is gone, so whatever answers at the path now is unverified by
	// default: moving it would carry a stranger's bytes under the renamed title.
	// Same invariant as archive's sticky-flag guard, and the same one way out
	// (#5102): a directory git proves is the session's own checkout — the user
	// put the archive back where it was recorded — is claimed, verified against
	// that claim and moved with it, and the flag clears once it has landed.
	// Without that, the refusal's own advice ("move it back and retry") never
	// terminated. Anything else — a path that is not conclusively present, or a
	// directory the proof does not hold for — refuses, and a consumed record
	// goes back to the fence it came from.
	var relocate func(string) error = gw.MoveWorktree
	var unverified func()
	presence := gw.ProbeWorktreePresence()
	if i.worktreeMissing && presence != git.WorktreePresenceAbsent {
		refusal := fmt.Errorf("cannot rename archived session %q: its worktree %s was recorded as deleted outside af, and the path is not conclusively absent now, so whatever is there is unverified — af will not move it; inspect %s, remove it or move it aside if it is not the session's work, then retry", i.Title, gw.GetWorktreePath(), gw.GetWorktreePath())
		if presence != git.WorktreePresencePresent {
			return refusal
		}
		claim, err := gw.ClaimRelocationSource()
		if err != nil {
			return fmt.Errorf("%w: %w", refusal, err)
		}
		if err := gw.VerifyClaimedWorktree(claim); err != nil {
			gw.ReturnClaimUnverified(claim)
			return fmt.Errorf("cannot rename archived session %q: its worktree %s was recorded as deleted outside af, and the directory there now is not one git proves is the session's checkout (%v) — af will not move it; inspect %s, remove it or move it aside if it is not the session's work, then retry", i.Title, gw.GetWorktreePath(), err, gw.GetWorktreePath())
		}
		unverified = func() { gw.ReturnClaimUnverified(claim) }
		relocate = func(dest string) error {
			if err := gw.MoveWorktreeWithClaim(dest, claim); err != nil {
				return err
			}
			// The proven directory now sits at dest under the claim's identity:
			// af placed it, which is the one thing that clears the flag.
			i.worktreeMissing = false
			i.worktreeMissingReason = ""
			i.touchLocked()
			return nil
		}
	}
	if presence == git.WorktreePresenceAbsent {
		moved, live, err := liveBranchCheckout(gw)
		if err != nil {
			return fmt.Errorf("cannot rename archived session %q: its archived worktree %s is gone, and af could not read where git has its branch checked out, so it cannot tell a deletion from a move: %w", i.Title, gw.GetWorktreePath(), err)
		}
		if live {
			return fmt.Errorf("cannot rename archived session %q: its archived worktree was moved outside af to %s (git has its branch checked out there) — move it back to %s and retry, or remove it with 'git worktree remove' and retry", i.Title, moved, gw.GetWorktreePath())
		}
		relocate = func(dest string) error {
			if err := gw.RepointAbsentWorktreePath(dest); err != nil {
				return fmt.Errorf("cannot rename archived session %q: its missing worktree path could not be repointed: %w", i.Title, err)
			}
			// The repoint is af recording a deletion it just proved, so it stamps
			// the flag itself rather than leaving it to a poll that may never run
			// first. The directory can vanish between polls; unstamped, the row
			// would name a fresh path nothing has ever held, and the probe at that
			// path answers about whatever appears there next — a later directory
			// at dest would read Present, the sticky flag would never set, and a
			// restore would move an unrelated directory in as the session's
			// worktree. The reason names dest, the path the record now points at,
			// so the fence follows the pointer; a row that was already flagged has
			// its reason re-aimed for the same reason (#5102).
			i.worktreeMissing = true
			i.worktreeMissingReason = WorktreeMissingRepointedReason(dest)
			i.touchLocked()
			return nil
		}
	}
	oldBranch := gw.GetBranchName()
	if newBranch != "" && newBranch != oldBranch {
		if err := gw.RenameBranch(newBranch); err != nil {
			if unverified != nil {
				unverified()
			}
			return fmt.Errorf("cannot free the archived branch of %q: %w", i.Title, err)
		}
	}
	if err := relocate(dest); err != nil {
		if newBranch != "" && newBranch != oldBranch {
			// Best-effort: the move already failed, so this is recovery, and a
			// second failure must not mask the first. It is reported with it —
			// a branch left under the new name while the record still says the
			// old one is exactly the drift a silent rollback would hide.
			if rbErr := gw.RenameBranch(oldBranch); rbErr != nil {
				return fmt.Errorf("%w (and the branch could not be renamed back from %q to %q: %v)",
					err, newBranch, oldBranch, rbErr)
			}
		}
		return err
	}
	if i.Title != newTitle {
		i.Title = newTitle
		i.touchLocked()
	}
	if i.Branch != gw.GetBranchName() {
		i.Branch = gw.GetBranchName()
		i.touchLocked()
	}
	return nil
}

// RestoreFromArchive re-spawns an archived instance's agent after its worktree
// has been moved back into place (#1028), flipping it live. It marks the
// instance started + Lost so the Recover re-spawn path is eligible (the same
// re-spawn the #1108 Lost-restore loop drives), then Recover brings the agent
// session up and sets Running (markLive clears the OpRestoring fence). On a
// Recover failure the instance is dropped to a plain Lost (op cleared), so the
// daemon's Lost-restore loop keeps retrying — the worktree is already back in
// place, so the session self-heals rather than stranding as Archived with no
// tmux. The agent tab and any web tabs are restored; shell/process tabs were
// dropped at archive time (#1028), while web tabs — pure metadata with no tmux to
// re-spawn — ride back on the record and render again (#1809).
//
// liveness is set to Lost (so Recover's ==Lost gate accepts it) and OpRestoring
// fences the re-spawn window: the daemon poll skips an instance with an
// in-flight op, so it never probes the half-spawned session and marks it Lost
// out from under the restore. This replaces the old "park it in Lost purely to
// trigger the re-spawn loop" overload (#1195).
func (i *Instance) RestoreFromArchive() error {
	// Enter the restore fence through the chokepoint (#1195 Phase 2d): BeginRestore
	// is legal only from Archived and sets started=true + Lost + OpRestoring — the
	// exact head this used to write by hand, now enforcing I3 (a restore may begin
	// only from an archived session; no double-restore).
	return i.restoreFromArchive(RuntimeActionRestoreArchived, BeginRestore())
}

// RestoreFromArchiveHeldFenced is RestoreFromArchive for a caller that already
// holds the restore fence over the worktree relocate in front of it (#3596).
//
// It differs in the two places the held fence shows: the precondition is
// RuntimeActionRestoreArchivedFenced (OpRestoring rather than OpNone) and the edge
// is BeginRestoreUnderHeldFence rather than BeginRestore, whose `op == OpNone`
// guard is deliberately left strict — that guard is what makes a double-restore
// impossible, and widening it would admit any restore in flight rather than this
// operation's own fence.
//
// Everything after is identical, including the failure edge: AbortRestoreToLost
// drops {LiveLost, OpRestoring} to a plain Lost, so a re-spawn that fails still
// hands the row to the #1108 loop against the now-restored worktree, and the
// caller's own deferred release then finds no fence to lower.
func (i *Instance) RestoreFromArchiveHeldFenced() error {
	return i.restoreFromArchive(RuntimeActionRestoreArchivedFenced, BeginRestoreUnderHeldFence())
}

func (i *Instance) restoreFromArchive(action RuntimeAction, enter TransitionEvent) error {
	if err := i.ValidateRuntimeAction(action); err != nil {
		return err
	}
	if err := i.Transition(enter); err != nil {
		return err
	}
	if err := i.currentBackend().Recover(i); err != nil {
		// Re-spawn failed: drop the fence to a plain Lost (started left true) so
		// the #1108 restore loop owns the retry against the now-restored worktree.
		_ = i.Transition(AbortRestoreToLost())
		return err
	}
	return nil
}

// BeginArchivedRestoreFence validates the archived-restore precondition and raises
// the restore fence in ONE critical section, for a caller that owns it across more
// than the re-spawn — the daemon's local archived route, whose worktree relocate
// runs in front of RestoreFromArchive (#3596). It is the sibling of
// BeginRecoverFence (#3555/#3586), and welded together for the same reason: a
// validation that released the lock before the raise could fence a liveness an
// observation had just moved.
//
// The fence is MarkRestoring — the op axis alone. Leaving liveness at LiveArchived
// is the whole design (#3596 triage): the snapshot reconcile keys its Archived->live
// REBUILD on seeing that exact transition, so flipping liveness early would make it
// see live->live and skip the rebuild, stranding the row live-but-not-started
// (#1203). The visible effect is ShownArchived, which yields the row to the live
// Instances section the moment a restore starts — the eager feedback #1210 asked
// for, now beginning when the restore actually begins.
func (i *Instance) BeginArchivedRestoreFence() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := i.lifecycleViewLocked().ValidateRuntimeAction(RuntimeActionRestoreArchived); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if err := i.transitionLocked(MarkRestoring()); err != nil {
		return fmt.Errorf("restore: raise restore fence: %w", err)
	}
	return nil
}

// EndArchivedRestoreFence lowers the fence BeginArchivedRestoreFence raised, and
// reports whether it actually lowered one. Safe to defer unconditionally: it is a
// no-op once the re-spawn has moved the row off OpRestoring, and it never disturbs
// an op some other owner raised (see clearOpIfHeld).
func (i *Instance) EndArchivedRestoreFence() bool {
	return i.clearOpIfHeld(OpRestoring, "archive restore", nil)
}
