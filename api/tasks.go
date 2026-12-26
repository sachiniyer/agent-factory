package api

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/task"

	"github.com/spf13/cobra"
)

// TasksCmd is the top-level command for task management.
var TasksCmd = &cobra.Command{
	Use:   "tasks",
	Short: "Manage tasks",
}

// Task operations are daemon-owned (#1029 PR 3): the daemon is the sole task
// writer among clients and reloads its own scheduler/watchers in-process, so
// there is no separate ReloadTasks poke. Writes (add/update/remove/trigger)
// take the SPAWNING path (callDaemon/EnsureDaemon) — a task is not schedulable
// without a running daemon. Reads (list/get) take the NON-SPAWNING path with a
// disk fallback so a read-only command never launches a daemon (scripts, CI).
// Held in vars so tests can inject the RPC client without dialing — or
// spawning — a real daemon.
var (
	daemonListTasksNoSpawn = daemon.ListTasksNoSpawn
	daemonAddTask          = daemon.AddTask
	daemonUpdateTask       = daemon.UpdateTask
	daemonRemoveTask       = daemon.RemoveTask
	daemonRestartTask      = daemon.RestartTask
	daemonTriggerTask      = daemon.TriggerTask
)

// warnCommittedTaskMutation keeps a post-commit schedule failure visible while
// the command returns success for the durable task change. In particular, the
// warning says not to retry: AddTask generates a fresh ID on every invocation,
// so treating this definite outcome as an ordinary failure can create a
// duplicate scheduled task.
func warnCommittedTaskMutation(err error) {
	fmt.Fprintf(os.Stderr, "warning: %v; the task change is saved and must not be retried\n", err)
}

// warnNoOccurrence prints one advisory line on stderr when a --cron expression
// the user just saved parses but matches no date (#8874): "0 0 30 2 *" is
// February 30th. The task is still saved and stdout still carries the same JSON
// — rejecting it would break scripts that work today, and a leap-day expression
// can legally fall outside the horizon. The verdict comes from the shared
// classifier, judged as if enabled: the user has just typed a date that does not
// exist, and that is worth saying even when the task is saved disabled.
func warnNoOccurrence(id, expr string) {
	probe := task.Task{Enabled: true, CronExpr: strings.TrimSpace(expr)}
	if task.UnschedulableReason(probe, time.Now()) != task.ReasonNoOccurrence {
		return
	}
	fmt.Fprintf(os.Stderr, "warning: %s; check its day and month, and change it with `af tasks update %s --cron`\n",
		noOccurrenceVerdict, id)
}

// strPtr / boolPtr build the pointer fields of a task.TaskUpdate patch. The CLI
// sends a field-level patch (#1700): only the flags the user actually passed
// become non-nil fields, so `af tasks update --enabled false` ships just Enabled
// and can never clobber a concurrent edit to the prompt/trigger/target.
func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func intPtr(i int) *int       { return &i }

// listTasks returns the full task list, preferring the daemon's authoritative
// snapshot and falling back to a disk read when no daemon is reachable (#1029
// PR 3). It never spawns a daemon, so `af tasks list` keeps working with none
// running. Both paths return the same shape (a JSON array of task.Task) so the
// output is byte-identical regardless of source.
//
// Against a REMOTE target it reads that daemon's tasks and does NOT fall back to
// this machine's store — see api/tasksremote.go. verb names the command for the
// refusal a daemon too old to serve the route earns.
func listTasks(verb string) ([]task.Task, error) {
	if apiclient.IsRemoteTarget() {
		return remoteListTasks(verb)
	}
	if tasks, err := daemonListTasksNoSpawn(); err == nil {
		return tasks, nil
	}
	return task.LoadTasks()
}

var tasksListAllFlag bool

