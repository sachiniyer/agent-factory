package session

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// This file holds the session-domain half of `af sessions prune` (#5136): the
// archive timestamp, the record-level eligibility rules, and the filesystem
// helpers the daemon composes. Slice 1 is read-only, so everything here is a
// pure function of an InstanceData plus the filesystem — testable without a
// daemon, and incapable of drifting from what a future apply will refuse.

// ArchivedAt returns when this session's archive committed. Zero for a row
// that was never archived (or archived before the field existed, where the
// prune cutoff falls back to UpdatedAt — see InstanceData.ArchivedAt).
func (i *Instance) ArchivedAt() time.Time {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archivedAt
}

// ArchiveTimeProvable reports whether data can prove when it was archived. A
// row with neither archived_at nor a genuine updated_at cannot:
// FromInstanceData synthesizes updated_at from created_at on records that
// predate the field, and creation time is not archive time — a session created
// long ago but archived recently would pass a long cutoff on a fabricated age,
// exactly the rows a prune or cleanup must NOT act on early.
func ArchiveTimeProvable(data InstanceData) bool {
	return !data.ArchivedAt.IsZero() ||
		(!data.UpdatedAt.IsZero() && !data.UpdatedAt.Equal(data.CreatedAt))
}

// ArchiveTimeFor resolves the timestamp the prune cutoff measures from: the
// recorded archive commit, or for rows written before archived_at existed the
// record's UpdatedAt — the best surviving approximation of when the archive
// happened (see InstanceData.ArchivedAt for why the fallback can only
// under-delete). CreatedAt remains only as a degenerate floor for display —
// PruneSkipReason refuses rows with no provable archive time before this is
// ever consulted on a candidate.
func ArchiveTimeFor(data InstanceData) time.Time {
	switch {
	case !data.ArchivedAt.IsZero():
		return data.ArchivedAt
	case !data.UpdatedAt.IsZero():
		return data.UpdatedAt
	default:
		return data.CreatedAt
	}
}

// PruneSkipReason answers why a session record is NOT a prune candidate, or ""
// when it is eligible for `af sessions prune` against the given archive-time
// cutoff. It evaluates only what the record proves — the daemon additionally
// checks the live claims (operation lock, killsInFlight, pending captures)
// and the deletion-boundary filesystem evidence when it lists candidates.
//
// The order is deliberate: structural disqualifiers come before the age test
// so a row that could never be reclaimed does not also report a confusing age
// verdict.
func PruneSkipReason(data InstanceData, archivedBefore time.Time) string {
	if !data.PrunedAt.IsZero() {
		return fmt.Sprintf("already pruned at %s — branch %s was kept", data.PrunedAt.Format(time.RFC3339), data.Branch)
	}
	if data.PruneIntent != nil {
		return "a prune of this archive was interrupted — run `af sessions prune --apply` to finish it"
	}
	if data.UserKilled {
		return "kill tombstone — teardown is still owed"
	}
	if liveness := livenessFromData(data); liveness != LiveArchived {
		return fmt.Sprintf("not archived (liveness %s)", livenessLabel(liveness))
	}
	if data.InFlightOp != OpNone {
		return fmt.Sprintf("operation in flight (%s)", opLabel(data.InFlightOp))
	}
	// A pending handoff mission is the one operation marker that IS durable: an
	// irreversible runtime swap completed but its takeover brief did not, so the
	// row still owes an obligation nothing else records (#4429). The op axis
	// above cannot speak for it — the loader reconstructs the OpReplacing fence
	// only for the verdicts the daemon itself resolves (PromptNotDelivered/
	// PromptDelivered); an ambiguous-verdict archived row (PromptSentUnverified/
	// PromptCouldNotConfirm, or a legacy record with no verdict) loads with
	// inFlightOp == OpNone while keeping the mission pending, and the daemon's
	// automatic retry only owns PromptNotDelivered, so ambiguity waits for the
	// operator indefinitely.
	//
	// Reclaiming the row would permanently destroy the brief, and once the row
	// is archived it cannot be resolved in place: ConfirmPendingHandoffDelivery
	// refuses it ("has no live runtime to confirm against ...; restore owns this
	// row"), and ValidateRuntimeAction refuses a new handoff against the marker
	// ("still owes the mission from its last handoff; resolve it first"). The
	// only road back is a restore the prune listing would advertise as
	// unnecessary, so the gate refuses here alongside every other lifecycle path
	// that treats the mission as blocking (handoff, automatic completion, and
	// post-archive confirmation). No additional liveness check is needed: the
	// gate above has already refused any row that is not archived.
	if data.PendingHandoffMission != "" {
		return "handoff mission undelivered — resolve the takeover brief before reclaiming (restore owns this row)"
	}
	if data.StartupStateUnknown {
		return "startup state unknown — af could not confirm which runtime owns its workspace"
	}
	if !data.UsesLocalTmux() {
		return "remote session — no local worktree to reclaim"
	}
	if data.Worktree.ExternalWorktree {
		return "external (in-place) worktree is user-owned"
	}
	if data.Worktree.RelocationRecovery != nil {
		return "worktree relocation recovery is unresolved — the archive move did not provably finish"
	}
	if data.ArchiveReport != nil && !data.ArchiveReport.Empty() {
		return "incomplete archive — retained source trees are present and need manual review"
	}
	if data.Worktree.WorktreePath == "" {
		return "record carries no archived worktree path"
	}
	// No recorded branch means no recovery handle: apply's promise is "the
	// branch is kept and named back to you", and a branchless row cannot keep
	// it — a detached archived worktree can hold commits its linked HEAD alone
	// references. The listing must not price a row a reclaim could not
	// account for (#5136 Codex round 5).
	if data.Branch == "" && data.Worktree.BranchName == "" {
		return "record carries no branch — the kept-branch recovery handle could not be named"
	}
	// The record needs an archived_at-bearing rewrite (re-archive, or a daemon
	// stamp) before it can be eligible.
	if !ArchiveTimeProvable(data) {
		return "archive time cannot be proven — record predates archived_at and updated_at"
	}
	if at := ArchiveTimeFor(data); at.IsZero() || !at.Before(archivedBefore) {
		return fmt.Sprintf("archived too recently (%s)", ArchiveTimeFor(data).Format(time.RFC3339))
	}
	return ""
}

