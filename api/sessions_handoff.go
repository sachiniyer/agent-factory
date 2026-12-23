package api

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

var (
	sessionsHandoffTo      string
	sessionsHandoffBrief   string
	sessionsHandoffAccount string
	sessionsHandoffBackend string
	sessionsHandoffDiscard bool
	sessionsHandoffDryRun  bool
)

// handoffSessionViaDaemon is the daemon seam, matching the other session verbs
// in api/sessions.go so tests can substitute it.
var handoffSessionViaDaemon = routedHandoffSession

// checkSessionMoveViaDaemon is --dry-run's daemon seam.
var checkSessionMoveViaDaemon = routedCheckSessionMove

var sessionsHandoffCmd = &cobra.Command{
	Use:   "handoff <title>",
	Short: "Continue a session under a different agent, in place",
	Long: `Hand a session's work over to another agent or account without losing it.

Use --account to choose a registered account. Omit --to to keep the same
agent and stored prompt, or combine both flags to change agent and account.
A manual handoff moves an explicit account pin; automatic rotation still
respects it. Targets with current usage-limit evidence are refused on a
local session; an off-box account rotation does not re-check the ledger.

An account belongs to one agent, so a scoped session that changes agents
must name the incoming agent's account with --account — unless the target
has no account support at all, which drops the scope instead and reports
it on from_account. What decides capability is the command the target
resolves to, not the enum: program_overrides can make aider launch codex
(a codex account is then required) or codex launch something unscopable
(the scope is dropped). A resolved command af cannot classify as an agent
at all — a wrapper like "npx codex" may launch an account-capable agent
underneath — refuses rather than drop the pin on an unproven answer. The
drop is one-way: handing back to an account-capable agent later does not
restore it, so name the account again with --account. Dropping the scope
restarts only the agent pane, so a session with shell, process, or VS Code
sibling tabs is refused until those tabs are closed — they would keep
running under the dropped account's environment.

The session keeps its identity, its git worktree, and its branch — only the
agent process changes. A different agent starts a fresh conversation and is
given a mission brief: the session's goal, and what is already on the branch.

A same-agent account handoff (--account alone, or --to naming the current
agent) keeps the conversation for claude and codex on a local worktree: af copies
the transcript into the new account's home and resumes it. If that copy cannot be
made, the new account starts a fresh conversation, and its brief says why. An
off-box (listed-host sandbox) account swap cannot reach the previous account's
transcript and always starts a fresh conversation with a notice saying why.

The output's conversation object reports the same outcome to the caller:
carried=true when the transcript was copied and resumed, or carried=false
with carry_failure naming why the replacement starts fresh — a copy that
could not be made, a sandbox store af cannot reach, or a different program
that cannot read its predecessor's transcript. A completed handoff's ledger
entry keeps the same answer under 'af sessions get'.

This is the answer to an agent that has stopped and cannot continue — most often
one blocked at its provider's usage limit, where the alternative is waiting for
the window to reset (see 'af sessions list' for a [limit] badge, and
docs/usage-limits.md for the waiting path).

Agent conversations are not portable between providers: after a cross-agent
handoff the incoming agent cannot read what its predecessor was thinking, only
the working tree and the git history. The brief points it at both. Because of
that, a handoff is recorded — the swap and the branch tip at the moment it
happened — so a reviewer reading the resulting diff can tell which agent wrote
which part. An off-box account rotation is the exception: it updates the
session's account and runtime metadata only, with no handoff record and no
recorded branch tip.

Local-worktree sessions, ssh/sandbox sessions whose agent-server advertises
agent-swap, and an already account-scoped listed-host ssh/sandbox session whose
agent-server advertises account-swap (same-agent --account only, rotating its
existing scope) can be handed off in place: the sandbox's agent-server swaps the
agent in the same workspace and resolves the new agent's program on its own host.
A cross-agent --to on an account-scoped sandbox session, and any handoff on
docker or hook sessions, cannot be handed off yet.

--backend hook moves a local session to a provision_cmd hook sandbox, keeping
its title, mailbox, parent, account and branch. It changes one thing, so it
cannot be combined with --to or --account. The agent must be idle; it is
stopped first. A claude or codex conversation is copied to the sandbox,
verified there, never over a different file, and counted as carried once the
sandbox's launch resumes it; the agent gets a short notice (plus --brief). The
local transcript stays where it is. Any other agent, or a copy that fails, starts fresh
with a brief (--brief, or the session's stored prompt), and the output's
conversation.carry_failure says why.
Committed work and uncommitted and untracked files move and are verified on
arrival; files git ignores (.env, node_modules) do not. The old local worktree
is kept, moved aside under <worktree root>/.af-moved/ and detached, and the
output's left_behind names it. A move takes minutes. If it fails, the session
goes on where it was. If the sandbox cannot be confirmed gone after a failure,
the move is held: no agent runs until a retry confirms it gone, and
'af sessions kill' still works; a held move exits non-zero. Ctrl-C while it
waits stops only the waiting: the move goes on in the daemon, and
'af sessions get' shows where it is.

--backend local moves a session in a provision_cmd hook sandbox back to a local
worktree, on the same branch (a launch_cmd sandbox is refused). Its committed
work fast-forwards the local branch (a branch that has diverged, or is checked
out elsewhere, is refused), and its uncommitted and untracked files are
verified in the new worktree before the local setup hooks run on them. The
conversation comes back too: installed in the local store, or, when the local
copy is longer or differs, saved under <af home>/moved-conversations/<session
id>/ and named in conversation.carry_failure, with the agent starting fresh. A
conversation that can do neither refuses or rolls back the move, so the sandbox
is deleted only once its conversation is here. Only claude and codex
conversations come back; other agents are refused. Files the sandbox's git
ignores, in the checkout and in the clone's own directory, refuse the move,
listed, unless --discard-ignored leaves them to be deleted with the sandbox
(the output's ignored_deleted lists them; left_behind is set only by a move to
hook). Whatever the flags, the move is refused by another worktree, a remote
that is not a network URL (origin included), changed, untracked or flagged
files in the clone's own directory, stashes, and commits on any ref or
submodule that no network remote holds (a tag only when this repository lacks
it at the same object), and refs at a tree or a blob, which this repository
does not have at the same object; a remote-tracking ref counts as the last
state af knows of. A sandbox whose af is too old to measure this is refused; upgrade it. Files
outside the repository (the sandbox's home directory, /tmp) are not measured
and are deleted with the sandbox.

--dry-run, with --backend, checks a move without making it: the output lists
every refusal, a move back's ignored files, and whether it would move.
See docs/backends.md for the limits.

Examples:
  af sessions handoff fix-auth --account personal
  af sessions handoff fix-auth --to claude
  af sessions handoff fix-auth --to gemini --brief "finish the retry test, skip the docs"
  af sessions handoff fix-auth --backend hook
  af sessions handoff fix-auth --backend local --discard-ignored`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		title := args[0]
		if sessionsHandoffBackend != "" || sessionsHandoffDiscard || sessionsHandoffDryRun {
			return handoffBackend(title)
		}
		if sessionsHandoffTo == "" && sessionsHandoffAccount == "" {
			return jsonError(fmt.Errorf("--to, --account or --backend is required: name the agent to hand off to (one of %s)", tmux.SupportedProgramsString()))
		}
		if sessionsHandoffTo != "" && !tmux.IsSupportedProgram(sessionsHandoffTo) {
			return jsonError(fmt.Errorf("unknown agent %q: --to must be one of %s", sessionsHandoffTo, tmux.SupportedProgramsString()))
		}

		// Honor --repo scoping the way kill/archive do: an empty repoID keeps the
		// all-repo search, a non-empty one confines the swap to that repo so a
		// same-titled session elsewhere is never touched.
		scope, err := resolveLookupScope()
		if err != nil {
			return jsonError(err)
		}

		resp, err := handoffSessionViaDaemon(daemon.HandoffSessionRequest{
			Title:   title,
			RepoID:  scope.RepoID,
			To:      sessionsHandoffTo,
			Brief:   sessionsHandoffBrief,
			Account: sessionsHandoffAccount,
		})
		warning := ""
		if err != nil && apiclient.IsMutationCommitted(err) {
			warning = err.Error()
		} else if err != nil {
			return jsonError(scope.nameMiss(title, err))
		}

		output := map[string]any{
			"ok":           true,
			"title":        title,
			"from":         resp.From,
			"to":           resp.To,
			"head_sha":     resp.HeadSHA,
			"conversation": resp.Conversation,
		}
		if warning != "" {
			output["warning"] = warning
		}
		if resp.FromAccount != "" {
			output["from_account"] = resp.FromAccount
		}
		if resp.ToAccount != "" {
			output["to_account"] = resp.ToAccount
		}
		return jsonOut(output)
	},
}

