package api

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// setAttentionViaDaemon is the daemon seam, overridable in tests.
var setAttentionViaDaemon = routedSetAttention

// attentionClearKey resolves the set_at of a session's open attention request
// for a keyed clear — the timestamp the clearer observed, which the daemon's
// ClearAttention retires only while it is still the request on the row. The web
// chip × and the TUI `!` capture the same key from the row they displayed; the
// CLI reads it from the resolved session. A session with no open request has
// nothing to clear, and the daemon rejects an unkeyed clear, so surface that
// here rather than dispatch a request that cannot succeed.
func attentionClearKey(data *session.InstanceData) (string, error) {
	if data.Attention == nil || data.Attention.SetAt.IsZero() {
		return "", fmt.Errorf("session %q is not asking for attention; nothing to clear", data.Title)
	}
	return data.Attention.SetAt.UTC().Format(time.RFC3339Nano), nil
}

func newSessionsAttentionCmd() *cobra.Command {
	var self, clear bool
	var reason string
	cmd := &cobra.Command{
		Use:   "attention [<title>]",
		Short: "Ask the user for attention, or clear the request",
		Long: `Mark a session as needing the user. The web rail shows a blinking yellow
dot on the row (the TUI draws "!"), and the reason in the row tooltip.

Agents run this with --self only when they are blocked on a decision or
question that only the user can answer, as the last step before they stop.
They do not run it when a task has simply finished.

The request clears when the user submits a line in the agent pane or sends a
prompt of their own, presses ! on the row in the TUI, dismisses it from the
session header in the web UI, or when the agent starts work again after it
went idle. A prompt from another session, a task or a mail nudge is not the
user: it does not clear the request, and neither does the work it starts.
--clear removes the request it last observed, keyed by its timestamp, so a
newer request raised in the meantime is not erased.`,
		Example: `  af sessions attention --self --reason "Pick option A or B in the summary above"
  af sessions attention --self --clear
  af sessions attention my-session --clear`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			defer log.Close()

			if clear && reason != "" {
				return jsonError(fmt.Errorf("cannot combine --clear with --reason"))
			}
			var id, title, repoID, setAt string
			// scope stays zero for --self: the session's own record chose the
			// repo, so a miss there is not a statement about a lookup scope.
			var scope lookupScope
			if self {
				if len(args) == 1 {
					return jsonError(fmt.Errorf("cannot combine --self with a <title> argument; --self targets the current session"))
				}
				data, err := resolveSelfSession()
				if err != nil {
					return jsonError(fmt.Errorf("--self must be run from inside an af session: %w", err))
				}
				id, title, repoID = data.ID, data.Title, sessionRepoID(data)
				if clear {
					if setAt, err = attentionClearKey(data); err != nil {
						return jsonError(err)
					}
				}
			} else {
				if len(args) == 0 {
					return jsonError(fmt.Errorf("a session <title> is required (or pass --self to target the current session)"))
				}
				var err error
				// The request goes to the TARGETED daemon (routedSetAttention), so the
				// scope is the one every other routed session verb uses: against a
				// remote daemon the client's cwd names a repo that exists here, not there.
				scope, err = resolveLookupScope()
				if err != nil {
					return jsonError(err)
				}
				repoID, title = scope.RepoID, args[0]
				if clear {
					// A keyed clear names the request the row showed when the
					// command ran, the same key the web chip × and the TUI `!`
					// dispatch — resolve the row the other routed session reads
					// do, so a newer request raised in the meantime survives.
					data, _, err := getSessionByTitleInScope(scope.RepoID, title)
					if err != nil {
						return jsonError(scope.nameMiss(title, err))
					}
					if setAt, err = attentionClearKey(data); err != nil {
						return jsonError(err)
					}
				}
			}

			resp, err := setAttentionViaDaemon(daemon.SetAttentionRequest{
				ID: id, Title: title, RepoID: repoID, Reason: reason, Clear: clear, SetAt: setAt,
			})
			if err != nil {
				return jsonError(scope.nameMiss(title, err))
			}
			return jsonOut(map[string]any{"ok": true, "id": resp.ID, "title": resp.Title, "attention": !clear})
		},
	}
	cmd.Flags().BoolVar(&self, "self", false, "Target the current session (resolved via whoami)")
	cmd.Flags().StringVar(&reason, "reason", "", "Short note that tells the user what you need")
	cmd.Flags().BoolVar(&clear, "clear", false, "Remove the attention request")
	return cmd
}
