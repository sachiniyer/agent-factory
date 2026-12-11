package doctor

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// checkKillNeedsOperator surfaces sessions whose interrupted kill hit a refusal
// that cannot complete without operator action (#8265): the occupant at the
// recorded worktree path is not provably the session's, or its cleanup handle
// cannot be rebuilt. The daemon marks the durable row and stops retrying it, so
// the row otherwise sits silently forever — this check is how the operator
// finds it. Each row is listed with its record id, the archived/worktree path
// the cleanup refused on, the occupant the refusal observed when it proved one,
// and the refusal text.
//
// The mark rides the session record in the daemon's inventory, so the same
// daemon-blindness discipline as the pending-swap check applies: a daemon that
// is definitely not answering means the marks could not be enumerated, not that
// none exist.
func checkKillNeedsOperator(ctx *scanContext, report *Report, health daemon.HealthStatus) {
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
		report.Warn(sectionDaemon, "kill needs operator",
			"sessions whose kills need operator action were not checked: the daemon is not answering ("+oneLineErr(health.PingErr)+")",
			"start the daemon (run `af`, or `af daemon install` to keep it supervised), then rerun `af doctor`", false)
		report.markIncomplete("kill needs operator")
		return
	}
	instances, err := ctx.opts.sessionInventory()
	if err != nil {
		report.Warn(sectionDaemon, "kill needs operator",
			"could not inspect sessions for kills that need operator action: "+oneLineErr(err),
			"rerun `af doctor` when the daemon session inventory is available", false)
		report.markIncomplete("kill needs operator")
		return
	}
	for _, inst := range instances {
		mark := inst.KillNeedsOperator
		if mark == nil {
			continue
		}
		path := mark.Path
		if path == "" {
			path = sessionDisplayPath(inst)
		}
		var detail strings.Builder
		fmt.Fprintf(&detail, "session %q (record %s) needs operator action at %s",
			inst.Title, inst.ID, path)
		if mark.Occupant != "" {
			fmt.Fprintf(&detail, "; occupant: %s", mark.Occupant)
		}
		fmt.Fprintf(&detail, "; refusal: %s", mark.Refusal)
		report.Warn(sectionDaemon, "kill needs operator", detail.String(),
			killNeedsOperatorRemedy(inst), false)
	}
}

// killNeedsOperatorRemedy names the way out: the refusal itself says what must
// be inspected, and the retry door is the kill itself — an explicit
// `af sessions kill` retries the teardown once, which is exactly what an
// operator wants after resolving the cause (#8265). When the occupant should
// simply be left for hand cleanup, `af sessions kill --forget-record` drops
// af's record alone and never touches the workspace. Scoped to the row's own
// project like the pending-swap remedies.
func killNeedsOperatorRemedy(inst session.InstanceData) string {
	scoped := []string{"sessions", "kill"}
	if inst.Worktree.RepoPath != "" {
		scoped = append(scoped, "--repo", inst.Worktree.RepoPath)
	}
	kill := shellsuggest.PositionalCommand("af", scoped, inst.Title)
	forget := shellsuggest.PositionalCommand("af", append(append([]string{}, scoped...), "--forget-record"), inst.Title)
	return fmt.Sprintf("inspect the path and resolve the refusal, then retry once with `%s`; to leave the workspace in place and drop only af's record, run `%s`", kill, forget)
}
