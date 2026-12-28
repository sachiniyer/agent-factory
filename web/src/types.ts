// The wire DTOs the sidebar reads (#1592 Phase 5 PR3). These are a hand-mirror of
// the Go source of truth — NOT a fork of it: SessionData mirrors the subset of
// session.InstanceData (session/storage.go) the rail renders, and the Liveness /
// InFlightOp enums mirror session/liveness.go. Per design §3.2 the client reuses
// the daemon's projection shapes verbatim; it must not invent its own status
// logic. (FLAG §7.1: hand-mirror vs codegen — hand-mirror in v1, revisit if it
// drifts.)
//
// Liveness and InFlightOp are Go `int` types with no custom MarshalJSON, so they
// travel as bare integers on the wire; these const objects pin the exact numeric
// values from session/liveness.go's iota blocks. Adding a value there is a
// deliberate, breaking change here too — the same "the switch is TOTAL" discipline
// the TUI renderer keeps (ui/tree/render.go:274).

/** session.Liveness (session/liveness.go): the daemon-owned health axis. */
export const Liveness = {
  Unset: 0,
  Running: 1,
  Ready: 2,
  Lost: 3,
  Dead: 4,
  Archived: 5,
  LimitReached: 6,
} as const;

/** session.TabKind (session/tab.go): the kind of process a tab hosts. The agent
 *  tab is always index 0 and is unclosable; shell/process tabs are user-created. */
export const TabKind = {
  Agent: 0,
  Shell: 1,
  Process: 2,
  /** A URL/iframe tab (no PTY): rendered as an iframe, not an xterm. A loopback
   *  target is reverse-proxied by the daemon (/v1/webtab/...); an external URL is
   *  iframed directly. Mirrors session.TabKindWeb (session/tab.go). */
  Web: 3,
  /** A VS Code editor tab (no PTY, and no URL either): a daemon-managed
   *  per-session code-server rooted at the session's worktree, reachable only
   *  through the daemon proxy (/v1/webtab/...). Mirrors session.TabKindVSCode
   *  (session/tab.go) — the kind travels as a bare int, so this MUST stay in
   *  lockstep with the Go enum. */
  VSCode: 4,
  /** A proposal Docs tab (no PTY, no URL): the proposal named by `proposal`.
   *  Mirrors session.TabKindDocs (session/tab.go). */
  Docs: 5,
} as const;

/** session.InFlightOp (session/liveness.go): the transient client-op axis. */
export const InFlightOp = {
  None: 0,
  Creating: 1,
  Killing: 2,
  Archiving: 3,
  Restoring: 4,
  Replacing: 5,
  Respawning: 6,
} as const;

/** session.LifecycleAction: the daemon-owned archive/restore verb for a row.
 *  Absence means the row must expose neither reversible lifecycle control. Kill
 *  addressability is projected independently because startup-unknown rows may be
 *  torn down but must not reuse their unconfirmed runtime binding. */
export type LifecycleAction = "archive" | "restore";

/** session.IdleReason: mechanically established only; no pane-text inference. */
export type IdleReason =
  | "usage-limit"
  | "process-exited"
  | "restore-gave-up"
  | "restore-waiting-on-environment"
  | "recreate-pending"
  | "prompt-not-delivered"
  | "delivery-unconfirmed"
  | "no-pane-change-since-delivery"
  | "settled-after-pane-change";

/** A verified model transition observed after af handled an agent safety dialog. */
export interface AgentModelChange {
  before: string;
  after: string;
}

/** Durable terminal result of the daemon's automatic Lost-session restore loop.
 * `kind` discriminates WHY the row is fenced: absent is the restore loop's own
 * give-up; "archive-did-not-finish" is a requested archive that refused or
 * rolled back (#7754, #7755); "account-swap-did-not-finish" is a committed
 * account swap retired after its replacement kept dying (#8498).
 * Any value still means the row is fenced — an older daemon writes neither kind
 * nor this field and an older client treats the row the same way. */
export interface LostRestoreFailure {
  attempts: number;
  error: string;
  kind?: string;
}

/** Durable non-terminal state while the restore loop waits on the environment
 * — the last failure was a resource limit external to the session (#5295). */
export interface LostRestoreWait {
  attempts: number;
  error: string;
}

export type PromptDeliveryStatus = "delivered" | "not-delivered" | "sent-unverified" | "could-not-confirm";

/** Mirrors session.KillPendingData. A `state` this client does not know reads as a
 *  plain retry. */
export interface KillPendingData {
  /** RFC3339; absent when the kill predates the field. */
  since?: string;
  state?: "recorded" | "retrying" | "failing" | "stopped" | (string & {});
  /** Consecutive failed teardown attempts. */
  failures?: number;
  last_cause?: string;
  /** What the operator can do, set only when af would accept the command in it. */
  remedy?: string;
}

/** Live remote-probe outage projection (#5571 W1.3): `since` (RFC3339) anchors
 *  the first unanswered probe of the episode, `error` is the last transport
 *  failure — already collapsed, bounded, and token-redacted by the daemon. */
export interface UnreachableData {
  since?: string;
  error?: string;
}

/** Durable idle-pause marker (#5571 W11): the hook-provisioned sandbox was
 *  deliberately suspended at `since`, `reason` the one-line cause. Unlike
 *  `unreachable` it is persisted — only the marker separates a suspended host
 *  from a dead one across a daemon restart. */
export interface PausedData {
  since?: string;
  reason?: string;
}

/** An off-box session's post_worktree_commands still running in its sandbox
 *  (#5571 W2.6): since when, and the running entry's last output lines. */