// DirSizeBytes sums the ALLOCATED disk blocks under root (st_blocks × 512 —
// what `rm -rf` would actually free), not apparent file lengths: a sparse
// file's holes are never counted, and a hard-linked inode frees its blocks
// only when every link dies inside the deleted tree, so multiply-linked
// inodes are tracked and counted once — or not at all when a link survives
// outside root (#5136 Codex round 4). Missing roots contribute zero — a
// worktree deleted out-of-band is "already reclaimed", not an error — while
// every other failure is reported so the dry-run total cannot silently
// understate what a later --apply would reclaim.
// dirSizeMeasureTimeout bounds one walk: an archived tree on a stalled
// FUSE/NFS mount would otherwise park a WalkDir (or a DirEntry.Info lstat) in
// an uninterruptible syscall forever, and the prune listing would never reach
// the next candidate or return to the CLI (#5136 Codex round 6). On expiry the
// partial total returns with a timeout error so the caller can warn — the
// abandoned goroutine leaks one walk, the same tradeoff the bounded pointer
// checks already make for a stuck mount.
// A var so a test can cut the bound instead of staging a genuinely slow walk.
var dirSizeMeasureTimeout = 10 * time.Second

// dirSizeWalkHook is a test seam fired after each counted entry, so a test can
// park a walk mid-total and exercise the timeout arm deterministically. Nil in
// production; DirSizeBytes hands the walk its own copy, so restoring the var
// cannot race a walk still running behind its abandoned goroutine.
var dirSizeWalkHook func()

func DirSizeBytes(root string) (int64, error) {
	if root == "" {
		return 0, nil
	}
	type result struct {
		total int64
		err   error
	}
	// One walk per root at a time: a walk parked on a stalled mount stays alive
	// after its deadline, and every retry would otherwise start another behind it
	// (#5189). A caller arriving while one is still parked refuses instead.
	dirSizeFlightsMu.Lock()
	if dirSizeFlights[root] {
		dirSizeFlightsMu.Unlock()
		return 0, fmt.Errorf("a previous measurement of %s is still running — the filesystem is likely stalled", root)
	}
	dirSizeFlights[root] = true
	dirSizeFlightsMu.Unlock()
	// partial shadows the walk's running total so the deadline arm can report
	// what was measured, and hook is the test seam — both captured by value
	// for the walk goroutine, which can outlive this call.
	var partial atomic.Int64
	hook := dirSizeWalkHook
	done := make(chan result, 1)
	go func() {
		total, err := dirSizeWalk(root, &partial, hook)
		dirSizeFlightsMu.Lock()
		delete(dirSizeFlights, root)
		dirSizeFlightsMu.Unlock()
		done <- result{total, err}
	}()
	select {
	case r := <-done:
		return r.total, r.err
	case <-time.After(dirSizeMeasureTimeout):
		// Report what the walk measured before the deadline, not a bare zero
		// that would list the row as reclaiming nothing (#6770); the error
		// still tells the caller the total is partial.
		return partial.Load(), fmt.Errorf("measuring %s timed out after %s — the filesystem is likely stalled", root, dirSizeMeasureTimeout)
	}
}

var (
	dirSizeFlightsMu sync.Mutex
	dirSizeFlights   = map[string]bool{}
)

func dirSizeWalk(root string, partial *atomic.Int64, hook func()) (int64, error) {
	var total int64
	var firstErr error
	// inoKey → {blocks, nlink, links seen in-tree}. Only populated for
	// regular files with nlink>1; blocks are credited after the walk only
	// when no link to the inode survives outside root.
	type linkAcct struct {
		blocks int64
		nlink  uint64
		seen   uint64
	}
	linked := make(map[[2]uint64]*linkAcct)
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				if path == root {
					return filepath.SkipDir
				}
				return nil // an entry deleted mid-walk is already reclaimed too
			}
			if firstErr == nil {
				firstErr = err
			}
			if path == root {
				return filepath.SkipDir
			}
			return nil
		}
		if d == nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil // deleted mid-walk: already reclaimed
			}
			// A transient FUSE/NFS error here would otherwise vanish and
			// understate the reclaim with no warning (#5189).
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			// No stat_t (non-unix build): apparent size is the only measure
			// available — a coarse upper bound, still preferable to zero.
			total += info.Size()
			partial.Store(total)
			if hook != nil {
				hook()
			}
			return nil
		}
		if info.Mode().IsRegular() && stat.Nlink > 1 {
			key := [2]uint64{uint64(stat.Dev), stat.Ino}
			acct := linked[key]
			if acct == nil {
				acct = &linkAcct{blocks: stat.Blocks, nlink: uint64(stat.Nlink)}
				linked[key] = acct
			}
			acct.seen++
			return nil
		}
		total += stat.Blocks * 512
		partial.Store(total)
		if hook != nil {
			hook()
		}
		return nil
	})
	for _, acct := range linked {
		if acct.seen >= acct.nlink {
			total += acct.blocks * 512
		}
	}
	partial.Store(total)
	return total, firstErr
}
