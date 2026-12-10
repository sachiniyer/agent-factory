package doctor

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// pendingSwapStaleThreshold is how long an account swap may stay pending
// before doctor calls it stuck (#8022). It is deliberately the same window
// the swap's own notice re-verification contract owns — the daemon's
// sendReverifyWindow (10m), after which a pane turn can no longer be
// attributed to the send and only an operator or a recovery can settle the
// obligation. A delivery that takes longer than that boundary has already
// outlived every mechanism that could retire it on its own, so the threshold
// is the contract's boundary, not an arbitrary age.
const pendingSwapStaleThreshold = 10 * time.Minute

// checkPendingAccountSwaps surfaces account swaps left pending far longer
// than a delivery should take AND that no automatic owner will retire
// (#8022). The durable record is the only clock a pending swap can prove:
// the send attempt that produced its verdict, or the row's last write when
// no attempt is recorded — the earlier of the two is a lower bound on how
// long the transaction has really been open, so the reported age never
// overstates what the record can show. Each stuck row is named with only the
// escapes it actually admits: the committed swap's own retry or restore door,
// the --delivered attestation while its verdict is still confirmable, or
// kill.
func checkPendingAccountSwaps(ctx *scanContext, report *Report, health daemon.HealthStatus) {
	// A pending swap's only clock lives in the daemon's global inventory — the
	// durable record rides its session rows — but the record itself is durable:
	// it survives a daemon restart and persists while the daemon is down. So a
	// daemon that is not answering is BLINDNESS, not a clean bill: a sweep that
	// stopped early prints a smaller problem count than one that finished, and
	// without a row plus an incomplete mark the two are indistinguishable
	// (#3466). The daemon-stopped case is the most common way for a daemon to be
	// "not answering", and there checkDaemonHealth emits only a Pass ("not
	// running; starts on demand") — not a named outage — so "the daemon checks
	// already named it" does not hold. The fail-closed treatment (a WARN row
	// naming the cause plus markIncomplete) applies only to a DEFINITE absence
	// or refusal: a dial timeout is Undetermined — the daemon may be alive but
	// busy with a saturated accept backlog (#2040) — and checkDaemonHealth
	// already names that as an advisory WARN, so marking the swap check
	// incomplete on a timeout would drive a spurious nonzero exit and tell the
	// user to start a daemon that may already be running. The timeout case
	// returns the same way a definite one does — before the inventory seam — so
	// the hook-hosts property (a home with nothing to check never dials) stays
	// intact either way.
	if health.PingErr != nil {
		timeout := false
		daemon.ClassifyPingFailure(health.PingErr).Match(
			func() {},                      // Yes: unreachable for a failed ping.
			func() {},                      // No: a refusal — fail-closed.
			func() {},                      // NotFound: absence — fail-closed.
			func(error) { timeout = true }, // Undetermined: a timeout — advisory.
		)
		if timeout {
			return
		}
		report.Warn(sectionDaemon, "pending account swap",
			"pending account swaps were not checked: the daemon is not answering ("+oneLineErr(health.PingErr)+")",
			"start the daemon (run `af`, or `af daemon install` to keep it supervised), then rerun `af doctor`", false)
		report.markIncomplete("pending account swap")
		return
	}
	instances, err := ctx.opts.sessionInventory()
	if err != nil {
		report.Warn(sectionDaemon, "pending account swap",
			"could not inspect sessions for stuck account swaps: "+oneLineErr(err),
			"rerun `af doctor` when the daemon session inventory is available", false)
		report.markIncomplete("pending account swap")
		return
	}
	now := time.Now()
	for _, inst := range instances {
		pending := inst.PendingAccountSwap
		// A startup-unknown row is a boot question, not a stuck swap: nothing
		// has proved its runtime yet, so "the swap stalled" is a state nobody
		// can show. Startup-unknown carries its own surfacing; the swap claim
		// waits for the row's runtime question to resolve first.
		if pending == nil || inst.UserKilled || inst.StartupStateUnknown || pendingSwapSchedulerOwned(inst) {
			continue
		}
		pendingSince := inst.UpdatedAt
		if !pending.MissionDeliveryAttemptAt.IsZero() && pending.MissionDeliveryAttemptAt.Before(pendingSince) {
			pendingSince = pending.MissionDeliveryAttemptAt
		}
		if pendingSince.IsZero() || now.Sub(pendingSince) < pendingSwapStaleThreshold {
			continue
		}
		kind := "automatic"
		if pending.Manual {
			kind = "manual"
		}
		gone := ""
		if inst.Liveness == session.LiveLost || inst.Liveness == session.LiveDead {
			gone = " and its runtime is recorded gone"
		}
		report.Warn(sectionDaemon, "pending account swap",
			fmt.Sprintf("session %q at %s has a %s account swap to %q pending for at least %s%s",
				inst.Title, rootSessionDisplayPath(inst), kind, pending.To, now.Sub(pendingSince).Round(time.Second), gone),
			strings.Join(pendingSwapRemedies(inst), ", or "), false)
	}
}