export interface SetupRunningData {
  since?: string;
  output?: string[];
}

/** Durable identity transaction retained until its replacement mission settles. */
export interface AccountSwapData {
  manual?: boolean;
  replacement_panes_started?: boolean;
  mission_delivery_status?: PromptDeliveryStatus;
}

/** session.Status (session/instance.go) — the legacy single-axis int, read ONLY
 *  as a defensive fallback when a projection somehow omits `liveness` (never
 *  expected from the daemon's live Snapshot, which always emits it). */
export const Status = {
  Running: 0,
  Ready: 1,
  Loading: 2,
  Deleting: 3,
  Dead: 4,
  Lost: 5,
  Archived: 6,
} as const;

/**
 * The subset of session.InstanceData (session/storage.go) the sidebar renders.
 * Field names and JSON tags match the Go struct exactly so this decodes the
 * daemon projection as-is. Optional fields carry Go's `omitempty`/`omitzero`
 * semantics: `liveness`/`in_flight_op` are dropped when zero, `limit_reset_at`
 * only present for a LimitReached row with a known reset time (omitzero on a
 * time.Time, mirroring the TabExitData.at precedent).
 */
export interface Attention {
  reason?: string;
  set_at: string;
}

/** An open `af ask` question this session put to the human (#8448). CLIENT-DERIVED,
 *  never on the wire: the web reads the open questions (ListQuestions) and marks
 *  each asking session with its newest one (questions.ts markOpenQuestions), so the
 *  "needs you" surfaces treat it like the agent's own attention request. */
export interface OpenQuestionMark {
  id: string;
  /** The question's header chip, else its first line. */
  summary: string;
  created_at: string;
}

/** Where a session runs (#5571 W6.4); additive, derived by the daemon per snapshot. */
export interface Placement {
  kind: "local" | "remote";
  host?: string;
  backend?: string;
  /** Workspace directory: the worktree locally, the host directory for ssh/sandbox. */
  location?: string;
}

