package daemon

import (
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// startInstancePollLoop runs the daemon's status poll for the lifetime of the
// daemon: the tick that refreshes instances, computes liveness, and drives the
// self-healing passes that depend on it. Extracted verbatim from RunDaemon
// (#2212) — the ordering comments below are the contract between the passes, so
// the sequence is load-bearing, not incidental.
//
// pollInterval seeds the ticker; a daemon_poll_interval change re-arms it in
// place through manager.pollReloadCh. The loop body runs once before the first
// ticker wait, so the first pass happens right after the restore.
func startInstancePollLoop(manager *Manager, pollInterval time.Duration, stopCh <-chan struct{}, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			if err := manager.RefreshInstances(); err != nil {
				log.WarningLog.Printf("failed to refresh daemon instances: %v", err)
			}

			// Run the deferred startup orphan sweep if this refresh repaired every
			// skipped repo (drained skippedRepos to empty). A no-op unless the
			// startup sweep was deferred for a known-incomplete session view; once
			// the view is complete the destructive pass runs with no restart. The
			// sweep runs on a separately tracked worker (not inline here) so its
			// external Docker list/reap cannot suspend the maintenance passes
			// below on an unavailable engine or a large orphan set.
			launchDeferredOrphanSweepIfReady(manager, stopCh, wg)

			// Compute and persist each session's status (Ready/Dead/Running). The
			// daemon is the sole
			// owner of status now (#935/#960 PR 5): it computes the liveness here
			// and the TUI renders it from Snapshot instead of computing its own.
			manager.RefreshStatuses()

			// Always-ensure the root agent for repos opted in via root_agents
			// (#1106). Runs after RefreshStatuses so a root whose tmux died is
			// marked Dead and its heal STARTED in the same tick; the loop body
			// runs once before the first ticker wait, so the first ensure
			// happens right after the restore. root_agents is read from the
			// daemon's startup config; changing it takes effect on the next
			// daemon restart.
			//
			// This pass never blocks on a (re-)create. It used to, priced here
			// as "briefly, for a rare backoff-throttled event" — true of a
			// healthy filesystem, and with no upper bound on a stalled one,
			// since a create's first act is an unbounded `git rev-parse` on the
			// configured repo. One unreachable checkout therefore stopped every
			// pass below this line for every session on the box. Since #3721 the
			// create runs on its own goroutine and this pass only launches it.
			manager.EnsureRootAgents()

			// Best-effort restore of Lost sessions (#1108): the general form
			// of the root self-heal, for every session whose tmux vanished
			// with no kill on record. Runs after RefreshStatuses (which marks
			// them Lost) and after EnsureRootAgents (which owns the reserved
			// root title). Backoff-throttled per session, like root-ensure.
			manager.RestoreLostSessions()

			// Arm a conversation capture for any live Codex row that has none —
			// the daemon restarted into it, or it predates capture (#6769).
			// Runs after RestoreLostSessions so a row the pass just re-spawned
			// is seen on its real liveness, and admission itself is cheap: the
			// armed loop, not this pass, owns the per-attempt store walk.
			manager.ArmConversationCaptures()

			// Retry any SETTLEMENT write that did not land — the writes that record
			// the outcome of an irreversible step (#2781, #2883). A no-op unless a
			// write actually failed, and it holds each row's op-lock, so a session
			// another pass is still inside is skipped rather than checkpointed
			// half-built.
			//
			// BEFORE each pass that can CONSUME the state an owed settlement
			// contradicts — which is why it is called twice, not once. A handoff
			// parked at a usage limit has moved its mission into Prompt and cleared
			// the pending marker in memory while disk still carries it, so a pass
			// that sends that prompt and then dies leaves the next daemon to deliver
			// the same mission again: the #2781 duplicate, re-entered through pass
			// ordering.
			//
			// One call cannot cover it. This one retires whatever earlier ticks and
			// RPCs left owed; the second, below, retires what ResumePendingHandoffs
			// may have just created — its own limit-park settlement can fail, and
			// ResumeLimitedSessions runs immediately after and can auto-resume a row
			// whose reset time has already passed. Both are no-ops when nothing is
			// owed.
			manager.FlushOwedSettlements()

			// Complete a handoff mission whose post-swap checkpoint survived a
			// daemon restart before delivery was confirmed. This runs after status
			// and Lost recovery so it acts only on a positively ready pane, and
			// before limit resume so a newly observed incoming limit can inherit the
			// exact rendered mission in the same tick.
			manager.ResumePendingHandoffs()

			// Opt-in auto-resume of usage-limit-blocked sessions (#1146 PR3):
			// re-prompt a LiveLimitReached row once its limit window elapsed. A
			// no-op unless limit_auto_resume is set, so a default install keeps
			// a limit surface-only. Runs after RestoreLostSessions because a
			// session must be settled onto its liveness first; it borrows the
			// same per-session op-lock discipline.
			// The second flush (see above): ResumePendingHandoffs can have parked a
			// mission at a usage limit and failed that settlement moments ago, and
			// the auto-resume below is exactly the pass that would then consume it.
			manager.FlushOwedSettlements()

			manager.ResumeLimitedSessions()

			// Usage-reading proofs for stored walls are folded into durable
			// retractions by a DEDICATED goroutine
			// (startAccountLimitReconcileLoop), never here: the durable scan
			// and per-account rollout reads it owns are megabytes of work and
			// must never suspend this 1 Hz loop (#6776 1d, #6802 review).

			// Report proposal docs that changed on disk to open Docs tabs. A stat
			// of each watched doc; it commits nothing.
			manager.ScanProposals()

			// Deliver owed proposal rules contracts to sessions whose panes
			// can take them. A delivery runs on its own goroutine, so it never
			// holds this loop.
			manager.deliverOwedProposalBriefs()

			// The disk-pressure watch (#6979): statfs the filesystems backing
			// the AF home and each session's worktree parent, gated to at most
			// once a minute — never per operation — and edge-logging one
			// WARNING when a filesystem crosses under the warn watermark and
			// one INFO when it recovers. Runs on the poll cadence so the loop
			// body executes it before the first tick, and each statfs is
			// bounded so a stalled mount cannot stall the passes below.
			manager.checkDiskPressure()

			// Handle stop before ticker.
			select {
			case <-stopCh:
				return
			case <-manager.pollReloadCh:
				// daemon_poll_interval changed via ApplyConfig (#2480): reset the
				// ticker to the new cadence in place — no dropped poll goroutine, no
				// session touched. Validated positive at config-set time; guard
				// anyway since Reset panics on a non-positive duration.
				if next := time.Duration(manager.Config().DaemonPollInterval) * time.Millisecond; next > 0 {
					ticker.Reset(next)
				}
			case <-ticker.C:
			}
		}
	}()
}