// handoffBackend is `handoff --backend` (#8656): a move to another backend,
// which changes nothing else, so --to and --account are refused before the
// daemon is asked.
func handoffBackend(title string) error {
	target := sessionsHandoffBackend
	switch {
	case sessionsHandoffTo != "" || sessionsHandoffAccount != "":
		return jsonError(fmt.Errorf("--backend cannot be combined with --to or --account: a handoff changes one thing at a time; nothing was changed"))
	case sessionsHandoffDiscard && target != "local":
		return jsonError(fmt.Errorf("--discard-ignored applies only to --backend local: a move to a hook sandbox keeps ignored files in the local worktree"))
	case target != "hook" && target != "local":
		return jsonError(fmt.Errorf("unknown backend %q: --backend must be hook or local", target))
	}
	scope, err := resolveLookupScope()
	if err != nil {
		return jsonError(err)
	}
	req := daemon.HandoffSessionRequest{
		Title: title, RepoID: scope.RepoID, Brief: sessionsHandoffBrief, Backend: target, DiscardIgnored: sessionsHandoffDiscard,
	}
	if sessionsHandoffDryRun {
		check, err := checkSessionMoveViaDaemon(req)
		if err != nil {
			return jsonError(scope.nameMiss(title, err))
		}
		movable := len(check.Refusals) == 0 && (len(check.Ignored) == 0 || sessionsHandoffDiscard)
		return jsonOut(map[string]any{"ok": true, "title": title, "backend": target, "movable": movable,
			"refusals": check.Refusals, "ignored": check.Ignored})
	}
	if !envelopeOutput {
		if target == "local" {
			fmt.Fprintf(os.Stderr, "moving %q back to local: af stops the idle agent in the sandbox, brings its work and conversation here and verifies them, then starts the agent locally and deletes the sandbox\n", title)
		} else {
			fmt.Fprintf(os.Stderr, "moving %q to a hook sandbox: this takes minutes — af stops the idle agent, waits for provision_cmd, then verifies the work in the sandbox before the agent starts there\n", title)
		}
	}
	resp, err := handoffSessionViaDaemon(req)
	warning := ""
	switch {
	case err != nil && apiclient.IsMutationCommitted(err) && resp.Workspace == "":
		// Committed but not moved: the move is held, and no agent runs anywhere.
		return jsonError(fmt.Errorf("the move of %q is held: no agent runs until its sandbox is confirmed gone; the daemon keeps retrying the reap, and 'af sessions kill' still works: %w", title, err))
	case err != nil && apiclient.IsMutationCommitted(err):
		warning = err.Error() // moved; only the brief's delivery is unconfirmed
	case err != nil:
		return jsonError(scope.nameMiss(title, err))
	}
	output := map[string]any{
		"ok": true, "title": title, "from": resp.From, "to": resp.To, "head_sha": resp.HeadSHA,
		"conversation": resp.Conversation, "from_backend": resp.FromBackend, "to_backend": resp.ToBackend,
		"workspace": resp.Workspace, "left_behind": resp.LeftBehind, "ignored_deleted": resp.IgnoredDeleted,
	}
	if warning != "" {
		output["warning"] = warning
	}
	if !envelopeOutput && resp.Workspace != "" {
		if target == "local" {
			fmt.Fprintf(os.Stderr, "%q now runs locally at %s\n", title, resp.Workspace)
			switch why := resp.Conversation.CarryFailure; {
			case why != "":
				fmt.Fprintf(os.Stderr, "its conversation did not resume: %s\n", why)
			case !resp.Conversation.Carried:
				fmt.Fprintln(os.Stderr, "the sandbox held no conversation for it, so the agent starts a fresh one with the usual brief")
			}
			if len(resp.IgnoredDeleted) > 0 {
				fmt.Fprintf(os.Stderr, "ignored files deleted with the sandbox: %s\n", session.MoveSafeList(resp.IgnoredDeleted))
			}
		} else {
			fmt.Fprintf(os.Stderr, "%q now runs in the %s sandbox at %s · the old local worktree was left at %s\n", title, resp.ToBackend, resp.Workspace, resp.LeftBehind)
		}
	}
	return jsonOut(output)
}

func init() {
	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffAccount, "account", "", "Registered target account; omit --to to keep the same agent")
	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffBackend, "backend", "", "Move the session to another backend: hook (a provision_cmd sandbox) or local (back from one); not with --to or --account")
	sessionsHandoffCmd.Flags().BoolVar(&sessionsHandoffDiscard, "discard-ignored", false, "With --backend local: leave the sandbox's git-ignored files to be deleted with it instead of refusing the move")
	sessionsHandoffCmd.Flags().BoolVar(&sessionsHandoffDryRun, "dry-run", false, "With --backend: check whether the move would be refused, and list a move back's ignored files, without moving anything")
	_ = sessionsHandoffCmd.RegisterFlagCompletionFunc("backend", cobra.FixedCompletions([]string{"hook", "local"}, cobra.ShellCompDirectiveNoFileComp))
}