export interface SessionData {
  id?: string;
  /** Absent on a daemon that predates W6.4; surfaces then show nothing extra. */
  placement?: Placement;
  title: string;
  branch: string;
  path?: string;
  /** The stable id of the nearest ancestor that is not archived, empty or absent
   *  at the top layer (#8899). The daemon computes it on read; the rail nests by it. */
  shown_under?: string;
  /** RFC3339 creation time; the rail orders rows by it for a stable list. */
  created_at?: string;
  /** Legacy single-axis status int (fallback source only; see Status). */
  status?: number;
  /** Daemon-owned health axis; absent (→ Unset) only on pre-#1195 records. */
  liveness?: number;
  /** Transient client-op axis; absent (→ None) in the steady state. */
  in_flight_op?: number;
  /** Daemon-owned lifecycle capability. The web consumes this decision instead
   *  of re-deriving TUI policy from liveness/in-flight fields. */
  lifecycle_action?: LifecycleAction;
  /** Daemon-owned explicit teardown capability. True means the row has a stable
   *  non-creating target; absence/false fails closed. */
  can_kill?: boolean;
  /** Daemon-owned agent-swap capability (#2013). True means this session can be
   *  handed off to a different agent in place — a local-worktree session in a
   *  runtime state that admits the swap. The web consumes this decision instead of
   *  re-deriving the TUI's handoff policy from backend/liveness fields; absence/false
   *  fails closed. */
  can_handoff?: boolean;
  /** Daemon-owned backend move this session admits now (#8656): "local" for a
   *  hook sandbox session that can move back. A local session's move to a hook
   *  sandbox comes from the backend catalog (BackendOption.move_target) when the
   *  handoff modal opens. Absent: no move offered. */
  move_to?: string;
  /** The agent enum this session is treated AS (session.CurrentAgentName): the
   *  handoff picker excludes it, matching the daemon's same-agent guard. Absent
   *  when unknowable. */
  current_agent?: string;
  /** The recorded program enum (session's Program): the handoff picker's
   *  opaque-command sameness check compares it against the requested enum —
   *  for an unprovable override the enum is the only evidence that the request
   *  would relaunch the same command (#4430 review round 6). */
  program?: string;
  /** The credential account this session's agent runs as (#3051), or absent for
   *  the ambient identity. It is a DIRECTORY NAME in the daemon host's account
   *  registry and never carries credential material.
   *
   *  The create path reads it back to check that the daemon applied the account
   *  that was picked (#3844): a daemon predating account support drops the field
   *  silently, and a UI reporting an identity the session does not have is the
   *  exact failure the feature exists to prevent. */
  account?: string;
  /** Live, projection-only model diagnostic; never restored from instances.json. */
  model_change?: AgentModelChange;
  /** Bounded warning for an archive whose complete retained report is storage-only.
   *  It remains on restored rows so an automatic Lost recovery cannot make the
   *  omitted files disappear from subsequent snapshots. */
  archive_warning?: string;
  /** Why this session has no af callback — the mint refusal recorded when its
   *  sandbox provisioned without one (#5571 W3.1). Surfaces render it under the
   *  "af callback unavailable:" prefix; absent means callback was delivered or
   *  the backend never injects one. */
  callback_unavailable?: string;
  /** The declared sandbox_agent_config files af could not place in this
   *  session's account scope, one "agent:file: <reason>" entry each (#6337).
   *  Surfaces render the joined entries under the "af agent config skipped:"
   *  prefix; absent means every declared file landed (or none applied). */
  agent_config_skipped?: string[];
  /** Why a session's non-blocking daemon-side setup did not fully run: a
   *  setup_commands hook failure (#6667), or post_worktree_commands that did
   *  not run because the project config could not be resolved (a read that
   *  timed out (#7079) or a config the repo answered as invalid (#7084)), or
   *  because the durable run list for the post-worktree hooks could not be
   *  persisted before starting. Carries the entry, its exit status or timeout,
   *  and the retained output log. Surfaces render it under the "af setup hook
   *  failed:" prefix; absent means the hook ran clean (or the session has
   *  none). */
  setup_hook_failed?: string;
  /** The daemon credential broker's verdict on the session's synced claude or
   *  codex account when it needs attention (#8340): "refresh failed: …",
   *  "login required: …" or "refresh unsupported: …". Re-derived by the daemon
   *  every minute; surfaces render it under the "af account " prefix. Absent
   *  while the account refreshes cleanly, or when the session is not an
   *  off-box scope of a claude or codex account. */
  account_refresh?: string;
  /** Daemon-derived explanation for a non-working row. Every value is established
   *  from lifecycle/delivery/churn facts; absence means af cannot say why. */
  idle_reason?: IdleReason;
  /** The agent's own request for the user (`af sessions attention`). */
  attention?: Attention;
  /** Client-derived, not projected by the daemon: the newest open question this
   *  session asked the human (see OpenQuestionMark). */
  open_question?: OpenQuestionMark;
  /** Present while a Lost row has exhausted automatic restore attempts. */
  lost_restore_failure?: LostRestoreFailure;
  /** Present while the restore loop defers a retry on the environment (#5295). */
  lost_restore_wait?: LostRestoreWait;
  /** Daemon-projected remote-probe outage (#5571 W1.3). An observation flag,
   *  not a liveness: it coexists with running/ready/lost and says af's view of
   *  this row cannot currently be re-confirmed. The daemon already bounds and
   *  token-redacts `error`; clients render it verbatim. */
  unreachable?: UnreachableData;
  /** Daemon-projected idle-pause marker (#5571 W11). A suspended remote-hook
   *  session: it answers nothing BY INTENT, never an outage. Static state —
   *  no liveness change; surfaces render it as a marker, not a status. */
  paused?: PausedData;
  /** Transition state only: an op is running resume_cmd for a paused session.
   *  Present while the wake is in flight; rides the snapshot, never persisted. */
  resuming?: boolean;
  /** Daemon-projected running setup of an off-box session (#5571 W2.6).
   *  Present while it runs; rides the snapshot, never persisted. */
  setup_running?: SetupRunningData;
  /** RFC3339 time of the most recent actual prompt send attempt. */
  last_prompt_attempt_at?: string;
  /** Closed delivery observation. Both unverified values are uncertainty, not failure. */
  last_prompt_delivery_status?: PromptDeliveryStatus;
  /** RFC3339 time when the daemon most recently observed pane bytes change. */
  last_pane_churn_at?: string;
  /** Usage-limit reset time (RFC3339), present only for a LimitReached row. */
  limit_reset_at?: string;
  /** Present while a committed identity change still owes its replacement mission. */
  pending_account_swap?: AccountSwapData;
  /** Agent-only takeover brief awaiting confirmed delivery. */
  pending_handoff_mission?: string;
  /** Mission-scoped delivery verdict for pending_handoff_mission. */
  pending_handoff_delivery_status?: PromptDeliveryStatus;
  /** The replacement runtime may exist, but its identity/liveness was not confirmed. */
  startup_state_unknown?: boolean;
  /** Durable kill intent; surviving rows must expose no runtime retry actions. */
  user_killed?: boolean;
  /** How that kill is going (#8381): present exactly while user_killed is set, and
   *  absent on a daemon from before the field. The daemon bounds and redacts the
   *  text; clients render it verbatim. */
  kill_pending?: KillPendingData;
  /** Backend discriminator; "remote" marks a remote-hook session (→ [remote]). */
  backend_type?: string;
  /** The daemon's OWN answer, per tab kind, to "may this session gain one of
   *  these" — session.Capabilities.RefuseTabKind projected onto the snapshot
   *  (#3060).
   *
   *  Read this instead of deriving anything from backend_type. The client used to
   *  compute the rule itself, which agreed with the daemon only by coincidence and
   *  would disagree the moment a refusal lifted; projecting it means the affordance
   *  and the call behind it cannot drift, and a kind that becomes available off-box
   *  needs no change here at all. Absent on a pre-#3060 daemon — see
   *  allowedTabKinds for how that degrades. */
  tab_kinds?: TabKindAllowance[];
  /** Capabilities.TabManagement projected: may this session's tab ROSTER be
   *  mutated (rename, reorder)? A different daemon rule from creating a kind or
   *  closing a tab, with a different answer — `tabMutationTarget` still gates on
   *  it — so reusing either of those verdicts here offers controls the daemon
   *  refuses (#3060). */
  tab_roster_mutable?: boolean;
  /** Worktree metadata; the rail reads `repo_path` (the session's repo root) to
   *  derive the new-session modal's project picker, exactly as the TUI does from
   *  InstanceData.Worktree.RepoPath (app/switch_project.go buildProjectListFrom). */
  worktree?: WorktreeData;
  /** The session's tabs (session/storage.go InstanceData.Tabs): index 0 is the
   *  agent tab, followed by up to 9 user-created shell/process tabs (#930). The
   *  web tab bar renders these and streams a selected tab via /stream?tab=<idx>.
   *  Absent (→ one implicit agent tab) only on pre-#930 records. */
  tabs?: TabData[];
}