var tasksListCmd = &cobra.Command{
	Use:   "list",
	Short: "List tasks in the current project",
	Long: "List tasks in the current project.\n\n" +
		"Scope follows the shared project-context contract: --repo names a project, " +
		"otherwise the current directory's project is used, and --all spans every " +
		"project. Run from outside a git repository with no --repo, there is no " +
		"project context and every project's tasks are listed.\n\n" +
		"This default changed in #1893: `af tasks list` inside a repository used to " +
		"list every project's tasks. Pass --all for the old behavior.\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the list comes from that daemon and " +
		"never from this machine's task store — a daemon that cannot be reached is " +
		"an error, not a fall back to local rows. There is no project context " +
		"against a remote daemon: your current directory names a repository here, " +
		"which says nothing about the daemon's projects, so every project's tasks " +
		"are listed and --repo is refused rather than silently matching nothing.",
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		scope, err := resolveProjectScope(tasksListAllFlag)
		if err != nil {
			return jsonError(err)
		}

		tasks, err := listTasks("af tasks list")
		if err != nil {
			return jsonError(fmt.Errorf("failed to load tasks: %w", err))
		}

		ids := newProjectIDCache()
		filtered := []task.Task{}
		for _, s := range tasks {
			if scope.matchesTask(&s, ids) {
				filtered = append(filtered, s)
			}
		}

		return jsonOut(filtered)
	},
}

var (
	taskAddNameFlag              string
	taskAddPromptFlag            string
	taskAddCronFlag              string
	taskAddWatchCmdFlag          string
	taskAddTargetSessionFlag     string
	taskAddMaxConcurrentRunsFlag int
	taskAddOnCompleteFlag        string
	taskAddHostFlag              string
	taskAddDeliverFlag           string
	taskAddProgramFlag           string
)

var tasksAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a new task bound to the current project",
	Long: "Add a new task bound to the current project.\n\n" +
		"A task is bound to exactly one project, and every run's worktree is created " +
		"inside it. The binding comes from --repo when given, otherwise from the " +
		"current directory's git repository (a linked worktree resolves to its main " +
		"repository). The resolved project is echoed back as `project_path` so the " +
		"binding is visible at creation rather than inferred later.\n\n" +
		"With --target-session and no --deliver, each run is " + task.DeliverDefaultSummary + ". " +
		"Mail stores the prompt from task:<id>, and the session is told to run af mail " +
		"check once it is idle. --deliver mail fixes mail; --deliver prompt fixes typing " +
		"and is the way back to it. Tasks added before this default follow it too unless " +
		"they chose a mode.\n\n" +
		"Outside a git repository, --repo is required — the binding is never guessed. " +
		"A current directory that resolves to a clone inside af's own home is refused " +
		"as a stray checkout (#1891); pass --repo to name the intended project.\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the task is added to that daemon and " +
		"--repo is required, naming a path on the DAEMON's host: it is sent as typed " +
		"and resolved there, since a path on this machine says nothing about the " +
		"daemon's filesystem. The success line names the daemon URL beside the path. " +
		"An omitted --program is left to the daemon's own default_program rather " +
		"than resolved from this machine's config.\n\n" +
		"A --watch-cmd command is started again on every daemon start, including " +
		"af upgrade and crash recovery, and af does not drop lines it has seen before. " +
		"Print only new events, and keep a cursor in a file so a restart resumes " +
		"where the last run stopped. The command does not run while the daemon is down. See " +
		"docs/tasks.md, \"Restarts run the command again\", for an example.",
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		// The project binding. Locally: resolveRepo, which already differentiates
		// "--repo is required" (absent) from a provided-but-invalid path and names
		// the offending path (#892), so surface its error verbatim instead of
		// relabeling every failure as "required". Against a remote daemon: the
		// operator-typed --repo, sent as typed for the daemon to resolve on its own
		// filesystem (#3730) — see addProjectBinding.
		repo, projectPath, err := addProjectBinding()
		if err != nil {
			return jsonError(err)
		}

		hasCron := strings.TrimSpace(taskAddCronFlag) != ""
		hasWatch := strings.TrimSpace(taskAddWatchCmdFlag) != ""
		if hasCron == hasWatch {
			return jsonError(errors.New("exactly one of --cron or --watch-cmd is required"))
		}

		if hasCron {
			// Cron tasks need a prompt — there is no event line to fall back
			// to. Trim-validate because MarkFlagRequired-style presence checks
			// let whitespace-only values create no-op tasks (#517). Watch
			// tasks may omit the prompt: each delivery defaults to the raw
			// emitted line (#782).
			if strings.TrimSpace(taskAddPromptFlag) == "" {
				return jsonError(errors.New("prompt must be non-empty"))
			}
			if err := task.ValidateCronExpr(taskAddCronFlag); err != nil {
				return jsonError(fmt.Errorf("invalid cron expression: %w", err))
			}
		}

		program := taskAddProgramFlag
		if program != "" {
			if err := config.ValidateProgramEnum("--program flag", "--program flag", program, ""); err != nil {
				return jsonError(err)
			}
		} else if repo != nil {
			// Local only — repo is nil against a remote daemon (addProjectBinding),
			// and an absent --program then leaves Program EMPTY on purpose, which
			// task.AddTaskChecked reads as "fall back to the configured
			// default_program at run time". Resolving it here would resolve THIS
			// machine's config — the repo-level .af/config.toml of a repository the
			// daemon does not have, layered over the caller's own global default —
			// and bake that answer into a record the daemon runs. The daemon's own
			// default is the right one, and deferring is how it gets used.
			cfg, err := config.ResolveConfigForRepo(repo)
			if err != nil {
				return jsonError(err)
			}
			program = cfg.DefaultProgram
		}

		id, err := task.GenerateID()
		if err != nil {
			return jsonError(fmt.Errorf("failed to generate task id: %w", err))
		}
		s := task.Task{
			ID:                id,
			Name:              taskAddNameFlag,
			Prompt:            taskAddPromptFlag,
			CronExpr:          strings.TrimSpace(taskAddCronFlag),
			WatchCmd:          strings.TrimSpace(taskAddWatchCmdFlag),
			TargetSession:     taskAddTargetSessionFlag,
			MaxConcurrentRuns: taskAddMaxConcurrentRunsFlag,
			OnComplete:        taskAddOnCompleteFlag,
			Deliver:           taskAddDeliverFlag,
			Host:              strings.TrimSpace(taskAddHostFlag),
			ProjectPath:       projectPath,
			Program:           program,
			Enabled:           true,
			CreatedAt:         time.Now(),
		}
		// Reject an unenforceable cap here rather than letting the daemon store it:
		// ValidateTrigger owns the rule (a cap needs a watch trigger and no target
		// session), so the CLI surfaces the same wording the API does.
		if err := s.ValidateTrigger(); err != nil {
			return jsonError(err)
		}

		// A host pick must reach a daemon that stores it: one that predates the
		// field would drop it and every run would silently use the repo's default
		// backend. The daemon's store refuses a name outside the global host list.
		if s.Host != "" {
			if err := requireHostPickOn(hostPickOnTask, s.Host); err != nil {
				return jsonError(err)
			}
		}
		// Same rule for an explicit delivery mode: an older daemon would drop
		// mail, or store prompt as no choice (daemon.RequireTaskDeliver).
		if err := requireTaskDeliver(s.Deliver); err != nil {
			return jsonError(err)
		}

		// Route the write through the daemon: it owns scheduling and reloads its
		// own scheduler/watchers in-process, so no separate reload poke is needed
		// (#1029 PR 3). The on-disk tasks.json format is unchanged. The claim is
		// what makes a session-added task record its adder — the id a
		// task-spawned session's parent hangs from (#8235 PR 3).
		sessionID, err := taskSessionClaim()
		if err != nil {
			return jsonError(err)
		}
		storedID, err := routedAddTask(s, task.ActorCLI, sessionID)
		if err != nil {
			if !apiclient.IsMutationCommitted(err) {
				return jsonError(fmt.Errorf("failed to add task: %w", err))
			}
			warnCommittedTaskMutation(err)
		}
		// The id the daemon STORED, not the one this command generated: a daemon
		// that mints the id (a sandbox credential's add) discards the request's,
		// and printing the unstored one leaves the caller unable to get or remove
		// the task (#5890). A committed add whose reload failed names the stored
		// id on the error itself; only a failure that stored nothing leaves the
		// generated one, and then there is no task to address.
		if storedID != "" {
			id = storedID
		}
		warnNoOccurrence(id, taskAddCronFlag)

		// Echo the resolved binding, not just the id (#1891). The id alone left
		// the caller no way to tell which project the task attached to, so a
		// wrong binding stayed invisible until its worktrees showed up in the
		// wrong place. Locally project_path is the canonical main-worktree root —
		// the same value --repo would take; against a remote daemon it is the path
		// as typed, which is what that daemon stored (task.AddTaskChecked keeps
		// ProjectPath verbatim and derives RepoID from it on its own host).
		out := map[string]any{"id": id, "project_path": projectPath}
		if url := apiclient.RemoteTargetURL(); url != "" {
			// Name the machine the schedule now lives on, beside the path. A path
			// alone is exactly what made #3730 invisible: `/home/me/proj` reads as
			// this laptop's project whichever host it is a path ON, and the two
			// hosts sharing a home layout is the common case for one operator's own
			// boxes. The field is added ONLY for a remote target, so the local
			// output shape is byte-identical to what scripts already parse.
			out["daemon_url"] = url
		}
		return jsonOut(out)
	},
}

