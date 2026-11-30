package doctor

import (
	"fmt"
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
// than a delivery should take (#8022). The durable record is the only clock a
// pending swap can prove: the send attempt that produced its verdict, or the
// row's last write when no attempt is recorded — the earlier of the two is a
// lower bound on how long the transaction has really been open, so the
// reported age never overstates what the record can show. Each stuck row is
// named with its escape: the committed swap's own retry, the --delivered
// attestation when its notice may already have landed, or kill.
func checkPendingAccountSwaps(ctx *scanContext, report *Report, health daemon.HealthStatus) {
	// A pending swap's only clock lives in the daemon's global inventory — the
	// durable record rides its session rows — so a daemon that is not answering
	// leaves nothing to read: the daemon checks above already named that outage.
	// Gating on the same health every daemon-facing check shares also keeps the
	// hook-hosts property that a home with nothing to check never dials at all.
	if health.PingErr != nil {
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
		if pending == nil || inst.UserKilled {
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
		delivered := shellsuggest.PositionalCommand("af", []string{"sessions", "retry-limit", "--delivered"}, inst.Title)
		kill := shellsuggest.PositionalCommand("af", []string{"sessions", "kill"}, inst.Title)
		remedy := fmt.Sprintf("attest the notice landed with `%s`, or remove the row with `%s`", delivered, kill)
		if pending.To != "" {
			retry := shellsuggest.PositionalCommand("af", []string{"sessions", "handoff", "--account", pending.To}, inst.Title)
			remedy = fmt.Sprintf("retry the committed swap with `%s`, or %s", retry, remedy)
		}
		report.Warn(sectionDaemon, "pending account swap",
			fmt.Sprintf("session %q at %s has a %s account swap to %q pending for at least %s%s",
				inst.Title, rootSessionDisplayPath(inst), kind, pending.To, now.Sub(pendingSince).Round(time.Second), gone),
			remedy, false)
	}
}