// pendingSwapSchedulerOwned is the scheduler's own admission lifted to
// InstanceData (#8022): ResumeLimitedSessions retries a committed swap parked
// at a limit wall — including the incoming account's, which can legitimately
// pend for hours — or a committed manual swap on a live row, but only while
// the delivery verdict permits an automatic retry (never attempted or
// positively missed). A row matching that admission is mid-flight, not
// stuck: the poll's own owner already holds it, so doctor stays silent.
func pendingSwapSchedulerOwned(inst session.InstanceData) bool {
	pending := inst.PendingAccountSwap
	if pending == nil || inst.StartupStateUnknown {
		return false
	}
	resumable := inst.Liveness == session.LiveLimitReached ||
		(pending.Manual && (inst.Liveness == session.LiveRunning || inst.Liveness == session.LiveReady))
	if !resumable {
		return false
	}
	return !pendingSwapDeliveryUnconfirmed(pending)
}

// pendingSwapDeliveryUnconfirmed is the InstanceData half of
// Instance.PendingAccountSwapDeliveryUnconfirmed: only positive non-delivery
// or a never-attempted send may be retried automatically — every other
// verdict may already have submitted.
func pendingSwapDeliveryUnconfirmed(p *session.AccountSwapData) bool {
	return p.ReplacementPanesStarted && p.MissionDeliveryStatus != "" &&
		p.MissionDeliveryStatus != session.PromptNotDelivered
}

// pendingSwapCommitted is the InstanceData half of the committed-swap test:
// the record's To IS the session's Account — written in one critical section,
// so that equality is sound proof of commitment — and the selection is
// consistent with the record's kind. The backend-capability half of the
// daemon's test cannot be judged from a snapshot; a row failing it still
// refuses with its own message.
func pendingSwapCommitted(inst session.InstanceData) bool {
	pending := inst.PendingAccountSwap
	return pending != nil && pending.To != "" && pending.To == inst.Account &&
		(inst.AccountAutoSelected || pending.Manual)
}

// pendingSwapConfirmable is the InstanceData half of
// CanConfirmPendingAccountSwapDelivery: the --delivered attestation is
// admitted only while the durable verdict is still confirmable and the row's
// liveness class can carry the attestation's meaning.
func pendingSwapConfirmable(inst session.InstanceData) bool {
	pending := inst.PendingAccountSwap
	if pending == nil || inst.UserKilled || inst.Liveness == session.LiveArchived ||
		(inst.InFlightOp != session.OpNone && inst.InFlightOp != session.OpRespawning) {
		return false
	}
	knownLive := inst.Liveness == session.LiveRunning || inst.Liveness == session.LiveReady ||
		inst.Liveness == session.LiveLimitReached
	restorable := inst.Liveness == session.LiveLost || inst.Liveness == session.LiveDead
	if !inst.StartupStateUnknown && !knownLive && !restorable {
		return false
	}
	return pending.ReplacementPanesStarted &&
		(pending.MissionDeliveryStatus == session.PromptSentUnverified ||
			pending.MissionDeliveryStatus == session.PromptCouldNotConfirm ||
			pending.MissionDeliveryStatus == session.PromptDelivered)
}

// pendingSwapRemedies lists ONLY the escapes this row admits, cheapest first:
// the --delivered attestation while the verdict is confirmable, the committed
// swap's own door — restore for a recorded-dead row, the handoff retry for a
// live one — and kill as the destructive exit (#8022).
//
// Every command carries the session's own project: the inventory spans every
// project the daemon holds, but these verbs default --repo to the caller's
// current directory — a same-titled session there would otherwise take the
// action this row was reported for (#8022 review). A record with no RepoPath
// cannot spell its scope as a path, so those remedies stay title-scoped; the
// warning already names its display path.
func pendingSwapRemedies(inst session.InstanceData) []string {
	scoped := func(argv []string) []string {
		if inst.Worktree.RepoPath == "" {
			return argv
		}
		return append(argv, "--repo", inst.Worktree.RepoPath)
	}
	var remedies []string
	if pendingSwapConfirmable(inst) {
		delivered := shellsuggest.PositionalCommand("af", scoped([]string{"sessions", "retry-limit", "--delivered"}), inst.Title)
		remedies = append(remedies, fmt.Sprintf("attest the notice landed with `%s`", delivered))
	}
	if pendingSwapCommitted(inst) {
		if inst.Liveness == session.LiveLost || inst.Liveness == session.LiveDead {
			restore := shellsuggest.PositionalCommand("af", scoped([]string{"sessions", "restore"}), inst.Title)
			remedies = append(remedies, fmt.Sprintf("restore it under the committed account with `%s`", restore))
		} else {
			retry := shellsuggest.PositionalCommand("af", scoped([]string{"sessions", "handoff", "--account", inst.PendingAccountSwap.To}), inst.Title)
			remedies = append(remedies, fmt.Sprintf("retry the committed swap with `%s`", retry))
		}
		// Only the operator's own transaction has the abandon door (#8145):
		// a handoff to a different agent or account. A delivered verdict
		// belongs to the confirm path, never the abandon.
		if inst.PendingAccountSwap.Manual &&
			inst.PendingAccountSwap.MissionDeliveryStatus != session.PromptDelivered {
			remedies = append(remedies, "hand off to a different agent or account to abandon it")
		}
	}
	kill := shellsuggest.PositionalCommand("af", scoped([]string{"sessions", "kill"}), inst.Title)
	return append(remedies, fmt.Sprintf("remove the row with `%s`", kill))
}