var tasksRemoveCmd = &cobra.Command{
	Use:   "remove <id-or-name>",
	Short: "Remove a task in the current project",
	Long: "Remove a task in the current project.\n\n" +
		"The task must belong to the resolved project: --repo when given, otherwise " +
		"the current directory's project. Removing another project's task requires " +
		"naming it with --repo. Outside a git repository there is no project context " +
		"and the id or name resolves globally.\n\n" +
		taskIDOrNameDoc + "\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the task is looked up on that daemon " +
		"and never in this machine's store. There is no project context against a " +
		"remote daemon, so the id or name resolves across its projects and --repo is refused.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		// Resolve BEFORE the destructive call: --repo used to be accepted and
		// dropped here, so `af tasks remove --repo /a <b-id>` deleted b's task
		// and reported {"ok":true} (#1893). The argument may be the task's id
		// or its exact name (#4676); either way the resolution is refused
		// rather than guess when it is not unambiguous.
		resolved, expect, err := resolveTaskArg("af tasks remove", args[0])
		if err != nil {
			return jsonError(err)
		}

		// Pass the expectation through: the check above authorized the record as
		// it was a moment ago, and only the daemon can re-verify it atomically
		// with the delete.
		if err := routedRemoveTask(resolved.ID, expect); err != nil {
			if !apiclient.IsMutationCommitted(err) {
				return jsonError(fmt.Errorf("failed to remove task: %w", err))
			}
			warnCommittedTaskMutation(err)
		}

		return jsonOut(map[string]bool{"ok": true})
	},
}

var tasksGetCmd = &cobra.Command{
	Use:   "get <id-or-name>",
	Short: "Get a task in the current project by ID or name",
	Long: "Get a task in the current project by ID or name.\n\n" +
		"The task must belong to the resolved project: --repo when given, otherwise " +
		"the current directory's project. Inspecting another project's task requires " +
		"naming it with --repo. Outside a git repository there is no project context " +
		"and the id or name resolves globally.\n\n" +
		taskIDOrNameDoc + "\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the task is looked up on that daemon " +
		"and never in this machine's store. There is no project context against a " +
		"remote daemon, so the id or name resolves across its projects and --repo is refused.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		s, _, err := resolveTaskArg("af tasks get", args[0])
		if err != nil {
			return jsonError(err)
		}

		return jsonOut(s)
	},
}

var tasksRunCmd = &cobra.Command{
	Use:   "trigger <id-or-name>",
	Short: "Trigger a task in the current project to run immediately",
	Long: "Trigger a task in the current project to run immediately.\n\n" +
		"The task must belong to the resolved project: --repo when given, otherwise " +
		"the current directory's project. Triggering another project's task requires " +
		"naming it with --repo. Outside a git repository there is no project context " +
		"and the id or name resolves globally.\n\n" +
		taskIDOrNameDoc + "\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the task is looked up on that daemon " +
		"and never in this machine's store. There is no project context against a " +
		"remote daemon, so the id or name resolves across its projects and --repo is refused.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		resolved, expect, err := resolveTaskArg("af tasks trigger", args[0])
		if err != nil {
			return jsonError(err)
		}

		// Fire through the daemon's shared RunTask firing path — the same
		// entrypoint the cron scheduler uses — instead of the old in-process
		// daemon.RunTask CLI call (#1029 PR 3 / #1169-class fix). The
		// expectation is re-verified against the same load that produces the
		// fired record.
		if err := routedTriggerTask(resolved.ID, expect, task.ActorCLI); err != nil {
			return jsonError(fmt.Errorf("failed to trigger task: %w", err))
		}

		return jsonOut(map[string]bool{"ok": true})
	},
}

var tasksRestartCmd = &cobra.Command{
	Use:   "restart <id-or-name>",
	Short: "Restart an enabled watch task without process overlap",
	Long: "Restart an enabled watch task in the current project. The command waits " +
		"for the old process tree to exit before starting one replacement, so an " +
		"edited script is re-read without double-emitting events.\n\n" +
		"The task must belong to the resolved project: --repo when given, otherwise " +
		"the current directory's project. Outside a git repository there is no " +
		"project context and the id or name resolves globally.\n\n" +
		taskIDOrNameDoc + "\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the task is looked up on that daemon " +
		"and never in this machine's store. There is no project context against a " +
		"remote daemon, so the id or name resolves across its projects and --repo is refused.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		resolved, expect, err := resolveTaskArg("af tasks restart", args[0])
		if err != nil {
			return jsonError(err)
		}
		if err := routedRestartTask(resolved.ID, expect); err != nil {
			return jsonError(fmt.Errorf("failed to restart task: %w", err))
		}
		return jsonOut(map[string]bool{"ok": true})
	},
}

