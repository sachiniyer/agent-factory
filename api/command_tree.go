package api

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// The command-tree wiring for the `af sessions`, `af tasks` and `af projects`
// groups: every flag registration and AddCommand assembly those trees share,
// run once at package init. The read paths, title lookups and --json output
// helpers the commands call live in api.go and the sessions_*/tasks_* files;
// newer groups (ask, mail, proposals) keep their own per-command init beside
// the command they wire. Split out of api.go for the file-length limit.
func init() {
	// --repo flag on each top-level subcommand. The flag name stays --repo (a
	// technical git term), but the help reads "project" — the user-facing noun
	// the TUI and web share for a repo's session grouping (#1749).
	//
	// The usage states the DEFAULT, not just the flag: every session and task
	// command resolves the current directory's project unless --repo names one
	// (#1893), and that default is the thing a reader needs to know before
	// deciding whether they need the flag at all.
	const repoFlagUsage = "Path to the project's git repository (default: the current directory's project)"
	SessionsCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)
	TasksCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)

	// Opt-in envelope output. Defaults OFF so existing scripts keep parsing the
	// bare payload; --json wraps stdout/stderr in the {data,error} Envelope that
	// the CLI and the later HTTP server share (#1029). Bound to both groups'
	// PersistentFlags (like --repo) so it works on every subcommand.
	const jsonFlagUsage = "Wrap output in the {data,error} JSON envelope (default: bare payload)"
	SessionsCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)
	TasksCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)

	// Sessions
	sessionsCreateCmd.Flags().StringVar(&createNameFlag, "name", "", "Session title (alternative to positional <title>)")
	sessionsCreateCmd.Flags().StringVar(&createPromptFlag, "prompt", "", "Initial prompt to send")
	sessionsCreateCmd.Flags().StringVar(&createProgramFlag, "program", "", "Program to run (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	sessionsCreateCmd.Flags().StringVar(&createAccountFlag, "account", "", "Credential account `name` to run the agent as (register it with af accounts add; defaults to this project's default_accounts entry for the agent, else the ambient identity)")
	sessionsCreateCmd.Flags().BoolVar(&createHereFlag, "here", false, "Run in the repo's existing working tree at its current branch (no new worktree/branch; kill preserves both)")
	sessionsCreateCmd.Flags().BoolVar(&createInPlaceFlag, "in-place", false, "Alias for --here")
	// The enum comes from config.SupportedBackendsString() so the help can never
	// advertise a stale set — but knowing a backend EXISTS is not knowing this
	// project can use it, which is what "af sessions backends" answers (#1933).
	// Naming that verb here is the only place a --backend reader will look.
	sessionsCreateCmd.Flags().StringVar(&createHostFlag, "host", "", "Listed host to run the session on, by name from the global host list (af config set hosts …); implies --backend ssh. Run \"af sessions backends\" to see each host and whether it is usable")
	sessionsCreateCmd.Flags().StringVar(&createBackendFlag, "backend", "", "Runtime to run the session on (one of: "+config.SupportedBackendsString()+"; defaults to the repo's backend config, then your default_backend setting, then local). docker runs the session in a container (set docker.image in the repo config); ssh runs it on a remote host (set ssh.host in the repo config). Run \"af sessions backends\" for which of these this project can actually use, and why not")
	// The tree's create overrides (#8235 PR 3): absent, the daemon stamps the
	// parent from WHO created the session — the session whose pane this ran
	// in, or nothing for an operator create.
	sessionsCreateCmd.Flags().Var(&titleFlag{target: &createParentFlag}, "parent", "Parent session for the tree, by title in the same project — pass none to force a top-level session (defaults to the session this was created from, else none)")
	sessionsCreateCmd.Flags().StringVar(&createReportToFlag, "report-to", "", "Mail address this session's completion traffic reports to (a session title in this project, or human; defaults to the parent, else human)")

	// Tab addressing for `sessions preview` (#1948). The daemon's PreviewRequest
	// always carried Tab/TabID/Full and the CLI sent none of them, so `af sessions
	// preview` could only ever capture tab 0's visible screen — it could CREATE a
	// tab it had no way to read. --tab-name is the handle a person actually has;
	// --tab-id is for scripts that must not follow a reused name.
	sessionsPreviewCmd.Flags().IntVar(&previewTabFlag, "tab", 0, "Tab slot to capture, 0-based as the tab bar reads left to right (slot 0 is the agent tab)")
	sessionsPreviewCmd.Flags().StringVar(&previewTabNameFlag, "tab-name", "", "Name of the tab to capture, as reported by \"af sessions get\" (not the TUI's \"Agent\"/\"Terminal\" label); wins over --tab")
	sessionsPreviewCmd.Flags().StringVar(&previewTabIDFlag, "tab-id", "", "Stable id of the tab to capture (#1738); wins over --tab-name and --tab")
	sessionsPreviewCmd.Flags().BoolVar(&previewFullFlag, "full", false, "Capture the entire scrollback instead of the visible screen")
	sessionsPreviewCmd.Flags().BoolVar(&previewPlainFlag, "plain", false, "Strip ANSI escape sequences from the captured content")

	// --prompt is an ALIAS for the positional <prompt>, mirroring `sessions
	// create --prompt` so the two sibling verbs take the same concept the same
	// way. The positional stays supported: this is additive, not a migration.
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptPromptFlag, "prompt", "", "The prompt to send (alias for the positional <prompt>, matching 'sessions create --prompt')")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptCreateFlag, "create", false, "Auto-create the session if it doesn't exist (run from inside another session, the new session is placed under it in the tree)")
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptHostFlag, "host", "", "With --create: place a NEWLY created session on a host from your global `hosts` list, over ssh (see `af sessions backends`). If the session already exists the prompt is sent to it unchanged. Without it a new session follows the repo's backend, then your default_backend")
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptProgramFlag, "program", "", "Program to run when creating a new session (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptAllFlag, "all", false, "Broadcast the prompt to every live session in scope (current repo by default)")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptAllReposFlag, "all-repos", false, "With --all, broadcast across every repo instead of only the current/--repo one")
	// --include-root is a deprecated no-op, accepted for compatibility: the
	// reserved root session no longer exists (#8247), so a broadcast covers it
	// like every other session and the flag changes nothing.
	sessionsSendPromptCmd.Flags().Bool("include-root", false, "Deprecated no-op, accepted for compatibility: every session is included")
	// --force is a deprecated no-op. Register it without binding a package
	// variable: Cobra still accepts existing scripts' flag, but no mutable state
	// can imply that it affects the always-destructive kill operation.
	sessionsKillCmd.Flags().Bool("force", false, "Deprecated no-op, accepted for compatibility: kill always destroys the session (use 'af sessions archive' to keep it restorable)")
	sessionsKillCmd.Flags().String("id", "", "Target the session by its stable id instead of <title>")
	sessionsKillCmd.Flags().Bool("forget-record", false, "Drop ONLY af's session record for a session af cannot otherwise kill — nothing on disk is deleted, moved or deregistered; the workspace is left in place to inspect and remove by hand")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchiveSelf, "self", false, "Archive the current session (resolved via whoami); use from inside a session when your work is done")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchivePush, "push", false, "Push an ssh/sandbox session's branch to origin before archiving. Without it nothing is published: the agent stops and the workspace stays on its host (docker and hook sessions always push)")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchiveForce, "force", false, "Archive even though it drops proposal edits a sandbox session never checkpointed; without it such an archive is refused and names them")

	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffTo, "to", "", "Agent to hand the session off to (one of "+tmux.SupportedProgramsString()+")")
	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffBrief, "brief", "", "Mission for the incoming agent, replacing the session's stored prompt")

	sessionsWatchCmd.Flags().DurationVar(&watchTimeoutFlag, "timeout", 30*time.Minute, "Give up and exit non-zero if the session is not idle within this window (0 = wait forever)")
	sessionsWatchCmd.Flags().DurationVar(&watchIntervalFlag, "interval", 2*time.Second, "How often to poll the session's status")
	sessionsWatchCmd.Flags().BoolVar(&watchAllFlag, "all", false, "Watch every session in scope and return when the first one changes state (the default when no title is given)")
	sessionsWatchCmd.Flags().BoolVar(&watchIncludeCurrentFlag, "include-current", false, "Fleet form: also report sessions that are already stopped at the first poll, instead of only transitions")

	// The tab-* verbs and their tabs {create,delete,rename,reorder} aliases
	// (#1192) share the same flag globals via these binders, so the two spellings
	// stay in lockstep.
	bindTabCreateFlags(sessionsTabCreateCmd)
	bindTabCreateFlags(sessionsTabsCreateCmd)
	bindTabDeleteFlags(sessionsTabDeleteCmd)
	bindTabDeleteFlags(sessionsTabsDeleteCmd)
	bindTabRenameFlags(sessionsTabRenameCmd)
	bindTabRenameFlags(sessionsTabsRenameCmd)
	bindTabReorderFlags(sessionsTabReorderCmd)
	bindTabReorderFlags(sessionsTabsReorderCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsCreateCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsDeleteCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsRenameCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsReorderCmd)

	// Listing is project-scoped by default; --all is the explicit read-only
	// opt-in to global breadth, matching `tasks list` (#2089).
	sessionsListCmd.Flags().BoolVar(&sessionsListAllFlag, "all", false, "List sessions across every project instead of only the current one")
	sessionsListCmd.Flags().BoolVar(&sessionsListLiveFlag, "live", false, "Exclude archived sessions")
	// The vocabulary comes from session's canonical Liveness ↔ name table, which
	// is also what every row's `liveness_name` is spelled from (#3631) — so the
	// help can never advertise a word the payload does not report, or miss one it
	// does. It names liveness_name and NOT status_name deliberately: status_name
	// spells the legacy axis, which has no word for loading/deleting and reads
	// `ready` for a limit-reached row, so pointing users at it here would send
	// them to a filter value that selects a different set of rows than they read.
	sessionsListCmd.Flags().StringArrayVar(&sessionsListStatusesFlag, "status", nil,
		fmt.Sprintf("Filter by lifecycle status; repeat for more than one (%s). Matches each row's liveness_name; status_name names the legacy status integer and is not a filter value",
			strings.Join(session.LivenessNameList(), ", ")))
	sessionsListCmd.Flags().Var(ageDurationFlag{&sessionsListMaxAgeFlag}, "max-age", "Only list sessions created within this duration (for example 24h or 7d)")
	sessionsListCmd.Flags().IntVar(&sessionsListLimitFlag, "limit", 0, "Return at most N sessions after filtering (must be greater than 0 when set; omitted is unbounded)")

	SessionsCmd.AddCommand(sessionsListCmd)
	SessionsCmd.AddCommand(sessionsGetCmd)
	SessionsCmd.AddCommand(sessionsCreateCmd)
	SessionsCmd.AddCommand(sessionsBackendsCmd)
	SessionsCmd.AddCommand(sessionsSendPromptCmd)
	SessionsCmd.AddCommand(sessionsTabCreateCmd)
	SessionsCmd.AddCommand(sessionsTabDeleteCmd)
	SessionsCmd.AddCommand(sessionsTabRenameCmd)
	SessionsCmd.AddCommand(sessionsTabReorderCmd)
	SessionsCmd.AddCommand(sessionsTabsCmd)
	SessionsCmd.AddCommand(sessionsPreviewCmd)
	SessionsCmd.AddCommand(sessionsWatchCmd)
	SessionsCmd.AddCommand(sessionsKillCmd)
	SessionsCmd.AddCommand(sessionsArchiveCmd)
	SessionsCmd.AddCommand(newSessionsAttentionCmd())
	SessionsCmd.AddCommand(newSessionsReparentCmd())
	SessionsCmd.AddCommand(sessionsHandoffCmd)
	SessionsCmd.AddCommand(sessionsRetryLimitCmd)
	SessionsCmd.AddCommand(sessionsSetConversationCmd)
	// The escape hatch for recovery's refusal to reap a reachable sandbox without
	// pushing it first (#2923). Per-command and per-session on purpose — the
	// refusal names this exact invocation, and no config key restores the
	// data-losing behaviour globally.
	sessionsRestoreCmd.Flags().Bool("force-reap", false,
		"replace the sandbox without reconnecting to it or pushing its work first (deletes its workspace: uncommitted files, unpushed commits and uncheckpointed proposal edits are lost)")
	SessionsCmd.AddCommand(sessionsRestoreCmd)

	sessionsPruneCmd.Flags().StringVar(&sessionsPruneOlderThanStr, "older-than", "",
		"Report sessions archived longer than this duration ago (required, for example 30d or 720h for thirty days)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneApplyFlag, "apply", false,
		"Delete the archived worktrees the dry run lists (the branch is kept; the row stays as a pruned tombstone)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneYesFlag, "yes", false,
		"With --apply: skip the confirmation prompt (required when stdin is not a terminal)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneAllFlag, "all", false,
		"Span every project instead of only the current/--repo one")
	sessionsPruneCmd.Flags().StringVar(&sessionsPruneIDFlag, "id", "",
		"Limit the run to the session with this stable id; exits non-zero, naming the reason, when that session is skipped")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneForgetRecordFlag, "forget-record", false,
		"Mark skips taken on identity grounds; with --apply, drop those rows' af records while leaving their directories in place")
	SessionsCmd.AddCommand(sessionsPruneCmd)
	SessionsCmd.AddCommand(sessionsAttachCmd)
	SessionsCmd.AddCommand(sessionsWhoamiCmd)

	// Projects (repo groupings, #1735)
	ProjectsCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)
	ProjectsCmd.AddCommand(projectsListCmd)
	ProjectsCmd.AddCommand(newProjectsAddCmd())
	ProjectsCmd.AddCommand(projectsRebindCmd)
	ProjectsCmd.AddCommand(projectsColorCmd)
	ProjectsCmd.AddCommand(projectsDeleteCmd)

	// Tasks
	tasksAddCmd.Flags().StringVar(&taskAddNameFlag, "name", "", "Task name (required)")
	tasksAddCmd.Flags().StringVar(&taskAddPromptFlag, "prompt", "", "Prompt to send (required for --cron tasks; --watch-cmd tasks default to the emitted line, with {{line}} substituted when present)")
	tasksAddCmd.Flags().StringVar(&taskAddCronFlag, "cron", "", "Cron expression (exactly one of --cron / --watch-cmd)")
	tasksAddCmd.Flags().StringVar(&taskAddWatchCmdFlag, "watch-cmd", "", "Long-running watch command; each stdout line triggers the task (exactly one of --cron / --watch-cmd)")
	tasksAddCmd.Flags().StringVar(&taskAddTargetSessionFlag, "target-session", "", "Deliver the prompt into this session (auto-created if missing); empty creates a new session per run")
	tasksAddCmd.Flags().StringVar(&taskAddHostFlag, "host", "", "Place each session this task creates on a host from your global `hosts` list, over ssh (see `af sessions backends`); empty uses the repo's backend, then local — task sessions never follow default_backend. A name that is not in the list is refused")
	tasksAddCmd.Flags().IntVar(&taskAddMaxConcurrentRunsFlag, "max-concurrent-runs", 0, "Cap how many sessions this watch task may have in flight at once; excess events are queued in order instead of spawning runs, subject to the durable queue's retention limits (0 = unlimited; --watch-cmd tasks without --target-session only)")
	tasksAddCmd.Flags().StringVar(&taskAddDeliverFlag, "deliver", "", "How each run reaches --target-session: mail (stores the prompt as af mail from task:<id>; the session is told to run af mail check once it is idle) or prompt (types the prompt into the session). Omitted, each run is "+task.DeliverDefaultSummary+". mail requires --target-session")
	tasksAddCmd.Flags().StringVar(&taskAddOnCompleteFlag, "on-complete", "", "What happens to the session a run spawns once it finishes: keep (default, leaves it in place), archive (restorable, but retains its whole worktree), or kill (reclaims the worktree and prunes the session's branch). Not for --target-session tasks, whose session is meant to be reused")
	tasksAddCmd.Flags().StringVar(&taskAddProgramFlag, "program", "", "Program to run (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	tasksAddCmd.MarkFlagRequired("name")

	// --all is the explicit opt-in to cross-project breadth for the one
	// read-only listing command that has a project default (#1893). It is
	// deliberately NOT offered on the id-taking commands: widening a mutation
	// to "every project" is never what a caller means — they mean one other
	// project, which --repo names precisely.
	tasksListCmd.Flags().BoolVar(&tasksListAllFlag, "all", false, "List tasks across every project instead of only the current one")

	tasksUpdateCmd.Flags().StringVar(&taskUpdateNameFlag, "name", "", "New task name")
	tasksUpdateCmd.Flags().StringVar(&taskUpdatePromptFlag, "prompt", "", "New prompt")
	tasksUpdateCmd.Flags().StringVar(&taskUpdatePromptFileFlag, "prompt-file", "", "Read the new prompt verbatim from a local file (mutually exclusive with --prompt)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateCronFlag, "cron", "", "New cron expression (clears watch-cmd)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateWatchCmdFlag, "watch-cmd", "", "New watch command (clears cron)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateTargetSessionFlag, "target-session", "", "New target session; pass an empty value to revert to a new session per run")
	tasksUpdateCmd.Flags().IntVar(&taskUpdateMaxConcurrentRunsFlag, "max-concurrent-runs", 0, "New in-flight session cap for this watch task; pass 0 to revert to unlimited")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateHostFlag, "host", "", "New host for the sessions this task creates (a name from your global `hosts` list); pass an empty value (--host \"\") to clear it")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateDeliverFlag, "deliver", "", "New delivery mode: mail (stores af mail for the target session), prompt (types into it), or \"\" for the default ("+task.DeliverDefaultSummary+"); mail requires a target session")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateOnCompleteFlag, "on-complete", "", "New spawned-session lifecycle: keep, archive, or kill; pass keep to revert to leaving sessions in place")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateProjectPathFlag, "project-path", "", "Move the task to this git repository (distinct from --repo, which scopes its current project)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateEnabledFlag, "enabled", "", "Enable or disable the task (true/false)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateProgramFlag, "program", "", "New program to run (one of: "+tmux.SupportedProgramsString()+"; leave unset to keep the current one)")

	TasksCmd.AddCommand(tasksListCmd)
	TasksCmd.AddCommand(tasksGetCmd)
	TasksCmd.AddCommand(tasksShowCmd)
	TasksCmd.AddCommand(tasksAddCmd)
	TasksCmd.AddCommand(tasksUpdateCmd)
	TasksCmd.AddCommand(tasksRemoveCmd)
	TasksCmd.AddCommand(tasksRestartCmd)
	TasksCmd.AddCommand(tasksRunCmd)
}
