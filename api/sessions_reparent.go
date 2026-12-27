package api

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
)

// reparentViaDaemon is the daemon seam, overridable in tests.
var reparentViaDaemon = routedReparentSession

// reparentRefusalLeads is every exit-2 refusal the daemon returns for a
// reparent (daemon/reparent.go), the same contract createRefusalLeads keeps.
var reparentRefusalLeads = []string{
	daemon.ReparentTargetLead,
	daemon.ReparentMissLead,
	daemon.ReparentForeignLead,
	daemon.ReparentCycleLead,
	daemon.ReparentNoIDLead,
}

func newSessionsReparentCmd() *cobra.Command {
	var to string
	var top bool
	cmd := &cobra.Command{
		Use:   "reparent <title>",
		Short: "Move a session, with everything below it, in the session tree",
		Long: `Move a session under another session of the same project, or to the top
layer. Everything below the session moves with it. The tree is for display
and routing: it grants no authority, and a stored report_to address is not
changed (a session recorded before report_to existed reports to its current
parent, as it always has).

Refusals exit 2, like create's --parent: a parent in another project, a
title that names no session, or a move under the session itself or one of
its descendants.`,
		Example: `  af sessions reparent worker-3 --to coordinator
  af sessions reparent worker-3 --top`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			defer log.Close()

			to = strings.TrimSpace(to)
			if (to == "") == !top {
				return refusalFail(createUsage("pass exactly one of --to <parent> or --top"), reparentRefusalLeads)
			}
			scope, err := resolveLookupScope()
			if err != nil {
				return jsonError(err)
			}
			title := args[0]
			resp, err := reparentViaDaemon(daemon.ReparentSessionRequest{
				Title: title, RepoID: scope.RepoID, Parent: to, Top: top,
			})
			if err != nil {
				return refusalFail(scope.nameMiss(title, err), reparentRefusalLeads)
			}
			// The moved row, like `af sessions get` prints it: parent,
			// parent_id and shown_under show where it now sits.
			return jsonOut(resp.Instance)
		},
	}
	cmd.Flags().Var(&titleFlag{target: &to}, "to", "Title of the new parent session, in the same project")
	cmd.Flags().BoolVar(&top, "top", false, "Move the session to the top layer")
	return cmd
}