var (
	taskUpdateNameFlag              string
	taskUpdatePromptFlag            string
	taskUpdatePromptFileFlag        string
	taskUpdateCronFlag              string
	taskUpdateWatchCmdFlag          string
	taskUpdateTargetSessionFlag     string
	taskUpdateMaxConcurrentRunsFlag int
	taskUpdateOnCompleteFlag        string
	taskUpdateHostFlag              string
	taskUpdateDeliverFlag           string
	taskUpdateProjectPathFlag       string
	taskUpdateEnabledFlag           string
	taskUpdateProgramFlag           string
)

var tasksUpdateCmd = &cobra.Command{
	Use:   "update <id-or-name>",
	Short: "Update a task in the current project",
	Long: "Update a task in the current project.\n\n" +
		"The task must belong to the resolved project: --repo when given, otherwise " +
		"the current directory's project. Updating another project's task requires " +
		"naming it with --repo. Outside a git repository there is no project context " +
		"and the id or name resolves globally.\n\n" +
		taskIDOrNameDoc + "\n\n" +
		"--repo scopes which task may be updated; it never re-binds one. Pass " +
		"--project-path to move that task to another existing git repository. The " +
		"new path becomes the task's working directory and project binding.\n\n" +
		"With --daemon-url/AF_DAEMON_URL set, the patch is applied on that daemon " +
		"and never to this machine's store. There is no project context against a " +
		"remote daemon, so the id or name resolves across its projects and --repo is " +
		"refused; --project-path names a path on the DAEMON's host and is sent as " +
		"typed for it to resolve.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		prompt := taskUpdatePromptFlag
		fromFile := cmd.Flags().Changed("prompt-file")
		if fromFile {
			if cmd.Flags().Changed("prompt") || taskUpdatePromptFlag != "" {
				return jsonError(errors.New("--prompt and --prompt-file are mutually exclusive"))
			}
			contents, err := os.ReadFile(taskUpdatePromptFileFlag)
			if err != nil {
				return jsonError(fmt.Errorf("read --prompt-file: %w", err))
			}
			prompt = string(contents)
			if strings.TrimSpace(prompt) == "" {
				return jsonError(errors.New("prompt must be non-empty"))
			}
		}

		resolved, expect, err := resolveTaskArg("af tasks update", args[0])
		if err != nil {
			return jsonError(err)
		}

		// The record resolution just loaded serves the cross-field pre-checks
		// below (the switch-to-cron-needs-a-prompt rule reads the stored
		// prompt/trigger). This is a client-side nicety only — the WRITE ships
		// a field-level patch, never this whole struct, so an out-of-band edit
		// to a field the user is not changing survives (#1700). The daemon
		// re-validates the merged result authoritatively.
		s := resolved

		// Accumulate only the fields the user actually passed. Each flag that is
		// set becomes one non-nil patch field; everything else stays nil and is
		// left as-stored by the daemon.
		var patch task.TaskUpdate

		if taskUpdateNameFlag != "" {
			patch.Name = strPtr(taskUpdateNameFlag)
		}
		if prompt != "" {
			// Partial-update semantics keep `--prompt ""` as "leave
			// unchanged", but whitespace-only values used to slip past
			// the != "" check and be sent literally to tmux via
			// send-keys (#568). Mirrors the trim-validation tasksAddCmd
			// applies for #517.
			if strings.TrimSpace(prompt) == "" {
				return jsonError(errors.New("prompt must be non-empty"))
			}
			s.Prompt = prompt
			patch.Prompt = strPtr(prompt)
		}

		if taskUpdateCronFlag != "" && taskUpdateWatchCmdFlag != "" {
			return jsonError(errors.New("--cron and --watch-cmd are mutually exclusive; a task has exactly one trigger"))
		}
		// Under partial-update semantics "" means "leave unchanged", so a
		// blank value is never a request to clear a trigger — the supported
		// way to clear one is to set the other, which clears its counterpart
		// below. Whitespace-only values used to pass the != "" presence
		// checks, trim to "", and silently wipe both triggers on disabled
		// tasks, where ValidateTrigger tolerates the draft state (#814).
		if taskUpdateCronFlag != "" && strings.TrimSpace(taskUpdateCronFlag) == "" {
			return jsonError(errors.New("cron expression must be non-empty"))
		}
		if taskUpdateWatchCmdFlag != "" && strings.TrimSpace(taskUpdateWatchCmdFlag) == "" {
			return jsonError(errors.New("watch-cmd must be non-empty"))
		}

		updatedEnabled := s.Enabled
		switch taskUpdateEnabledFlag {
		case "true":
			updatedEnabled = true
		case "false":
			updatedEnabled = false
		case "":
			// not changed
		default:
			return jsonError(fmt.Errorf("--enabled must be 'true' or 'false'"))
		}

		if taskUpdateCronFlag != "" {
			if err := task.ValidateCronExpr(taskUpdateCronFlag); err != nil {
				return jsonError(fmt.Errorf("invalid cron expression: %w", err))
			}
			// Watch tasks may have an empty prompt (events default to the raw
			// line), but a cron fire has no line to fall back to — switching
			// triggers must supply one when the resulting cron task is enabled.
			if updatedEnabled && s.WatchCmd != "" && strings.TrimSpace(s.Prompt) == "" {
				return jsonError(errors.New("switching to a cron trigger needs a prompt; set one with --prompt"))
			}
			// Setting one trigger clears the other so the exactly-one rule
			// holds when switching a watch task back to a schedule.
			patch.CronExpr = strPtr(strings.TrimSpace(taskUpdateCronFlag))
			patch.WatchCmd = strPtr("")
			// A stale concurrency cap on the resulting cron task is dropped by the
			// shared merge (TaskUpdate.apply), not here — every client makes this
			// edit, so the rule belongs where they all pass through. An explicit
			// --max-concurrent-runs below is left alone and fails validation, which
			// is the right answer for a contradictory request.
		}
		if taskUpdateWatchCmdFlag != "" {
			patch.WatchCmd = strPtr(strings.TrimSpace(taskUpdateWatchCmdFlag))
			patch.CronExpr = strPtr("")
		}
		// --target-session "" is a meaningful value (revert to
		// create-a-session-per-run), so distinguish "flag not given" from
		// "given as empty" instead of treating "" as unchanged.
		if cmd.Flags().Changed("target-session") {
			patch.TargetSession = strPtr(taskUpdateTargetSessionFlag)
			// As with the cron switch above, a cap the new delivery mode cannot
			// carry is dropped by the shared merge rather than patched away here.
		}
		// --max-concurrent-runs 0 is a meaningful value (revert to unlimited), not
		// "unchanged", so gate on the flag being passed rather than on its value —
		// same reasoning as --target-session above. The *int survives the gob
		// control socket because TaskUpdate round-trips through JSON (#1700).
		if cmd.Flags().Changed("max-concurrent-runs") {
			patch.MaxConcurrentRuns = intPtr(taskUpdateMaxConcurrentRunsFlag)
		}
		// --on-complete keep is a meaningful value (revert to the default), not
		// "unchanged", so this gates on the flag being passed for the same reason
		// the two above do (#2595).
		if cmd.Flags().Changed("on-complete") {
			patch.OnComplete = strPtr(taskUpdateOnCompleteFlag)
		}
		// --deliver "" is a meaningful value (back to the default), so this
		// gates on the flag being passed, like --on-complete.
		if cmd.Flags().Changed("deliver") {
			patch.Deliver = strPtr(taskUpdateDeliverFlag)
			if err := requireTaskDeliver(taskUpdateDeliverFlag); err != nil {
				return jsonError(err)
			}
		}
		// --host "" clears the pick, so this gates on the flag being passed too.
		if cmd.Flags().Changed("host") {
			patch.Host = strPtr(strings.TrimSpace(taskUpdateHostFlag))
			if *patch.Host != "" {
				if err := requireHostPickOn(hostPickOnTask, *patch.Host); err != nil {
					return jsonError(err)
				}
			}
		}
		// --repo authorizes the task against its CURRENT project. Keep the new
		// binding separate so a caller can say `--repo old --project-path new`
		// without either path changing meaning. Resolve user shorthand at the CLI
		// boundary, require the same real-git-repo invariant as the TUI editor,
		// then send the existing ProjectPath patch through daemonUpdateTask — the
		// same task.UpdateTask path every other surface already uses.
		if cmd.Flags().Changed("project-path") {
			// Trim only to reject an all-whitespace value; resolve the flag as
			// typed. A directory name may legitimately begin or end with a
			// space, and the shell already makes the user quote one to get it
			// here, so the whitespace is intent rather than a slip. Resolving a
			// trimmed spelling would make such a repository unreachable — or
			// worse, silently rebind the task to a different repository that
			// happens to answer to the trimmed name. `af projects add`
			// passes its path argument through untrimmed for the same reason;
			// the TUI editor trims because a text field offers no quoting with
			// which to express the intent.
			if strings.TrimSpace(taskUpdateProjectPathFlag) == "" {
				return jsonError(errors.New("project path must be non-empty"))
			}
			// Against a remote daemon the new binding is a path on ITS filesystem,
			// so it ships as typed and the daemon resolves it (#3730). Expanding ~
			// here would expand the caller's home, and the git probe below would
			// reject a repository that exists perfectly well on the daemon's host.
			if apiclient.IsRemoteTarget() {
				patch.ProjectPath = strPtr(taskUpdateProjectPathFlag)
			} else {
				absPath, err := config.ResolveUserPath(taskUpdateProjectPathFlag)
				if err != nil {
					return jsonError(fmt.Errorf("failed to resolve --project-path %q: %w", taskUpdateProjectPathFlag, err))
				}
				if _, err := config.RepoFromPath(absPath); err != nil {
					if config.RepoProbeUnanswered(err) {
						return jsonError(fmt.Errorf("%s — retry, or pass a different --project-path: %w", config.RepoProbeUnansweredClaim("--project-path", absPath), err))
					}
					return jsonError(fmt.Errorf("--project-path %q is not a valid git repository: %w", absPath, err))
				}
				patch.ProjectPath = strPtr(absPath)
			}
		}

		// Only patch Enabled when --enabled was passed: an absent flag must
		// leave the stored value untouched, not re-assert the copy this client
		// read.
		if taskUpdateEnabledFlag != "" {
			patch.Enabled = boolPtr(updatedEnabled)
		}

		// Partial-update semantics: "" means "leave unchanged" (mirroring
		// --name and the add path's taskAddProgramFlag != "" guard). There is
		// no "clear program" state — a task always runs *some* program — so an
		// empty value is never a request to wipe it. Any non-empty value is
		// validated against the same enum tasks add uses, keeping CLI/TUI
		// parity (#866).
		if taskUpdateProgramFlag != "" {
			if err := config.ValidateProgramEnum("--program flag", "--program flag", taskUpdateProgramFlag, ""); err != nil {
				return jsonError(err)
			}
			patch.Program = strPtr(taskUpdateProgramFlag)
		}

		updated, err := routedUpdateTask(resolved.ID, patch, expect, task.ActorCLI)
		if err != nil && !apiclient.IsMutationCommitted(err) {
			return jsonError(fmt.Errorf("failed to update task: %w", err))
		}
		// Only when this command sets --cron: an unrelated edit of a task that is
		// already dead is not the moment to repeat the verdict `af tasks show` gives.
		if taskUpdateCronFlag != "" {
			warnNoOccurrence(resolved.ID, taskUpdateCronFlag)
		}
		if err != nil {
			warnCommittedTaskMutation(err)
			// net/rpc discards the response body whenever the server returns an
			// error, even for this definite committed outcome. Read the durable
			// record back so the update command preserves its normal output — from
			// the host the write landed on, which for a remote target is the daemon,
			// not this machine's store.
			stored, readErr := updateTaskRecord(resolved.ID)
			if readErr != nil {
				// The mutation outcome is known even though the task's current value
				// is not: another client may have removed it after this commit, or the
				// disk read may have failed transiently. Preserve a successful exit so
				// callers do not retry an update that definitely committed, and make
				// the missing readback explicit instead of inventing a task snapshot.
				fmt.Fprintf(os.Stderr,
					"warning: task update committed, but its durable value could not be read back: %v; the final task value is unknown\n",
					readErr)
				return jsonOut(map[string]any{
					"id":                 resolved.ID,
					"mutation_committed": true,
					"value_read_back":    false,
				})
			}
			updated = *stored
		}

		return jsonOut(updated)
	},
}