/** The subset of session.TabData (session/storage.go) the web tab bar reads: the
 *  display name and the kind (index 0 / TabKind.Agent is the unclosable agent
 *  tab). Field names match the Go JSON tags so this decodes the projection as-is. */
export interface TabData {
  /** The tab's stable id (session/storage.go TabData.ID, #1738): minted at
   *  creation and never reused, so the web addresses a tab's stream (?tab_id=) and
   *  its DnD/pane binding by this id rather than the ordinal, which shifts on a
   *  reorder/close. Absent only for a legacy record written before #1738. */
  id?: string;
  name: string;
  kind: number;
  command?: string;
  tmux_name?: string;
  /** The iframe target of a web tab (TabKind.Web); absent for other kinds. A
   *  loopback URL is rendered through the same-origin daemon proxy, an external
   *  URL directly. Mirrors session.TabData.URL (session/storage.go). */
  url?: string;
  /** The proposal slug of a docs tab (TabKind.Docs); absent for other kinds.
   *  Mirrors session.TabData.Proposal (session/storage.go). */
  proposal?: string;
  /** How the tab's runtime ended (TabKind.Shell / TabKind.Process), when the
   *  daemon has proven it — a process tab's held-pane status, a shell tab's
   *  proven-gone tmux session, or af's own stop reason. Absent means the tab
   *  is live (or never provably ended), NOT that the field is unimplemented.
   *  Mirrors session.TabExitData; the tab strip reads only its presence
   *  (#7944). */
  exit?: TabExitData | null;
  /** Daemon proxy decision; absent only on older daemon records. */
  web_proxied?: boolean;
}

/** The subset of session.TabExitData (session/storage_tab_data.go) the web
 *  reads: presence alone marks a tab dead, so every field is optional. */
export interface TabExitData {
  status?: number;
  status_known?: boolean;
  at?: string;
  stopped_by?: string;
}

/** The subset of session.GitWorktreeData (session/storage.go) the web reads: the
 *  repo root the session belongs to, used to group/pick projects. */
/** One creatable tab kind and whether this session may gain one. */
export interface TabKindAllowance {
  /** The `--kind` spelling the CLI accepts: "shell", "process", "web", "vscode", "docs". */
  kind: string;
  allowed: boolean;
  /** The daemon's own refusal text, empty when allowed. Rendered verbatim: it
   *  names the requirement that is actually unmet, which a client cannot know. */
  reason?: string;
}

export interface WorktreeData {
  repo_path?: string;
  /** Daemon IsExternalWorktree: in-place/user-owned checkout, torn down rather than archived. */
  external_worktree?: boolean;
  /** Daemon branch ownership; absent legacy flags preserve the branch. */
  branch_created_by_us?: boolean;
}

/** The Snapshot RPC response (daemon/snapshot.go: SnapshotResponse). */
export interface SnapshotResponse {
	instances: SessionData[] | null;
	delivery_alarms?: unknown[];
	/** Unique identity of the daemon process that produced this Snapshot. */
	boot_id?: string;
	/** Daemon lifecycle-operation admission bound, projected from its live value. */
	operation_lock_timeout_ms?: number;
	/** Process-local monotonic reading used to measure that admission bound. */
	operation_clock_ms?: number;
	/** Repos the daemon dropped at startup (corrupt/unreadable/newer-schema/unloadable
	 *  instances.json), so this snapshot may be MISSING their sessions (#4742). The
	 *  daemon reports the set explicitly so a client can tell "repo has no sessions"
	 *  apart from "the daemon dropped this repo's sessions at startup" — the same
	 *  contract the CLI's list/get/whoami reads honor by refusing or caveating. The
	 *  web mirrors the field and surfaces it as a persistent incompleteness notice
	 *  rather than rendering the truncated `instances` as a complete list. Omitted
	 *  (omitempty on the Go side) when no repo was skipped, which is every healthy
	 *  startup, so the rail renders nothing extra in the steady state. */
	skipped_repos?: SkippedRepo[];
	/** Archived rows in the request's repo scope, present only when the request set
	 *  `lazy_archive` AND the daemon understands it (#6178). Its absence on such a
	 *  request means the daemon predates the shape and `instances` is the whole list.
	 *  The web relies on this additive fallback by sending X-AF-Client-Version
	 *  (web/src/api.ts af()), which routes the body through the daemon's tolerant
	 *  decoder; a header-less client would instead get a 400 `unknown field`. */
	archived_total?: number;
	/** Those archived rows per worktree repo path (the key projects are grouped by). */
	archived_by_project?: Record<string, number>;
	/** Resume position after a `limit`-bounded newest-first listing; absent on the last page. */
	next_before?: SnapshotCursor;
}

/** A position in a newest-first listing (daemon SnapshotCursor). */
export interface SnapshotCursor {
	created_at: string;
	id: string;
}

/** One repo the daemon could not load sessions for at startup
 *  (daemon/snapshot.go SkippedRepo), reported on SnapshotResponse.skipped_repos so
 *  the web can name the affected repo and reason instead of silently hiding its
 *  sessions. Field names and JSON tags match the Go struct exactly. */
