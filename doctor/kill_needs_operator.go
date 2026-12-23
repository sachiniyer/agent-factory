package doctor

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

// killNeedsOperatorShown is how many marked sessions get a row of their own;
// the rest are counted in one summary row.
const killNeedsOperatorShown = 5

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
	var marked []session.InstanceData
	for _, inst := range instances {
		if inst.KillNeedsOperator != nil {
			marked = append(marked, inst)
		}
	}
	// Oldest mark first, so a rerun names the same few.
	sort.SliceStable(marked, func(a, b int) bool {
		return marked[a].KillNeedsOperator.At.Before(marked[b].KillNeedsOperator.At)
	})
	for i, inst := range marked {
		if i == killNeedsOperatorShown {
			break
		}
		mark := inst.KillNeedsOperator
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
			session.KillForgetRemedy(inst), false)
	}
	// A real install can carry more than a hundred (#8265): name the first few
	// above, then one row with the total and the way to list the rest. The
	// unlisted rows get only this row's remedy, so it keeps the off-box
	// condition KillForgetRemedy puts on each listed one: af takes the
	// operator's word that such a sandbox is gone.
	if len(marked) > killNeedsOperatorShown {
		offBox := 0
		for _, inst := range marked[killNeedsOperatorShown:] {
			if session.OffBoxForgettable(inst.BackendType) {
				offBox++
			}
		}
		remedy := "list every one, with its project, using `af sessions list --all | jq -r '.[] | select(.kill_needs_operator) | \"\\(.worktree.repo_path)\\t\\(.title)\"'`. " +
			"Each takes the remedy shown above, `af sessions kill --repo <project> --forget-record <title>` (leave out `--repo` when the project column is empty): " +
			"it drops only af's record and deletes, moves and deregisters nothing — the workspace, its branch and its git registration stay for you to inspect and remove by hand"
		switch {
		case offBox == 1:
			remedy += ". 1 of them is an ssh, sandbox or hook session: forget it only after you have confirmed its sandbox is gone, because af takes your word for it"
		case offBox > 1:
			remedy += fmt.Sprintf(". %d of them are ssh, sandbox or hook sessions: forget each only after you have confirmed its sandbox is gone, because af takes your word for it", offBox)
		}
		report.Warn(sectionDaemon, "kill needs operator",
			fmt.Sprintf("%d sessions need operator action; the oldest %d are listed above and %d more are not shown",
				len(marked), killNeedsOperatorShown, len(marked)-killNeedsOperatorShown),
			remedy, false)
	}
}