export interface SkippedRepo {
	/** The repo's stable id (config.RepoIDFromRoot — a short hex hash, not a path).
	 *  The web maps it to a project root via registeredProjects when the repo is
	 *  registered, falling back to the bare id. */
	repo_id: string;
	/** Stable machine-readable reason code (daemon/snapshot.go): one of
	 *  "corrupted-instances-json", "unreadable-instances-json",
	 *  "newer-schema-instances-json", "rows-failed-to-load". An empty or unknown
	 *  value is treated as corrupted, which is all an older daemon ever sent. */
	reason?: string;
	/** Count of sessions that failed to load when reason is
	 *  "rows-failed-to-load" (their worktree or tmux is gone); zero for the
	 *  read/parse reasons, under which a row never reached the materializer. */
	failed_rows?: number;
}

/** One lifecycle choice served by the daemon, including its consequence. */
export interface OnCompleteOption {
  value: string;
  hint: string;
}

/**
 * The subset of task.Task (task/task.go) the tasks view reads and mutates (#1592
 * Phase 5 PR8). Field names and JSON tags match the Go struct EXACTLY so this
 * decodes the daemon's ListTasks projection as-is and round-trips through
 * AddTask/UpdateTask unchanged. `id` is globally unique — the stable key every
 * mutation (UpdateTask/TriggerTask/RemoveTask) resolves by, NEVER the name (which
 * is optional and non-unique). Optional fields carry Go's `omitempty` semantics:
 * exactly one of `cron_expr` / `watch_cmd` is set on an enabled task, and the
 * `last_run_*` fields are absent until the task first runs.
 */
export interface TaskData {
  on_complete?: string;
  /** How a run reaches target_session: "prompt" types the prompt into it;
   *  "mail" stores it as af mail from task:<id>; absent is the default
   *  (task.DeliverDefaultSummary in task/deliver.go). */
  deliver?: string;
  /** Listed host (global `hosts`) the sessions this task creates are placed on;
   *  absent means the repo's backend decides (#5571 W6.3). */
  host?: string;
  id: string;
  name?: string;
  prompt: string;
  /** Time trigger (cron schedule); exactly one of cron_expr / watch_cmd on an
   *  enabled task (task.ValidateTrigger). */
  cron_expr?: string;
  /** Event trigger: a long-lived watch command whose stdout lines fire the task. */
  watch_cmd?: string;
  /** Route deliveries into this session by title (empty ⇒ a fresh session per run). */
  target_session?: string;
  /** Cap on in-flight sessions for a watch task (#1892): 0/absent = unlimited.
   *  Meaningful only on a watch task with no target_session — the shape
   *  task.CapApplies describes — and absent on any task that cannot carry one. */
  max_concurrent_runs?: number;
  /** The repo root the task belongs to — the project it groups under. */
  project_path: string;
  /** The agent program; empty resolves the repo default at run time. */
  program: string;
  enabled: boolean;
  /** RFC3339 creation time. */
  created_at: string;
  /** RFC3339 last-run time (absent until the task first runs). */
  last_run_at?: string;
  /** The outcome of the last run (scheduler-owned; absent until first run). */
  last_run_status?: string;

  // Schedule health (#3623). Every field below is DERIVED BY THE DAEMON at read
  // time and never stored, so a client renders them and never sends them —
  // AddTask/UpdateTask ignore them, and the store strips them on both sides.
  // They arrive on the records ListTasks returns, which is why showing them here
  // is rendering rather than plumbing (#3626).

  /** The task's last run precedes its most recent scheduled occurrence by more
   *  than one slack window: it has stopped firing. */
  overdue?: boolean;
  /** How many scheduled fires it has missed since. */
  missed_occurrences?: number;
  /** The count above hit the derivation's cap and is a FLOOR, not an exact
   *  number — render it as "N+" rather than as N. */
  missed_occurrences_capped?: boolean;
  /** The scheduler cannot derive a next run from this task's expression: it has
   *  no trigger, the expression does not parse, or nothing matches inside the
   *  scheduler's search horizon. Not overdue (nothing was ever due) and not
   *  healthy either. */
  unschedulable?: boolean;
  /** WHICH shape of unschedulable, straight from the daemon's own classifier
   *  (task.UnschedulableReason). Present only when `unschedulable` is set.
   *  Re-deriving this from `cron_expr` here is what had other surfaces calling an
   *  ABSENT expression invalid, so read it rather than reclassify. */
  unschedulable_reason?: "no-trigger" | "invalid-expression" | "no-occurrence";
  /** No lateness verdict could be reached — nothing to measure from, or nothing
   *  the schedule can be evaluated against. UNKNOWN, not healthy. */
  unassessable?: boolean;
  /** RFC3339 time the LIVE scheduler entry will next fire, read off what is
   *  armed rather than recomputed from the expression. Absent when the task is
   *  not armed, and that absence is itself the signal. */
  next_run_at?: string;
  /** The task is enabled and `next_run_at` is more than 60 days out — usually a
   *  dated cron re-armed for next year (#4843). Decided by the daemon's
   *  task.NextRunFarOut; read it rather than re-derive the threshold here. */
  next_run_far?: boolean;
  /** The live arming observation: "armed", "not-armed", or ABSENT when no daemon
   *  has reported on it (none running, or one still starting). Absent must never
   *  be read as "not armed". */
  arming?: string;
}

/**
 * A FIELD-LEVEL patch for UpdateTask (task.TaskUpdate, #1700): only the fields
 * present are changed; the daemon leaves every omitted field as-stored, merging
 * the patch onto the freshly-loaded record under its file lock. So the
 * enable/disable toggle sends just `{ enabled }` and can never clobber a
 * concurrent edit another client made to a different field. Field names/JSON tags
 * match the Go TaskUpdate struct EXACTLY (the daemon rejects unknown keys).
 */
export interface TaskUpdate {
  on_complete?: string;
  /** "prompt", "mail", or "" for the default; absent leaves it alone. */
  deliver?: string;
  /** "" clears the pick; absent leaves it alone. */
  host?: string;
  name?: string;
  prompt?: string;
  cron_expr?: string;
  watch_cmd?: string;
  target_session?: string;
  /** New cap on a watch task's in-flight sessions (#4180). The edit form always
   *  sends it: unlike the CLI's gob socket, JSON keeps an explicit 0, which is
   *  how a cap is reverted to unlimited (task.TaskUpdate.MaxConcurrentRuns is a
   *  *int for exactly this reason). */
  max_concurrent_runs?: number;
  /** The repo root the task belongs to — the project it groups under. Present so
   *  the edit form can move a task between projects (#1935); the Go task.TaskUpdate
   *  struct carries it, and the TUI already edits it (ui/task_pane_edit.go). */
  project_path?: string;
  program?: string;
  enabled?: boolean;
}

/**
 * The project compare-and-swap every task mutation carries (#3230): the Go
 * task.ProjectExpectation, field names/JSON tags matched EXACTLY. The daemon
 * re-checks — under the same locked operation that mutates the task — that the
 * task is still bound to the project the pane displayed it under, and refuses
 * the action if another client rebound it meanwhile. `enforce` distinguishes
 * "expected to be unbound" (project_path "") from "no expectation" — an absent
 * or zero-value expect disables the check, which is why the api layer builds
 * this from the displayed record itself rather than letting callers pass one.
 */
export interface ProjectExpectation {
  enforce: boolean;
  project_path: string;
}

/**
 * The slice of a displayed task record a mutation needs: the stable id to
 * target and the project binding to pin (#3230). The api.ts mutation helpers
 * take this instead of the full TaskData both because it is all they read and
 * because the surface-parity audit (parity/derive_test.go webNestedValueReach)
 * derives AddTask's reachable payload from every TaskData-typed parameter in
 * api.ts — typing the mutations TaskData would make their pass-through call
 * sites unanalyzable. Callers still hand over the full displayed TaskData;
 * structural typing narrows it here.
 */
export interface TaskMutationRef {
  id: string;
  project_path: string;
}

/** The ListTasks RPC response (daemon/control_types.go: ListTasksResponse). */
export interface TasksResponse {
  tasks: TaskData[] | null;
}

/** agentproto.EventType (agentproto/message.go): the /v1/events discriminators. */
export type EventType =
  | "session.created"
  | "session.updated"
  | "session.killed"
  | "session.archived"
  | "session.restored"
  | "projects.changed"
  | "task.created"
  | "task.updated"
  | "task.removed"
  | "proposal.changed"
  | "webtab.blocked";

/**
 * agentproto.Event (agentproto/message.go): one message on the /v1/events plane.
 * A session.* event's `data` is a marshaled InstanceData; created/updated carry
 * the full projection, while killed/archived/restored carry `{id, title}` — the
 * STABLE id plus the title (daemon/control_server.go, #1592 Phase 5 PR5). The
 * client keys its rail off the id (not the collision-prone title) and only falls
 * back to the title when a legacy/disk-only record carries no id.
 */
export interface WireEvent {
  type: EventType;
  data?: SessionData;
}

/**
 * config.ConfigEntry (config/manifest_value.go): one user-facing global config
 * key — its purpose, type, default, tier, whether it is settable, and the
 * user's live value — as returned by GetConfig.
 *
 * This is the whole reason the config screen has no key list of its own. The
 * manifest is derived from config_types.go and pinned to it by a reflective
 * coverage test, so a key added there arrives here automatically and the web
 * form renders it with no edit to the bundle. A hand-written form would drift
 * the moment someone added a key — which is exactly the class the manifest
 * exists to kill.
 */
export interface ConfigEntry {
  key: string;
  type: string;
  /** Every accepted config shape when the normalized `type` alone is
   *  incomplete, such as theme's named string preset or custom table. */
  accepted_types?: string[];
  default: string;
  purpose: string;
  tier: number;
  tier_name: string;
  /** The MANIFEST's claim that `af config set` accepts this whole key. Dynamic
   *  families also retain their leaf form (`program_overrides.claude`). */
  settable: boolean;
  /** Present when the value is enumerated; drives a picker instead of a text
   *  field. For a table it constrains the entry NAMES, not the value. */
  enum?: string[];
  value: string;
  /** True for every key today: a successful save carries the writer's exact
   *  per-key effect notice (live now, next daemon start, or next af launch). */
  requires_restart: boolean;
  /** Set on a project read (#7009) when a non-global layer supplied `value`:
   *  "project", "personal", "project+personal", or "personal-ignored". An OPEN
   *  set — any other non-empty value still means "not the global value", and
   *  must render as such rather than be dropped. */
  scope?: string;
  /** The global file's value when `scope` is set (absent means unset). It is
   *  what a save writes, so it is the control's baseline — see editBaseline. */
  global_value?: string;
}

/** GetConfigResponse (daemon/control_types.go). */
export interface ConfigResponse {
  entries: ConfigEntry[];
  /** The config.toml the values were read from, so the UI can name the file it
   *  is editing rather than leaving an AF_HOME user guessing. */
  path: string;
  /** The project root a `repo_path` read resolved (#7009); "" otherwise. */
  project_root?: string;
  /** Why a `repo_path` read fell back to global values; "" otherwise. Names
   *  only the path that was sent. */
  project_error?: string;
}

/** config.SetResult (config/configset.go), as returned by SetConfigValue. */
export interface ConfigSetResult {
  key: string;
  value: string;
  path: string;
  requires_restart: boolean;
  /** Per-write warnings from the writer itself (e.g. an unregistered
   *  default_accounts.<agent> name). A channel distinct from the response's
   *  apply-time `warnings`: the daemon fills this even when the live apply
   *  produced none (#5266). */
  warnings?: string[];
}

/** SetConfigValueResponse (daemon/control_types.go). The restart notice rides
 *  on the response rather than being duplicated here so the TUI, the web UI,
 *  and the CLI cannot drift into three accounts of when an edit takes effect. */
export interface ConfigSetResponse {
  result: ConfigSetResult;
  restart_notice: string;
  /** Save-time warnings, including a live-apply error whose details the
   *  restart notice tells the operator to resolve. Optional for older daemons. */
  warnings?: string[];
  /** Machine-readable live-apply result. Optional for older daemons; the form
   * renders the notice and warnings rather than re-deriving their policy. */
  apply_outcome?: "applied" | "deferred" | "no_daemon" | "failed" | "unconfirmed" | "unknown";
  /** Where the daemon is ACCEPTING now, when the written key moved one of its
   *  listeners (#3722) — absent for every other key. Saving network.listen_addr
   *  from this form moves the very listener the form is talking over, so the
   *  daemon names the new address in the reply it flushes on the old connection;
   *  without it the operator is told where they are NOT and left to guess where
   *  they are. Optional: an older daemon does not send it. */
  listener_addr?: string;
}

/** config.HostConfig (config/hosts.go) — one entry of the operator's global
 *  `hosts` table: the ssh destination a session runs on when it picks this
 *  host. `host` is required and never carries a user or port; those are the
 *  sibling fields. Carried to and from the daemon in the `hosts` config value
 *  and in a hosts_edit add. */
export interface HostEntry {
  host: string;
  user?: string;
  port?: number;
  identity_file?: string;
  workspace_root?: string;
  host_key_verification?: string;
  use_ssh_config?: boolean;
}

/** config.HostsEdit (config/hosts_edit.go) — one per-entry edit of the host
 *  table, applied by the writer as a single read-modify-write under the config
 *  file lock (#5855). Sent inside SetConfigValue's `hosts_edit`; only a daemon
 *  advertising config_hosts_edit (GET /v1/health) may be sent it — an older one
 *  tolerates the unknown field and would write an EMPTY hosts value in its
 *  place. */
export interface HostsEdit {
  /** "add" or "remove". */
  op: string;
  /** The host's list name — what `--host <name>` takes. */
  name: string;
  /** The entry to add (op "add"). */
  host?: HostEntry;
  /** For a remove, also clears default_host when it names `name`, in the same
   *  lock hold. Without it removing the default is refused. */
  clear_default?: boolean;
}

/** daemon.HostCheckResult (daemon/checkhost.go) — one host's probe outcome from
 *  CheckHost. `complete` true means git, tmux and gh each gave a recognised
 *  answer; a reachable host with it false answered something af could not read,
 *  so it is unknown, never ready (#5841). */
export interface HostCheckResult {
  name: string;
  /** False when this host was skipped because another probe of it was already
   *  running; `readiness` then carries the cached verdict. */
  probed: boolean;
  /** False when the probe could not run; `error` says why. */
  reachable: boolean;
  error?: string;
  problems?: string[];
  warnings?: string[];
  complete: boolean;
  /** The cached verdict after the probe: ready | blocked | stale | unprobed. */
  readiness: string;
}

/** CheckHostResponse (daemon/checkhost.go). */
export interface CheckHostResponse {
  hosts: HostCheckResult[];
}

/** PingResponse's capability flags the web reads (daemon/control_types.go) via
 *  GET /v1/health — af() is POST-only, so the health alias is fetched directly,
 *  the same shape config-assistant's DELETE hand-rolls. */
export interface DaemonHealth {
  version?: string;
  /** The daemon honors SetConfigValueRequest.hosts_edit. Absent (or unreadable)
   *  means the hosts-edit send must be refused client-side: it would silently
   *  write an empty `hosts` (daemon/control_types.go). */
  config_hosts_edit?: boolean;
}

/** config.SourceRef (config/provenance.go) — the exact configuration location
 *  that supplied an effective scalar or composite leaf. */
export interface SourceRef {
  layer: string;
  path?: string;
  format?: string;
  key_path: string;
}

/** config.CandidateTrace (config/provenance.go) — one source considered while
 *  resolving a key. `value` is the configured value at that source; absent and
 *  disallowed candidates carry null. */
export interface CandidateTrace {
  layer: string;
  path?: string;
  format?: string;
  key_path: string;
  allowed: boolean;
  present: boolean;
  value: unknown;
  result: string;
  reason: string;
}

/** config.ResolvedValue (config/provenance.go) — an effective config value and
 *  the complete trace that produced it. Replace/list keys name one `winner`;
 *  composite keys instead carry a source per leaf in `origins`, so a composite
 *  is never assigned a fake winner. */
export interface ResolvedValue {
  key: string;
  value: unknown;
  default?: string;
  merge: string;
  precedence: string[];
  winner?: SourceRef;
  origins?: Record<string, SourceRef>;
  candidates: CandidateTrace[];
}

/** daemon.ExplainConfigResponse (daemon/control_types.go, #4803) — the shared
 *  provenance explanation the CLI renders from `af config get --explain`,
 *  served to clients that cannot resolve in-process. `scope` is "global", or
 *  "project" for a `repo_path` explain (#7009); the daemon deliberately does
 *  not consult its running config snapshot (`running_value_checked`), so the
 *  trace describes on-disk sources. */
export interface ExplainConfigResponse {
  explanation: ResolvedValue;
  scope: string;
  running_value_checked: boolean;
}

/** daemon.AccountEntry — one registered agent account (#3384/#3385).
 *
 *  It never carries credential material. `dir` is the DIRECTORY af points the
 *  agent's credential-root variable at, and `logged_in` is the presence of the
 *  agent's own credential file inside it, read by stat. So `logged_in` means
 *  "this account has an identity", not "this identity still works": only the
 *  agent can say the latter, and af never opens the file to ask. */
export interface AccountEntry {
  agent: string;
  name: string;
  dir: string;
  /** True while a session cannot yet be scoped to this agent's accounts —
   *  registering and logging in still work. */
  registration_only: boolean;
  logged_in: boolean;
}

/** ListAccountsResponse (daemon/control_types_accounts.go).
 *
 *  `agents` is not derivable from `entries`: a fresh install has no accounts and
 *  the register form still has to offer the agents one can be made for. */
export interface AccountsResponse {
  entries: AccountEntry[];
  agents: string[];
  /** Per agent, the account a create with NO explicit account would run as for
   *  the project this was fetched for — the `default_accounts` config key,
   *  resolved by the daemon through the precedence the create applies (#3386).
   *  An agent with no configured default is absent, meaning the ambient identity.
   *
   *  Optional because the daemon omits it when empty, and because a daemon older
   *  than this client does not send it at all — in which case the picker simply
   *  offers no preselection, which is what it did before this field existed. */
  defaults?: Record<string, string>;
  /** Per agent name, the agent its resolved program_overrides command actually
   *  launches for this repo. A handoff picker classifies a target's account
   *  capability by this value, not the enum: codex→aider drops the scope rather
   *  than needing an account no Aider registry could honor (#4430 review).
   *
   *  Optional for the same reason as defaults — an older daemon does not send
   *  it, and the enum fallback restores the old classification. */
  resolved_agents?: Record<string, string>;
}

/** RegisterAccountResponse (daemon/control_types_accounts.go). */
export interface RegisterAccountResponse {
  entry: AccountEntry;
  /** What the agent's credential-root variable relocates, and anything af could
   *  not verify about the directory. Never about a credential's contents. */
  notices?: string[];
}

/** One agent's line of the QuotaReport (daemon/control_types_quota.go): the
 *  four columns `af quota` prints, rendered server-side so every surface shows
 *  the daemon's own words (#2983). The strings are the content — no client
 *  re-derives them from codes. */
export interface QuotaAgentRow {
  program: string;
  quota: string;
  observed: string;
  sessions: number;
  limited_sessions: number;
  /** RFC3339; absent when the parked limit carried no reset time. */
  reset_at?: string;
  /** The row's sentence — reset times included — rendered at serve time. */
  detail: string;
}

/** One per-account evidence row of the QuotaReport (quota/accounts.go:
 *  RenderedAccount) — the wire shape the daemon's QuotaReport serves, so the
 *  TUI, the web, and a remote `af quota` all show the daemon's own words
 *  rather than re-deriving the vocabulary. Field names match the Go struct's
 *  JSON tags exactly so this decodes the daemon projection as-is. */
export interface RenderedAccount {
  /** The agent the account belongs to ("codex" today; codex-only until
   *  another agent's equivalent rollout record is proven). */
  agent: string;
  /** The account name as registered under the af home. */
  name: string;
  /** The observed-evidence verdict ("observed", "unknown", "no evidence"). */
  observed: string;
  /** The rendered window list ("primary 42%, secondary 4%"), or "—" when
   *  there is nothing to show. Never blank. */
  windows: string;
  /** The row's sentence — when the newest claim was recorded, or why the
   *  verdict is not "observed". */
  detail: string;
}

/** QuotaReportResponse (daemon/control_types_quota.go). */
export interface QuotaReportResponse {
  agents: QuotaAgentRow[];
  /** Completeness caveats (record files that could not be read or parsed).
   *  Shown when present — an incomplete report that hides them reads as
   *  authoritative. */
  warnings?: string[];
  /** The per-account evidence section — what af recorded in each registered
   *  account's own rollout files (#6776). Absent (omitempty) under the
   *  absent-[account_handoff] condition, when no handoff machinery ever ran
   *  here: that shape is no section at all. The web mirrors it (optional, like
   *  the Go `omitempty`) and renders the section whenever the daemon serves
   *  it, matching `af quota`'s ACCOUNTS block. */
  accounts?: RenderedAccount[];
  /** The rendered mover line — the configured auto-handoff mode plus any
   *  recorded halt (R16: a halted mover is never silent). Absent under the
   *  absent-table condition, when no handoff machinery ever ran here. */
  mover?: string;
}

/** AccountLoginResponse (daemon/control_types_accounts.go). */
export interface AccountLoginResponse {
  agent: string;
  name: string;
  dir: string;
  /** The exact invocation the pane runs — the agent's own login command — so the
   *  UI can show what af is running rather than assert it. */
  program: string;
  /** The tmux session to attach to. EMPTY when `finished` is true: the flow ended
   *  before af could hand over a terminal and there is nothing to watch. */
  session_name: string;
  socket_path: string;
  /** True when this call joined a login flow that was already open. */
  reused: boolean;
  /** True when the agent's login command ran to completion before af could hand
   *  over the terminal. */
  finished: boolean;
  logged_in: boolean;
  notices?: string[];
}
