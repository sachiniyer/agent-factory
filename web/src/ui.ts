import { renderMutationOutcome, recoveryScreen, scopeRecovery, type MutationOutcomeNotice } from "./recovery.js";
// The view layer of the web client (#1592 Phase 5). It renders two views into
// #app: the paste-token login (design §1.2) and the authed app — a left rail of
// live sessions (PR3) beside a main pane that now hosts the live attach terminal
// (PR4). The rail mirrors the TUI sidebar (ui/sidebar_render.go): a status dot per
// row from the daemon projection, the title with the TUI's [lost]/[deleting]/
// [limit]/[remote] prefixes, and the branch as the secondary line.
//
// Rendering is direct DOM via a tiny `h()` helper (no framework, design §3.1) and
// is strictly CSP-safe: no inline scripts, no inline event handlers, no innerHTML
// with markup — everything is createElement + addEventListener.
//
// The app phase is rendered by an AppShell that patches the DOM IN PLACE rather
// than rebuilding the tree on every store update. This matters now that the main
// pane holds a stateful, focused xterm: a full rebuild on each session.* event
// would detach the terminal's <textarea> and steal keyboard focus mid-type. So the
// shell keeps ONE persistent terminal-host node and only re-touches the parts that
// actually changed — the rail list, the pane header — leaving the
// terminal host (and its focus/scrollback) untouched except when the SELECTED
// session changes (a deliberate user act that rebuilds the terminal anyway).

import type { EventStreamStatus } from "./events.js";
import { icon } from "./icon.js";
import { connectionInput, connectionNotice, connectionWords, isDown } from "./connection.js";
import type { KeyboardFocus, View } from "./nav.js";
import { h } from "./dom.js";
import { chunkLoader, importLazyChunk } from "./chunk_loader.js";
import { voiceInput, type VoiceTarget } from "./voice-input.js";
import { isSessionFirst, sessionFirstComposition, appbarControls, viewNavigation, terminalChrome, applyTerminalTitle, applyTerminalPlacement, actionsDisclosure, placeMenu, answeredLabel } from "./components.js";
import { type DragPayload, type TabDropResult, resolveDragTab, TAB_DND_MIME } from "./layout.js";
import {
  FILTER_KINDS,
  filterLabel,
  filterSessions,
  hiddenCount,
  isDefaultFilter,
  type StatusFilter,
} from "./filter.js";
import { type ArchiveState, archiveHasMore, archivedCount, railKindCounts } from "./archive.js";
import { projectMeta, projectName, type ProjectSummary, projectSummaries, scopeToProject } from "./project.js";
import type { RegisteredProject } from "./api.js";
import { replaceProjectMenuChildren, replaceFilterMenuChildren } from "./project-menu-focus.js";
import { serializeProjectRoute } from "./route.js";
import { applyProjectColor, applyProjectFavicon, projectColor, projectColorRow } from "./project_color.js";
import {
  agentConfigSkippedText,
  archiveWarningText,
  attentionReason,
  attentionWords,
  otherAttentionCount,
  hasAttention,
  callbackUnavailableText,
  handoffActionVisible,
  canProposal,
  compareSessionsForRail,
  isArchived,
  isCreating,
  isRestoringLiveSession,
  idleReasonDetail,
  pausedDetail,
  setupRunningDetail,
  killPendingDetail,
  unreachableDetail,
  isLimitReached,
  hasLimitWallLiveness,
  isPendingAgentHandoffDeliveryUnconfirmed,
  isPendingAgentHandoffDeliveryConfirmable,
  isPendingManualHandoffDeliveryUnconfirmed,
  isPendingSwapDeliveryConfirmable,
  OPERATOR_KIND_LABELS,
  placementDetail,
  placementShort,
  type OperatorKind,
  operatorKind,
  rowDot,
  rowStatus,
  rowTitleParts,
  isOffBoxWorkspace,
  sessionWarningText,
} from "./status.js";
import type { AccountsState } from "./accounts.js";
import type { HostAddDraft, HostsState } from "./hosts.js";
import type { QuotaState } from "./quota.js";
import type { ConfigScope, ConfigStatus, ExplainOutcome } from "./config.js";
import { ConfigSlot } from "./config_slot.js";
import type { NotifyHandle } from "./notifications.js";
import { docsShortcuts } from "./docs_shortcut.js";
import { isRenameableTab, tabDisplayLabel, tabIcon, tabLabel } from "./tablabel.js";
import { insertionIndexAt, reorderTargetIndex } from "./tabreorder.js";
import { activeRevealKey, scrollDeltaToReveal, shouldRevealActive, tabOverflowFlags } from "./tabscroll.js";
import { pressDistance, TAB_PRESS_LIMITS, tabDragFeedbackRegion, tabPressVerdict } from "./tabtouch.js";
import { KeyedRows, orderChildren } from "./keyed-rows.js";
import { sessionKey } from "./sessions.js";
import { heldFolds, sessionTree, type TreeRow } from "./session_tree.js";
import { QuestionSlot } from "./question_slot.js";
import type { AnswerInput, AnsweredHistory, QuestionEntry } from "./questions.js";
import { listToken, rebuildKeepingScroll } from "./scrollkeep.js";
import { TasksPane } from "./tasks.js";
import { type ThemeChoice, THEME_CHOICES, currentMode, themeSurfaces } from "./theme.js";
import type { TerminalStatus } from "./terminal.js";
import {
  type ConfigEntry,
  type LifecycleAction,
  type SessionData,
  type SkippedRepo,
  type TabExitData,
  type TabKindAllowance,
  type TaskData,
  TabKind,
} from "./types.js";
import { phoneMedia } from "./phone.js";

/** The daemon's stable reason codes for a skipped repo (daemon/snapshot.go). Mirror
 *  the exact strings the Go side stamps so the web never reclassifies a reason the
 *  daemon owns — an unknown value renders as corrupted, which is all an older daemon
 *  ever sent. */
export const SKIPPED_REPO_REASON = {
  corrupted: "corrupted-instances-json",
  unreadable: "unreadable-instances-json",
  newerSchema: "newer-schema-instances-json",
  rowsFailed: "rows-failed-to-load",
} as const;

/** A short, human-readable label for a skipped repo's reason. Mirrors the
 *  classification in api/skipped_repos.go (splitSkippedRepos) so the web and the CLI
 *  name the same failure. Unknown/empty → corrupted (the older-daemon default). */
export function skippedRepoReasonLabel(reason: string | undefined): string {
  switch (reason) {
    case SKIPPED_REPO_REASON.unreadable:
      return "instances.json could not be read";
    case SKIPPED_REPO_REASON.newerSchema:
      return "instances.json written by a newer af";
    case SKIPPED_REPO_REASON.rowsFailed:
      return "some sessions could not be loaded (worktree or tmux gone)";
    default:
      return "instances.json is corrupted";
  }
}

/** The one-line repair hint for a skipped repo's reason. Mirrors the constant hints
 *  in api/skipped_repos.go verbatim so the web sends the operator to the SAME remedy
 *  the CLI does — the daemon is the contract, and a different remedy here would drift
 *  the moment the CLI's hint is refined. Unknown/empty → corrupted. */
export function skippedRepoRepairHint(reason: string | undefined): string {
  switch (reason) {
    case SKIPPED_REPO_REASON.unreadable:
      return "Make the file(s) readable by the user the af daemon runs as (check ownership, permissions and the disk), then restart the daemon so it re-reads them; do not delete them, they hold the hidden sessions.";
    case SKIPPED_REPO_REASON.newerSchema:
      return "Upgrade af to a version that understands the newer state file, then restart the daemon; do not edit or delete these files, they hold sessions this binary cannot read.";
    case SKIPPED_REPO_REASON.rowsFailed:
      return "Restore or delete the sessions the daemon could not load (their worktree or tmux is gone), then the daemon re-reads the complete list on the next poll; e.g. `af sessions restore <title>` or `af sessions kill <title>`; the instances.json itself is not the problem.";
    default:
      return "Stop the af daemon, copy the corrupt file(s) aside, fix the JSON or restore it from a backup, then start the daemon; af keeps no backup of these files.";
  }
}

/** The tab kinds the web UI can create with no further input from the user. A
 *  web tab is deliberately absent: its target comes from whatever an agent is
 *  running, so it stays CLI/API-created (see docs/web.md). */
export type NewTabKind = "shell" | "vscode";

/** A row carrying the Go domain's positive lifecycle capability and a stable
 *  destructive-action target. Lifecycle callbacks accept only this narrowed type,
 *  so a visible but inert row cannot reach them through the normal code path. */
export type ActionableSession = SessionData & { id: string; lifecycle_action: LifecycleAction };

/** A row carrying the Go domain's positive teardown capability and stable target.
 *  This is intentionally not implied by ActionableSession: startup-unknown rows
 *  are killable while archive/restore and attach remain unavailable. */
export type KillableSession = SessionData & { id: string; can_kill: true };

export type ManagedSession = ActionableSession | KillableSession;

/** Fail-closed wire narrowing only — the policy itself lives in Go's
 *  session.LifecycleAction (#2234). Exact values reject a malformed or stale
 *  projection instead of manufacturing an action in the browser. */
export function isActionableSession(s: SessionData): s is ActionableSession {
  return (
    typeof s.id === "string" &&
    s.id !== "" &&
    (s.lifecycle_action === "archive" || s.lifecycle_action === "restore")
  );
}

/** Whether a row may be opened (selected into a pane, attached, walked by j/k).
 *  Every lifecycle-actionable row can. Opening is deliberately separate from the
 *  lifecycle verbs: those stay keyed to isActionableSession.
 *
 *  One kind of row opens despite carrying no verb, and it still fails closed
 *  on the same durable causes that make any other row inert (#4394):
 *
 *   - a live session under its own RESTORE (#8053): OpRestoring withholds
 *     lifecycle_action because the op fence exists to refuse a competing
 *     archive/restore — not because the row stopped being a live session. The
 *     restore respawns only the agent tab while sibling tabs keep their live
 *     panes (isRestoringLiveSession), and syncSplit + the keyboard gate read
 *     this predicate, so dropping the row here is what tore a live shell pane
 *     down mid-keystroke and swallowed the input typed into it. Every OTHER op
 *     either has no live pane yet or is ending the one it has (#6104), so it
 *     still fences the row. */
export function isOpenableSession(s: SessionData): s is SessionData & { id: string } {
  if (isActionableSession(s)) {
    return true;
  }
  if (
    typeof s.id !== "string" ||
    s.id === "" ||
    s.user_killed === true ||
    s.startup_state_unknown === true ||
    s.pending_account_swap !== undefined ||
    s.unreachable
  ) {
    return false;
  }
  return isRestoringLiveSession(s);
}

export type RetryActionPresentation = {
  kind: "limit" | "handoff";
  label: string;
  title: string;
};

/** The selected row's explicit recovery action. A delivery-unconfirmed handoff
 * keeps a distinct label so Retry never looks like an unrelated quota control. */
export function retryActionForSession(s: SessionData): RetryActionPresentation | null {
  if (
    isPendingAgentHandoffDeliveryUnconfirmed(s) &&
    s.startup_state_unknown === true &&
    hasLimitWallLiveness(s)
  ) {
    // The daemon's LiveLimitReached arm queues the pending mission into the
    // stored Prompt — the scheduled limit retry sends it when the agent
    // resumes. Nothing is resent now and nothing is restarted, so the button
    // must not promise either (#6928 review MED).
    return {
      kind: "handoff",
      label: "Queue for limit resume",
      title: "Queue the pending mission — it sends when the agent resumes",
    };
  }
  if (
    isPendingManualHandoffDeliveryUnconfirmed(s) ||
    isPendingAgentHandoffDeliveryUnconfirmed(s)
  ) {
    return {
      kind: "handoff",
      label: "Retry handoff",
      title: "Retry the handoff after inspecting the pane",
    };
  }
  if (isLimitReached(s)) {
    return { kind: "limit", label: "Retry limit", title: "Retry after the usage limit" };
  }
  return null;
}

function patchRetryButton(button: HTMLElement, action: RetryActionPresentation | null): void {
  button.hidden = action === null;
  if (action) {
    button.textContent = action.label;
    button.title = action.title;
  }
}

/** The selected row's no-resend delivery exit (#4429). Distinct from
 *  retryActionForSession: a confirmable row may ALSO be retryable, in which case
 *  the head offers both verbs side by side and the operator's pane inspection
 *  decides between them. Kept off Retry itself so a resend never silently wears
 *  a "delivered" meaning. */
export function markDeliveredActionForSession(s: SessionData): RetryActionPresentation | null {
  if (
    isPendingAgentHandoffDeliveryConfirmable(s) ||
    isPendingSwapDeliveryConfirmable(s)
  ) {
    return {
      kind: "handoff",
      label: "Mark delivered",
      title: "The pane already shows the mission landed — retire it without resending",
    };
  }
  return null;
}

/** Fail-closed narrowing for the daemon's independent teardown capability. */
export function isKillableSession(s: SessionData): s is KillableSession {
  return typeof s.id === "string" && s.id !== "" && s.can_kill === true;
}

/** The whole client state: which view to show, the login details, and — once
 *  authed — the live session projection plus the current selection. */
export interface AppState {
  phase: "login" | "app";
  pendingRestores?: ReadonlySet<string>;
  /** the top-level view: the live sessions rail+terminal, or the tasks (scheduled
   *  automations) pane — both SCOPED to the selected project (redesign PR2). The
   *  appbar view tabs and the [ / ] keys switch it; it selects which body shows. */
  view: View;
  /** the selected project's repo root (redesign PR2), or null when there are no
   *  projects at all. The whole UI is scoped to it: the rail lists only this
   *  project's sessions and the tasks view only its tasks. The top-right switcher
   *  changes it; it is derived client-side by grouping sessions by repo and persisted
   *  to localStorage so it survives a reload. */
  selectedProject: string | null;
  /** whether THIS client must present a bearer token, from the /v1/auth-info probe
   *  (#1696). false ⇒ the daemon exempts this peer (loopback, or require_token=false),
   *  so the login view offers a one-click tokenless connect instead of the paste form.
   *  Defaults true so the paste form is shown until the probe says otherwise. */
  authRequired: boolean;
  /** true while a token probe is in flight (disables the login form). */
  connecting: boolean;
  /** an actionable message shown under the login form after a failed probe. */
  loginError: string | null;
  loginCondition?: "unavailable" | "expired";
  tasksError?: string;
  projectsError?: string;
  /** the live session projection (Snapshot + /v1/events), the rail's data. */
  sessions: SessionData[];
  /** What is known of the archived sessions the startup snapshot left out, and how
   *  far each project's archive has been read (#6178). */
  archive: ArchiveState;
  /** Repos the daemon dropped at startup (SnapshotResponse.skipped_repos, #4742),
   *  so the rail can surface their missing sessions as a persistent incompleteness
   *  notice instead of presenting the truncated projection as a complete list.
   *  Empty in the healthy steady state. Replaced wholesale on every snapshot
   *  commit (applySessions carries it on the snapshot evidence); event deltas do
   *  not touch it, since the skip set changes only when a snapshot refresh runs. */
  skippedRepos: SkippedRepo[];
  /** the selected row's STABLE id (session.id), or null when nothing is selected.
   *  Selection keys off the id, not the title: the attach terminal dials
   *  /v1/sessions/{id}/stream and titles can collide across repos (design §4). */
  selectedId: string | null;
  /** the /v1/events connection state, shown as a small header indicator. */
  live: EventStreamStatus;
  /** the attach terminal's connection state, shown in the pane header. */
  termStatus: TerminalStatus;
  /** epoch ms of the next scheduled reconnect of each socket, for the "Reconnecting…"
   *  chip's countdown (#6430); null/absent while no attempt is scheduled. */
  liveRetryAt?: number | null;
  termRetryAt?: number | null;
  /** which pane owns the keyboard (#1693): "rail" is the default nav mode (j/k move
   *  the selection); "terminal" means keys go to the agent — Escape included, as its
   *  interrupt (#2517) — until ctrl+] hands the keyboard back. Drives the visible
   *  focus indicator so the active mode is legible, mirroring the TUI. */
  focus: KeyboardFocus;
  /** the selected session's active tab index (#1592 Phase 5 PR7): 0 is the agent
   *  tab, 1-8 the user-created shell/process tabs. The attach terminal streams
   *  /stream?tab=<activeTab>, and the tab bar highlights it. Reset to 0 whenever
   *  the selection changes. With split panes (feat: drag-and-drop split tabs) this
   *  tracks the FOCUSED pane's tab, so the tab bar highlights the tab the keyboard
   *  is on. */
  activeTab: number;
  /** the tabs currently shown across ALL panes of the selected session (split.ts's
   *  layout mirror), so the tab bar can flag which tabs are already open in a pane.
   *  Defaults to [activeTab] — one pane — for the unsplit case. */
  shownTabs: number[];
  /** the subset of shownTabs whose pane's stream is open — a connecting or
   *  reconnecting pane shows its placeholder, not the tab's content, so attention
   *  acknowledgement waits for the agent tab to land here. */
  openTabs: number[];
  /** how many panes the selected session's RETAINED layout holds — distinct
   *  from shownTabs' length, which the fit can shrink to one while extra
   *  leaves stay hidden (#6563): close affordances gate on this so a touch
   *  user can still collapse a pane the layout is only hiding. */
  paneCount: number;
  /** an actionable message shown as a transient toast when a tab op (create/close)
   *  or a task op (toggle/trigger/remove) fails, or null when there is none. These
   *  ops have no modal to surface an error in (unlike create/kill/archive), so the
   *  failure is shown here instead of being silently swallowed (#1592 Phase 5 PR7/PR8). */
  tabError: string | null;
  /** The `af ask` questions shown as cards (#8448): every open question to the
   *  human, each on the session that asked it, plus any this page saw answered
   *  and the user has not dismissed. Absent until the first read lands. */
  questions?: QuestionEntry[];
  /** The selected session's answered `af ask` questions, newest first, for the
   *  top bar's "Answered questions (N)" button and its list (#8793); absent
   *  while there are none. */
  answered?: AnsweredHistory;
  tabNotice?: boolean;
  /** An optimistic mutation outcome remains explained until explicitly dismissed. */
  mutationError?: MutationOutcomeNotice;
  /** the live task projection (ListTasks + task.* events), the tasks view's data. */
  tasks: TaskData[];
  /** the daemon's registered-project records (listProjects, #2456 union) — the
   *  extra input, beside sessions + tasks, whose ROOTS projectSummaries /
   *  pickerProjects union so a registered-but-sessionless repo shows in the
   *  switcher and is creatable-into. The whole record is kept (not just roots)
   *  because id + path_exists are what the rebind affordance acts on.
   *  Refetched on connect and on every projects.changed event. */
  registeredProjects: RegisteredProject[];
  /** the config manifest zipped with the user's live values (GetConfig), the config
   *  view's data. There is no local key list: this IS the description of config, so
   *  a key added to config_types.go arrives here with no change to the bundle. */
  config: ConfigEntry[];
  /** the config.toml the values were read from, named in the config view so an
   *  AF_HOME user knows which file they are editing. */
  configPath: string;
  /** the project scope `config` was read in (#7009): the selected project it was
   *  asked for, the root the daemon honored, or why it could not. */
  configScope: ConfigScope;
  /** the outcome of the last config write — the daemon's echo and restart notice,
   *  or the validator's message when it refused — or null when there is none. */
  configStatus: ConfigStatus | null;
  /** the registered agent accounts with their logged-in state, the agents one can
   *  be registered for, and the outcome of the last account action (#3385).
   *
   *  It rides in the config view's state because that is where the section is
   *  rendered, and NOT in `config`: an account is a credential directory on the
   *  daemon host, not a manifest key, and merging the two would be the category
   *  error #3385 asks this surface to avoid. */
  accounts: AccountsState;
  /** the daemon's usage/quota report (QuotaReport, #2983), the Usage section's
   *  data. It rides in the config view's state for the same reason `accounts`
   *  does — it renders there — and is not config: it is computed from the
   *  daemon host's session records, so merging it into `config` would be the
   *  same category error. */
  quota: QuotaState;
  /** the Hosts section's data (#5571 W10.5): the daemon's hosts-edit
   *  capability bit, this view's CheckHost results, the last mutation's
   *  outcome, and which rows are mid-request. It rides beside `accounts`
   *  rather than inside `config`: the section's rows are DERIVED from the
   *  `hosts`/`default_host` entries (the parse lives in hosts.ts), so keeping
   *  them in `config` would double-store one fact. */
  hosts: HostsState;
  /** the persisted theme preference (redesign PR1): System follows the OS, Light/Dark
   *  force a mode. The config view's Theme picker sets it; theme.ts stamps data-theme on <html>
   *  and re-themes the live terminals. */
  themeChoice: ThemeChoice;
  /** which session states the rail shows (feat: hide archived by default). A pure
   *  client-side DISPLAY filter over the projection — archived sessions still arrive
   *  in every Snapshot, the rail just doesn't draw them unless asked. Defaults to
   *  every state but archived, is set by the rail's filter menu, and is persisted to
   *  localStorage (filter.ts) so the choice sticks per browser. */
  statusFilter: StatusFilter;
  /** The rail rows opened on this device (#8899), persisted by index.ts. */
  treeOpen?: readonly string[];
  /** Rows folded while the selection was `selectedId`: they stay folded though
   *  the selection would open them, until the selection moves. Not persisted. */
  treeFolded?: { selectedId: string | null; ids: readonly string[] };
}

/** The "Mail from agents" list (#8235) is a lazy chunk, loaded on its first opening. */
type MailListModule = typeof import("./mail_list.js");
const loadMailList = chunkLoader(() => importLazyChunk<MailListModule>("./lazy/mail-list.js"));

/** Callbacks the shell invokes; index.ts owns the real behavior. */
/** Why a dragged agent tab did not move. The mouse path refuses this by declining to
 *  be a drop target (the browser then shows a no-drop cursor); a finger has no cursor
 *  to read, so the same refusal has to be said out loud. Sentence case, `·` as the
 *  fragment separator, per the repo's copy conventions. */
export const TAB_PINNED_NOTICE = "Agent tab stays first · drag to a pane to split";

export interface Actions {
  connect(token: string): void;
  disconnect(): void;
  /** Opens a session by its stable id (null-safe: rows without an id are inert):
   *  selects the row AND hands the keyboard to its terminal, so a mouse click
   *  attaches exactly like Enter on the selected row (#1693). */
  open(id: string): void;
  /** Opens the new-session modal (#1592 Phase 5 PR5). */
  dismissNotice?(): void;
  retryConnection?(): void;
  retryTasks?(): void;
  newSession(): void;
  copyLink(): void;
  /** Opens the kill-confirm modal for this stably-addressed rail row. */
  kill(session: KillableSession): void;
  /** Opens the archive-confirm modal for this rail row. */
  archive(session: ActionableSession): void;
  /** Opens the restore-confirm modal for this rail row (an archived / Lost / Dead
   *  session): the reverse of archive (#1932). */
  restore(session: ActionableSession): void;
  /** Resumes the current selection from its usage-limit wall (#1934) — the web's
   *  analogue of the TUI's `c`. Fires immediately with NO confirm, matching the
   *  TUI: it is not destructive (it re-delivers the prompt the session was already
   *  going to run) and it is the obvious next step for a session that is stuck. */
  retryLimit(): void;
  /** Dismisses the selection's attention request — the × on the header chip. */
  clearAttention(): void;
  /** Answers an `af ask` question as the operator (#8448); resolves to an error
   *  to show on the card, or null once the answer is stored and the card gone. */
  answerQuestion?(entry: QuestionEntry, input: AnswerInput): Promise<string | null>;
  /** The daemon token the reads use, null while disconnected; the mail list
   *  (#8235) reads with it when it opens. */
  readToken?(): string | null;
  /** Retires the selection's pending handoff mission WITHOUT resending it
   *  (#4429) — the web half of the TUI resolve picker's "Mark delivered" row.
   *  Opens a confirm modal: the attestation is the operator's, so the click must
   *  be deliberate, unlike the no-confirm Retry. */
  markDelivered(): void;
  /** Hands the current selection off to a different agent (#2013) — the web's
   *  analogue of the TUI's `F`. Opens the agent picker; on confirm it swaps the
   *  agent in place, keeping the worktree and branch. Offered only for a
   *  handoff-capable selection (canHandoff), and DOES confirm (via the picker
   *  modal) because it stops a working agent, unlike the no-confirm Retry. */
  handoff(): void;
  /** Opens the proposal modal for the selected session (#6753) — the web's entry
   *  to `af proposal start|attach|detach`: start a proposal from the doc
   *  templates, attach to an existing one, or detach. Offered only for a
   *  proposal-capable selection (canProposal): a live, local-worktree session. */
  proposal(): void;
  /** Switches the selected session's active tab WITHOUT attaching — the keyboard
   *  stays in rail nav mode (the 1-9 keys, mirroring the TUI). */
  switchTab(index: number): void;
  /** Re-measures every live terminal after shell chrome changes usable geometry.
   *  The app shell owns drawer/view state, while SplitView owns
   *  xterm; this explicit boundary keeps those two owners synchronized without a
   *  resize-event shim or a polling timer. */
  layoutChanged(): void;
  /** Close the focused split pane; the session itself remains open. */
  closePane?(): void;
  /** Steps the shared terminal font size for this viewport's device class
   *  (#5500): ±1 selects the direction; the step size, clamp, and the debounced
   *  config write all live in terminal-font.ts. */
  stepTerminalFontSize(delta: number): void;
  /** The focused pane's terminal, for voice input (#8736). */
  voiceTarget?(): VoiceTarget | null;
  /** Opens the focused pane's find bar (#8954). */
  find?(): void;
  /** The focused pane's terminal, for the phone's Add photo button (#8927). */
  photoTarget?(): ((files: File[]) => void) | null;
  /** Switches to a tab AND attaches its terminal (a tab-bar click, mirroring how a
   *  session-row click attaches). */
  openTab(index: number): void;
  /** Creates a new tab on the selected session (the `t` key / + menu): a $SHELL
   *  terminal, or a VS Code editor on the session's worktree. */
  newTab(kind: NewTabKind): void;
  /** Closes the tab at `index` of the selected session (the `w` key / × button);
   *  the agent tab (index 0) is unclosable. */
  closeTab(index: number): void;
  /** Surfaces a transient message in the toast the failed-tab-op path already owns.
   *  For a UI condition the user needs told about that is NOT an error from the
   *  daemon, so it goes through the same visible channel instead of being swallowed
   *  (#2787's shape). */
  notice(message: string): void;
  /** Shows the drop zone a release at this viewport point would use, for a TOUCH tab
   *  drag — the live feedback `dragover` gives a mouse for free. Returns whether a
   *  pane is under the point at all; false means the finger is over the tab bar (or
   *  nothing), so the caller shows the bar's insertion indicator instead. */
  paneDropHintAt(clientX: number, clientY: number): boolean;
  /** Clears any pane drop zone left showing. */
  clearPaneDropHint(): void;
  /** Lands a touch-dragged tab on whichever pane is under the point, splitting or
   *  replacing exactly as a mouse drop does — the same body, not a copy of it
   *  (split.ts applyTabDrop). `landed` false means no pane was under the release;
   *  `changed` false means the pane rejected the drop and the layout is untouched
   *  (#4434 — one boolean cannot answer both questions). */
  dropTabOnPaneAt(clientX: number, clientY: number, drag: DragPayload): TabDropResult;
  /** Sets one global config key. index.ts POSTs SetConfigValue (the same validated,
   *  locked, atomic writer `af config set` uses), then re-reads the manifest so the
   *  form shows what the file actually holds. Validation is deliberately NOT done
   *  in the browser: a second copy of the rules is how a UI accepts a value the
   *  loader later rejects at startup. */
  setConfigValue(key: string, value: string): void;
  /** Opens the conversational config assistant (#2467): index.ts spawns-or-reuses
   *  the daemon-owned assistant, streams it into a chat overlay, and reaps it on
   *  close. The config pane only reports the intent; the shell owns the token and the
   *  modal host. */
  openConfigAssistant(): void;
  /** Opens the keys overlay (#8270): the `?` legend generated from the same
   *  KEY_BINDINGS table decideKey dispatches on. The appbar's Keys button is the
   *  mouse-side discovery path — the keyboard side is the `?` binding itself. */
  openKeys(): void;
  /** Resolves one config key's provenance through POST /v1/ExplainConfig (#4803)
   *  — the same config.ResolvedValue `af config get --explain` renders, computed
   *  daemon-side so the view formats a trace it could not diverge from. Always
   *  settles: a refusal arrives as `{ok:false}` text. */
  explainConfig(key: string): Promise<ExplainOutcome>;
  /** Creates an agent account's credential directory on the daemon host (#3385).
   *  Idempotent; the daemon holds the name rule and its refusal is shown verbatim. */
  registerAccount(agent: string, name: string): void;
  /** Runs the agent's OWN login flow for an account in a tmux session on the
   *  daemon host and opens its pane here (#3384/#3385). af never reads, stores or
   *  forwards the credential — it points one variable at a directory. */
  openAccountLogin(agent: string, name: string): void;
  /** POST /v1/CheckHost for one saved host, or every one when `name` is ""
   *  (#5571 W10.5) — `af hosts check`. The result lands in `hosts.checks`. */
  hostCheck(name: string): void;
  /** One atomic hosts_edit add — the same per-entry write `af hosts add` rides
   *  (#5571 W10.5) — plus the `default_host` write and the probe when the draft
   *  asks for them. */
  hostAdd(draft: HostAddDraft): void;
  /** One atomic hosts_edit remove (#5571 W10.5); `clearDefault` is only ever
   *  true when the removed host is the default. */
  hostRemove(name: string, clearDefault: boolean): void;
  /** Renames the tab with the stable IDENTITY `id` (tabIdentity) to `name` (#1813):
   *  the commit of the bar's inline edit. Only offered for a RENAMEABLE tab (web /
   *  process — see isRenameableTab); index.ts resolves the identity to the tab's
   *  CURRENT ordinal and name and calls the daemon, which returns the RESOLVED name
   *  (it may dup-suffix, `dup` → `dup-2`) and publishes session.updated for every
   *  client to repaint from.
   *
   *  An identity, NOT the ordinal the edit began at: an edit and its commit span two
   *  rosters (the tab list can be reordered or shrunk by another window WHILE the
   *  input is open — and that repaint is itself what blurs the input and commits it),
   *  so an ordinal would name whichever tab had since moved into the slot. Same
   *  principle, and the same reason, as closeSessionTab's tabToKeepOnClose.
   *
   *  The identity is the one CAPTURED WHEN THE EDIT OPENED (beginTabRename), so `id`
   *  may name a tab that no longer exists — another client can close it while the input
   *  is open. That is a MISS: index.ts reports it and renames nothing, rather than
   *  falling through to whatever now occupies the slot.
   *
   *  `sessionId` is the session the edit OPENED on, also captured at edit start. A
   *  render that reparents the bar (the user switching session/project) blurs the open
   *  input and so fires this commit against the NOW-selected session — where the edited
   *  tab legitimately does not exist. That is the user's own navigation, not a vanished
   *  tab, so index.ts abandons it silently rather than reporting a tab "gone" that is
   *  still there in the session they left. The miss is only reported when the session
   *  is unchanged. */
  renameTab(id: string, name: string, sessionId: string): void;
  /** Moves the tab at `from` to the 0-based `to` (#1813): the commit of a drag
   *  within the tab bar. The agent tab is pinned at 0 — neither index may be it,
   *  which the bar enforces before calling and the daemon refuses regardless. */
  reorderTab(from: number, to: number): void;
  /** Switches the top-level view: the appbar view tabs and the [ / ] keys route
   *  here; index.ts flips the store and hands the keyboard back to the rail (blurring
   *  the terminal) when leaving the sessions view. */
  switchView(view: View): void;
  /** Switches the active project (redesign PR2): the top-right switcher menu routes
   *  here; index.ts scopes the rail + views to `root`, persists it, and drops a
   *  selection that no longer belongs to the new project. */
  switchProject(root: string): void;
  /** Shows/hides one session state in the rail (feat: hide archived by default): the
   *  filter menu's checkboxes and the empty state's inline "Show archived" route
   *  here; index.ts flips the store and persists the whole filter. */
  setStatusFilter(kind: OperatorKind, on: boolean): void;
  /** Restores the default filter — every state but archived. */
  resetStatusFilter(): void;
  /** Opens or folds the rows under a rail row (#8899). */
  setFold?(id: string, open: boolean): void;
  /** Opens "Move under…" for a live session (#8899). */
  reparent?(session: ManagedSession): void;
  /** Reads the next page of the selected project's archive (#6178), or retries a failed read. */
  loadMoreArchived(): void;
  /** Opens the add-task modal (#1592 Phase 5 PR8). */
  addTask(): void;
  /** Opens the edit-task modal seeded from the task, submitting via UpdateTask (#1935). */
  editTask(task: TaskData): void;
  /** Enables/disables a task via UpdateTask. */
  toggleTask(task: TaskData): Promise<boolean>;
  /** Fires a task now via TriggerTask (enabled cron tasks). */
  triggerTask(task: TaskData): void;
  /** Removes a task via RemoveTask. */
  removeTask(task: TaskData): void;
  /** Opens the delete-project confirm for a project row (#1735); on confirm
   *  index.ts calls DeleteProject, which removes the project registration and
   *  archives each restorable live session. */
  deleteProject(root: string, label: string): void;
  /** Opens the add-project modal (#2456): register a git checkout by path or
   *  git URL via RegisterProject so it appears as an empty project you can
   *  create into. */
  addProject(): void;
  /** Opens the rebind-project modal (`af projects rebind`): repoint a registered
   *  project's stable identity at the checkout it should track now — the repair
   *  after that checkout was moved or recloned. */
  rebindProject(id: string, label: string): void;
  /** Sets (or, with "", clears) the display color of the project at root,
   *  registering it first when it has no registry record yet. */
  setProjectColor(root: string, color: string): void;
  /** Sets the theme preference (redesign PR1): persists it, stamps data-theme on
   *  <html>, and re-themes the live terminals. */
  setTheme(choice: ThemeChoice): void;
}

/** Only known local restores can skip consent. Empty is the legacy local encoding
 *  (session.InstanceData.UsesLocalTmux); unknown future backends keep consent. */
export function restoreRequiresConfirmation(session: SessionData): boolean {
  return session.backend_type !== undefined && session.backend_type !== "" && session.backend_type !== "local";
}

export { isOffBoxWorkspace };

/** The kinds this session may gain a tab of, as the DAEMON decided them.
 *
 *  This reads session.Capabilities.RefuseTabKind projected onto the snapshot
 *  (#3060). It replaces a TypeScript re-derivation from backend_type, which agreed
 *  with the daemon by coincidence and would have disagreed the moment a refusal
 *  lifted — nothing linked the two.
 *
 *  A daemon older than #3060 sends no tab_kinds. Falling back to the old
 *  backend_type rule there is deliberate and is the safe direction: it is exactly
 *  what that daemon enforces, so the affordances still match ITS answer. The
 *  fallback is confined to this one function. */
export function allowedTabKinds(s: SessionData): TabKindAllowance[] {
  if (s.tab_kinds && s.tab_kinds.length > 0) {
    return s.tab_kinds;
  }
  const legacyAllowed = !isOffBoxWorkspace(s);
  return LEGACY_TAB_KINDS.map((kind) => ({
    kind,
    allowed: legacyAllowed,
    reason: legacyAllowed ? undefined : `${tabRuntimeLabel(s)} sessions have a fixed tab list`,
  }));
}

/** The kinds a pre-#3060 daemon would have allowed as one group. Only used by the
 *  fallback above; the vocabulary otherwise comes from the daemon. */
const LEGACY_TAB_KINDS = ["shell", "process", "web", "vscode"];

/** Whether a session supports user tab management AT ALL — any creatable kind is
 *  allowed. Kept because several call sites ask that coarse question (does this
 *  session get a tab bar with controls), but it is now DERIVED from the daemon's
 *  per-kind answer rather than from the backend type.
 *
 *  A record with no backend_type is a pre-#1592 local session (the field is
 *  omitempty), so the fallback defaults to local — treating it as off-box would
 *  strip tab management from every legacy row. */
export function supportsTabManagement(s: SessionData): boolean {
  // Scoped to what the web can actually OFFER. A kind the daemon allows but this
  // UI has no menu entry for must not light up the control or the `t` shortcut,
  // or both lead to a create the per-kind check rejects (#3060).
  return NEW_TAB_MENU_KINDS.some((kind) => canCreateTabKind(s, kind));
}

/** Whether this session may gain a tab of one specific kind. */
export function canCreateTabKind(s: SessionData, kind: string): boolean {
  return allowedTabKinds(s).some((k) => k.kind === kind && k.allowed);
}

/** Whether the web may offer tab management for a session RIGHT NOW: its backend
 *  must support it AND it must not be archived. An archived session is inert — the
 *  daemon refuses both CreateTab (since #1196) and CloseTab (#1809 follow-up) on
 *  one — so offering mutable + / × controls there can only produce a guaranteed-to-fail call, and
 *  the × specifically would try to strip the web-tab URL that archive preserved for
 *  the restore. Every site that offers or fires a tab mutation reads THIS, not
 *  supportsTabManagement, so the affordances and the daemon's answer can't drift. */
export function canManageTabs(s: SessionData): boolean {
  return supportsTabManagement(s) && !isArchived(s);
}

/** The kinds the new-tab menu can offer, and their labels. One list so the menu
 *  and the tab-bar signature cannot disagree about which kinds are on offer —
 *  a signature that omitted one left the menu stale when that kind's verdict
 *  changed (#3060). */
const NEW_TAB_MENU_ITEMS: [string, NewTabKind][] = [
  ["Terminal", "shell"],
  ["VS Code", "vscode"],
];
const NEW_TAB_MENU_KINDS: NewTabKind[] = NEW_TAB_MENU_ITEMS.map(([, kind]) => kind);

/** Whether the web may RENAME or REORDER this session's tabs.
 *
 *  A third question, and it has a third answer. The daemon's tabMutationTarget
 *  gates roster mutation on Capabilities.TabManagement, which is not the same as
 *  "may create this kind" or "may close a tab" — so as soon as a metadata-only kind
 *  becomes creatable off-box (#3062), reusing the create verdict here would enable
 *  a rename the daemon rejects. Falls back to the create answer only for a
 *  pre-#3060 daemon, where the two genuinely were one bit. */
export function canMutateTabRoster(s: SessionData): boolean {
  if (s.tab_roster_mutable !== undefined) {
    return s.tab_roster_mutable && !isArchived(s);
  }
  return canManageTabs(s);
}

/** Whether the web may offer to CLOSE a tab on this session.
 *
 *  This is the ROSTER verdict, not a looser one, and getting that wrong is worth
 *  recording: an earlier revision of this file claimed CloseTab had no backend gate
 *  because its own body checks only "is this the agent tab". It does not — it opens
 *  with `tabMutationTarget`, which refuses every backend whose
 *  Capabilities.TabManagement is false (daemon/manager_tabs_arrange.go). Reading
 *  the function and not the helper it delegates to produced a × the daemon rejects,
 *  which is the guaranteed-to-fail affordance this whole PR exists to prevent.
 *
 *  So closing a metadata tab on an off-box session is NOT fixable from the client:
 *  `af sessions tab-delete` goes through the same CloseTab and is refused too. That
 *  stranding is a daemon-side gap and belongs with #3062, which is the change that
 *  admits such a tab in the first place.
 *
 *  Kept as its own function rather than folded into canMutateTabRoster because the
 *  two answer different questions and will diverge when #3062 lands; today they
 *  agree because one gate serves both. */
export function canCloseTabs(s: SessionData): boolean {
  return canMutateTabRoster(s);
}

/** The kinds the header buttons and the t/T shortcuts may create right now. */
export function offeredNewTabKinds(s: SessionData): NewTabKind[] {
  if (tabCreationUnavailableReason(s) !== null) return [];
  return NEW_TAB_MENU_KINDS.filter((kind) => canCreateTabKind(s, kind));
}

/** A visible explanation for every state in which the tab bar cannot offer its
 *  new-tab control. Returning null means creation is available. This stays
 *  separate from canManageTabs because "archived" and "runtime-fixed" have
 *  different next steps and must not collapse into one missing affordance.
 *
 *  There is no tab-COUNT state here any more (#3023). The nine-tab refusal
 *  mirrored session/tab.go's cap, which existed only to keep every tab reachable
 *  from the 1-9 number keys — the keyboard limiting the data. Both are gone; how
 *  to reach the twelfth tab is navigation (#3021), not a reason to refuse to
 *  create it. */
export function tabCreationUnavailableReason(s: SessionData): string | null {
  // The daemon's own reason wins over anything derived here. It names the
  // requirement that is actually unmet — which a client cannot know — and it is why
  // the projection carries prose at all (#3060).
  const projected = s.tab_kinds;
  if (projected && projected.length > 0 && !isArchived(s)) {
    // MENU-supported kinds, not "any kind". The control this reason gates offers
    // only Terminal and VS Code, so a session allowing solely `web` would render
    // the control over an empty menu and consume the `t` shortcut for a create
    // that is then silently rejected (#3060).
    if (NEW_TAB_MENU_KINDS.some((kind) => canCreateTabKind(s, kind))) {
      return null;
    }
    const explained = projected.find((k) => k.reason);
    if (explained?.reason) {
      return explained.reason;
    }
  }
  const supported = supportsTabManagement(s);
  if (isArchived(s)) {
    if (!supported) {
      return `Archived · ${tabRuntimeLabel(s)} sessions have a fixed tab list`;
    }
    return "Restore this session to create tabs";
  }
  if (!supported) {
    return `${tabRuntimeLabel(s)} sessions have a fixed tab list`;
  }
  return null;
}

function tabRuntimeLabel(s: SessionData): string {
  switch (s.backend_type) {
    case "docker":
      return "Docker";
    case "ssh":
      return "SSH";
    default:
      return "Remote";
  }
}

/** The selected session's tabs, always non-empty: a pre-#930 record with no tabs
 *  is shown as a single implicit agent tab so the bar (and index math) never sees
 *  an empty list. */
export function sessionTabs(s: SessionData): NonNullable<SessionData["tabs"]> {
  if (s.tabs && s.tabs.length > 0) {
    return s.tabs;
  }
  return [{ name: "agent", kind: 0 }];
}

/** The STABLE IDENTITY for a tab (#1738): the daemon-minted, never-reused tab id
 *  (session.TabData.ID). It is what a stream (?tab_id=) and a DnD/pane binding
 *  address the tab by, so a reorder/close can't misroute — the drop resolves this
 *  id to the tab's CURRENT ordinal instead of trusting the drag-time position. Falls
 *  back to the legacy kind:name for a record written before #1738 (no id): still a
 *  per-tab string, just not collision-proof against a close+recreate of the same
 *  name — the exact residual #1738 closes once every record carries an id. */
export function tabIdentity(tab: { id?: string; name: string; kind: number }): string {
  return tab.id && tab.id !== "" ? tab.id : `${tab.kind}:${tab.name}`;
}

/** The REAL daemon tab id, or "" when the tab has none (#1779).
 *
 *  This is deliberately NOT tabIdentity. The two answer different questions and
 *  conflating them is a bug in both directions:
 *
 *  - tabIdentity answers "is this the same tab as before?" for LOCAL bookkeeping
 *    (reconcile, mid-drag change detection). It must always return something, so
 *    it synthesizes a `kind:name` fallback for an id-less tab.
 *  - tabRealId answers "what id may I hand to the DAEMON?" — and a synthesized
 *    `1:shell` is not an answer. The daemon 404s an unknown non-empty ?tab_id=,
 *    so passing a fallback breaks a legacy tab that would otherwise attach fine by
 *    ordinal. "" is the honest "no id" that makes callers fall back to ?tab=.
 *
 *  Anything crossing the wire, or claiming an identity is collision-proof, uses
 *  this; the fallback is only ever a local hint. */
export function tabRealId(tab: { id?: string }): string {
  return tab.id && tab.id !== "" ? tab.id : "";
}

/**
 * The rail's session order, mirroring the TUI sidebar (ui/sidebar_model.go): live
 * sessions first ordered oldest-created first, the archived group last ordered
 * newest-created first (#1605) — see compareSessionsForRail. Exported so keyboard
 * navigation (index.ts) walks the SAME order the DOM shows.
 */
export function orderedSessions(sessions: SessionData[]): SessionData[] {
  return [...sessions].sort(compareSessionsForRail);
}

/** The exact rows the rail renders after project scope, order, and status filtering.
 *  Both the rail itself and the selected-session action fallback consume this one
 *  derivation: if either grows a new display rule, they cannot disagree about whether
 *  the selected row has a visible management surface (#2188). */
function visibleRailSessions(state: AppState): SessionData[] {
  const scoped = scopeToProject(state.sessions, state.selectedProject);
  return filterSessions(orderedSessions(scoped), state.statusFilter);
}

/** The rail rows as drawn (#8899): visibleRailSessions nested by shown_under,
 *  rows under a folded row left out. Keyboard navigation walks the same rows. */
export function railTree(state: AppState): TreeRow[] {
  return sessionTree(visibleRailSessions(state), {
    open: new Set(state.treeOpen ?? []),
    folded: new Set(heldFolds(state.treeFolded, state.selectedId)),
    selectedId: state.selectedId,
    revealAll: FILTER_KINDS.some((k) => k !== "archived" && state.statusFilter?.[k] === false),
  });
}

/** Renders the paste-token login view, replacing the root's contents. */
const loginDrafts = new WeakMap<HTMLElement, string>();
export function renderLogin(root: HTMLElement, state: AppState, actions: Actions): void {
  // A redraw while the paste form is on screen keeps what is in it: the text, the
  // focus and the caret (#8958). Only a form that is not on screen falls back to
  // the stored draft, and only under the conditions below, so a log out or a
  // refused token (both arrive from a screen with no paste form) still gets an
  // empty box.
  const live = root.querySelector<HTMLInputElement>("#af-token");
  const draft = live ? live.value
    : state.loginError || state.connecting || state.loginCondition ? loginDrafts.get(root) ?? "" : "";
  const focused = live !== null && document.activeElement === live;
  const caret = focused ? { start: live.selectionStart, end: live.selectionEnd, dir: live.selectionDirection } : null;
  loginDrafts.set(root, draft);
  root.replaceChildren(loginView(state, actions));
  const input = root.querySelector<HTMLInputElement>("#af-token");
  if (!input) return;
  input.value = draft;
  if (caret && !input.disabled) {
    input.focus();
    if (caret.start !== null && caret.end !== null) input.setSelectionRange(caret.start, caret.end, caret.dir ?? undefined);
  }
}

/** Forgets the in-memory login draft for `root` so an auth-driven return to the
 *  login view (a resync 401, a token rejection) does not pre-fill the paste form
 *  with a credential the daemon just rejected. The draft WeakMap is module-private
 *  and never cleared by renderLogin itself, so disconnect() must call this on an
 *  auth rejection; the manual-Disconnect path leaves the draft alone because its
 *  falsy renderLogin guard already resolves `draft` to "". */
export function clearLoginDraft(root: HTMLElement): void {
  loginDrafts.set(root, "");
}

export function loginView(state: AppState, actions: Actions): HTMLElement {
  if (state.loginCondition === "unavailable") {
    const screen = recoveryScreen({ condition: "Cannot reach the daemon", failed: true,
      detail: state.loginError ?? "Check the daemon address, then retry.", action: state.connecting ? "Connecting…" : "Retry",
      run: () => actions.retryConnection?.(), });
    screen.classList.add("af-recovery-login");
    return screen;
  }
  // While the initial auth probe (or a silent token resume) is in flight, show a
  // neutral placeholder rather than flashing a paste-token field a tokenless daemon
  // may not need (#1696). An error always wins over the placeholder so a failed
  // probe/paste is surfaced.
  if (state.connecting && !state.loginError) {
    return connectingView();
  }
  // The daemon told us this client needs no token (loopback, or require_token=false,
  // #1696): skip the paste form entirely and offer a single tokenless Connect. The
  // empty-string token is the "no credential" sentinel the API layer understands.
  if (!state.authRequired) {
    return noAuthLoginView(state, actions);
  }
  const input = h("input", {
    type: "password",
    id: "af-token",
    placeholder: "Paste your daemon token",
    autocomplete: "off",
    disabled: state.connecting,
  });
  input.setAttribute("aria-label", "Daemon bearer token");

  const button = h(
    "button",
    { type: "submit", class: "af-primary", disabled: state.connecting },
    state.connecting ? "Connecting…" : "Connect",
  );

  const form = h(
    "form",
    { class: "af-login-form" },
    h("label", { class: "af-field-label", htmlFor: "af-token" }, "Daemon token"),
    input,
    button,
  );
  form.addEventListener("submit", (e) => {
    e.preventDefault();
    const token = input.value.trim();
    if (token !== "") {
      actions.connect(token);
    }
  });

  const children: (Node | string)[] = [
    h("h1", { class: state.loginCondition === "expired" ? "af-recovery-title af-recovery-failed" : "af-recovery-title" }, state.loginCondition === "expired" ? "Login expired" : "Sign in"),
    h(
      "p",
      { class: "af-subtitle" },
      "Paste the daemon token from ",
      h("code", {}, "af token show"),
      " on the host.",
    ),
    // Say that the token is kept, and where the off switch is. Persisting a
    // full-access credential in the browser is the user's call to make knowingly —
    // silently writing it to disk is the thing not to do.
    h("p", { class: "af-subtitle af-login-note" }, "Saved here until you log out."),
    form,
  ];
  if (state.loginError) {
    children.push(h("p", { class: "af-error", role: "alert" }, state.loginError));
  }

  return scopeRecovery(h("main", { class: "af-login af-recovery af-recovery-login" }, ...children));
}

/** The neutral "connecting" placeholder shown while the initial auth probe or a
 *  token resume is in flight (#1696), so no paste-token field flashes before we know
 *  whether this client even needs one. */
function connectingView(): HTMLElement {
  return scopeRecovery(h("main", { class: "af-login af-recovery af-recovery-login" },
    h("h1", { class: "af-recovery-title" }, "Connecting…")));
}

/** The tokenless login view (#1696): the daemon exempts this client, so there is no
 *  token to paste — just a Connect button that dials in with the empty-token
 *  sentinel. Normally auto-connected on load; this view is what a user sees only if
 *  they explicitly Disconnect on such a daemon.
 *
 *  Defense in depth against a stale `authRequired: false`: if a 401 reaches this
 *  view (`loginCondition === "expired"` — the daemon started requiring a token after
 *  the tokenless probe), degrade into a paste-token form instead of the
 *  self-contradictory "No token needed." screen that re-issues the just-rejected
 *  empty-token request. The primary fix flips `authRequired` in connect()'s catch so
 *  the paste form is reached directly, but this keeps the screen coherent regardless
 *  of how the staleness arose. */
export function noAuthLoginView(state: AppState, actions: Actions): HTMLElement {
  if (state.loginCondition === "expired") {
    return expiredTokenlessView(state, actions);
  }
  const button = h(
    "button",
    { type: "submit", class: "af-primary", disabled: state.connecting },
    state.connecting ? "Connecting…" : "Connect",
  );
  const form = h("form", { class: "af-login-form" }, button);
  form.addEventListener("submit", (e) => {
    e.preventDefault();
    actions.connect("");
  });

  const children: (Node | string)[] = [
    h("h1", { class: "af-title" }, "Agent Factory"),
    h(
      "p",
      { class: "af-subtitle" },
      "No token needed.",
    ),
    form,
  ];
  if (state.loginError) {
    children.push(h("p", { class: "af-error", role: "alert" }, state.loginError));
  }

  return scopeRecovery(h("main", { class: "af-login af-recovery af-recovery-login" }, ...children));
}

/** The degraded form `noAuthLoginView` falls back to when a 401 reached the tokenless
 *  branch (`loginCondition === "expired"`): the daemon now requires a token this
 *  client has none of, so surface a paste field instead of the empty-token Connect.
 *  Mirrors loginView's paste-form branch (title degrades to "Login expired"). */
function expiredTokenlessView(state: AppState, actions: Actions): HTMLElement {
  const input = h("input", {
    type: "password",
    id: "af-token",
    placeholder: "Paste your daemon token",
    autocomplete: "off",
    disabled: state.connecting,
  });
  input.setAttribute("aria-label", "Daemon bearer token");
  const button = h(
    "button",
    { type: "submit", class: "af-primary", disabled: state.connecting },
    state.connecting ? "Connecting…" : "Connect",
  );
  const form = h(
    "form",
    { class: "af-login-form" },
    h("label", { class: "af-field-label", htmlFor: "af-token" }, "Daemon token"),
    input,
    button,
  );
  form.addEventListener("submit", (e) => {
    e.preventDefault();
    const token = input.value.trim();
    if (token !== "") {
      actions.connect(token);
    }
  });

  const children: (Node | string)[] = [
    h("h1", { class: "af-recovery-title af-recovery-failed" }, "Login expired"),
    h(
      "p",
      { class: "af-subtitle" },
      "Paste the daemon token from ",
      h("code", {}, "af token show"),
      " on the host.",
    ),
    form,
  ];
  if (state.loginError) {
    children.push(h("p", { class: "af-error", role: "alert" }, state.loginError));
  }

  return scopeRecovery(h("main", { class: "af-login af-recovery af-recovery-login" }, ...children));
}

/**
 * The authed-app DOM, built once and patched in place. index.ts constructs one of
 * these when the login succeeds, appends `.el` to #app, and calls update(state) on
 * every store change. The terminal host node it is handed lives permanently in the
 * pane and is only reparented when the selected session changes — so live events
 * that rebuild the rail never disturb the focused terminal.
 */
/** The "Keys" appbar button (#8270): the pointer path into the `?` keys overlay.
 *  It is desktop-only — on a phone the keybar is the input surface and there is
 *  no `?` to press — so `hidden` tracks the appbar's phone breakpoint. `hidden`
 *  is what appbarControls' emptiness check (hasContent) reads, which keeps the ⋯
 *  disclosure empty and its trigger away at phone widths, rather than stranding
 *  a menu whose only item is an invisible button. The caller constructs this
 *  before appbarControls registers its own listener on the same query, so a
 *  breakpoint flip updates the flag before the disclosure re-checks content. */
export function keysOpenButton(phone: MediaQueryList, onPress: () => void) {
  // The glyph is the binding itself — a `?` keycap, not an .af-icon: the #3681
  // icon audit pins every .af-icon outside the rail/filter containers.
  const el = h("button", { type: "button", class: "af-keys-open" }, h("kbd", { class: "af-keys-kbd" }, "?"), "Keys");
  el.title = "Keyboard shortcuts (?)";
  el.setAttribute("aria-label", "Keyboard shortcuts");
  el.addEventListener("click", onPress);
  const syncHidden = () => { el.hidden = phone.matches; };
  phone.addEventListener("change", syncHidden);
  syncHidden();
  return { el, dispose: () => phone.removeEventListener("change", syncHidden) };
}

export class AppShell {
  readonly el: HTMLElement;
  private readonly railCount: HTMLElement;
  private readonly railList: HTMLElement;
  private readonly main: HTMLElement;
  // A transient toast for failed tab ops (create/close), shown/hidden by `tabError`.
  private readonly toast: HTMLElement;

  // The top-level view switcher (#1592 Phase 5 PR8): the appbar tabs (by view) and
  // the three body surfaces they toggle between. The sessions body (rail+terminal)
  // stays mounted while another view shows — hidden, not destroyed — so switching
  // views never tears down the focused terminal or its scrollback.
  private readonly viewTabs: Map<View, HTMLElement>;
  private readonly phone = phoneMedia();
  private readonly header: HTMLElement;
  private readonly viewNav: HTMLElement;
  private sessionFirst: ReturnType<typeof sessionFirstComposition> | null = null;
  private terminalSelected = false;
  // The disclosure context from the previous state update. Derived composition
  // and focused kind are both too coarse: switching between same-kind panes must
  // still invalidate carried actions, while viewport-only recomposition must not.
  private sessionComposition: {
    view: View;
    selectedId: string | null;
    focusedTab: string | null;
    focusedTabSynth: string | null;
    focusedKind: number | null;
  } | null = null;
  private phoneSyncQueued = false;
  private readonly schedulePhoneSync = (): void => {
    if (this.phoneSyncQueued) return;
    this.phoneSyncQueued = true;
    queueMicrotask(() => {
      this.phoneSyncQueued = false;
      this.syncPhone();
    });
  };
  private syncPhone(): void {
    const active = this.phone.matches && this.terminalSelected === true;
    if (this.el.classList.contains("af-session-first") === active) return;
    const focus = document.activeElement as HTMLElement | null;
    const sessionActionsOpen = this.terminalChrome?.menu.trigger.getAttribute("aria-expanded") === "true";
    this.appControls.close();
    this.terminalChrome?.menu.close();
    this.closeProjectMenu();
    this.sessionFirst?.setActive(active);
    this.el.classList.toggle("af-session-first", active);
    if (sessionActionsOpen) this.terminalChrome?.menu.open();
    if (focus && focus !== document.activeElement) {
      if (focus.getClientRects().length) focus.focus();
      else this.appControls.trigger.focus();
    }
    this.actions.layoutChanged();
  }
  private readonly appControls: ReturnType<typeof appbarControls>;
  private readonly keysButton: ReturnType<typeof keysOpenButton>;
  private readonly sessionsBody: HTMLElement;
  private readonly tasksPane: TasksPane;
  /** The Configuration view, a lazy chunk loaded on first show (#8901). */
  private readonly configPane: ConfigSlot;
  private lastView: View | null = null;
  private lastTasks: TaskData[] | null = null;
  private lastTasksError: string | undefined;
  private lastTasksProject: string | null = null;

  // The top-right project switcher (redesign PR2): a button showing the current
  // project + a dropdown menu listing every project with its per-project counts, the
  // single place project context changes. Managed imperatively (open/close, outside-
  // click dismiss) like the modals — its open state is UI ephemera, not store state.
  private readonly projectSwitchWrap: HTMLElement;
  private readonly projectSwitchBtn: HTMLButtonElement;
  private readonly projectSwitchName: HTMLElement;
  private readonly projectMenu: HTMLElement;
  private projectMenuOpen = false;
  // The phone drawer's project name (#8900): a second button onto the SAME menu.
  // Opened from there, the menu moves under the drawer's heading; closing it
  // puts it back in the switcher, so there is only ever one list.
  private readonly railProjectBtn: HTMLButtonElement;
  private readonly railProjectName: HTMLElement;
  private readonly railProjectSlot: HTMLElement;
  // Change-detection for the switcher label + menu: rebuilt only when the session set,
  // the task set, or the selected project changes (the counts + the current-item
  // highlight; the task set can add/drop a task-only project).
  private lastProjectSessions: SessionData[] | null = null;
  private lastProjectTasks: TaskData[] | null = null;
  private lastRegisteredProjects: RegisteredProject[] | null = null;
  private lastSelectedProject: string | null = null;

  // The rail's status filter control (feat: hide archived by default): a rail-head
  // button + a checkbox menu, one row per session state. Same imperative treatment as
  // the project switcher above — its open state is UI ephemera, not store state, and
  // the checked set lives in the store (AppState.statusFilter).
  private readonly filterWrap: HTMLElement;
  private readonly filterBtn: HTMLButtonElement;
  private readonly filterMenu: HTMLElement;
  private readonly filterDot: HTMLElement;
  private filterMenuOpen = false;
  private lastStatusFilter: StatusFilter | null = null;
  // The tree's fold state (#8899): a fold gesture changes only these, so the
  // rail must repaint on them too (#8906).
  private lastTreeOpen: AppState["treeOpen"] | null = null;
  private lastTreeFolded: AppState["treeFolded"] | null = null;
  // Which list the rail last rendered, so a rebuild driven by status churn keeps the
  // reader's place while a project/filter change still starts at the top (#2933).
  private lastRailToken: string | null = null;

  // Header text nodes for the selected pane, (re)created per selection.
  private headTitle: HTMLElement | null = null;
  private terminalChrome: ReturnType<typeof terminalChrome> | null = null;
  // The full bounded archive-loss notice for the selected session. It stays
  // mounted above the terminal and is patched on every same-selection snapshot,
  // so automatic Lost recovery cannot turn it into a one-shot toast.
  private archiveWarning: HTMLElement | null = null;
  // The selected visible rail row's archive/restore control and daemon-owned verb it
  // currently shows (#1932, #2186, #2234). Every actionable row owns controls now
  // (#2223), but a session can flip archive⇄restore WITHOUT a selection change, so
  // patchMainHead still needs this reference to swap the selected control in place.
  // null when the selected row is not visible/actionable in the rail.
  private lifecycleBtn: HTMLElement | null = null;
  private lifecycleAction: LifecycleAction | null = null;
  // A selected session deliberately survives a status-filter change so its terminal
  // keeps streaming. When that hides its rail row, this stable pane-header container
  // becomes the one visible management surface (#2188). Its children use the same
  // capability-narrowed builder as the rail; only their presentation differs.
  private headActions: HTMLElement | null = null;
  private headActionSig = "";
  // The usage-limit Retry button and whether it is currently shown (#1934). Same
  // treatment, and for the same reason, as lifecycleBtn above: a session hits the
  // limit wall — or is resumed off it — WITHOUT a selection change, which is the
  // only thing that rebuilds the header, so patchMainHead toggles it in place.
  private attentionChip: ReturnType<typeof terminalChrome>["attention"] | null = null;
  // The selected session's `af ask` cards (#8448), between the header and the
  // terminal; the cards load lazily the first time a question is on screen.
  private readonly questionPanel = new QuestionSlot({
    answer: (entry, input) => this.actions.answerQuestion?.(entry, input) ?? Promise.resolve("This client cannot answer questions."),
  });
  // The selected session's answered history behind the top bar's button
  // (#8793), and the signature of what its open list last showed.
  private answeredHistory: AnsweredHistory | null = null;
  // The selected session's project root, which the mail list reads (#8235).
  private mailRepo = "";
  private answeredSig = "";
  // The selected session's open question ids at the last patch, null until
  // its first patch: a question not among them is one that just arrived.
  private openQuestionIds: Set<string> | null = null;
  private retryBtn: HTMLElement | null = null;
  private retryKind: RetryActionPresentation["kind"] | null = null;
  // The "Mark delivered" button and whether it is currently shown (#4429). Same
  // in-place treatment as retryBtn: a verdict becomes confirmable — or settles —
  // on a session.updated event with no selection change to rebuild the header.
  private deliverBtn: HTMLElement | null = null;
  private deliverVisible = false;
  // The Handoff button and whether it is currently shown (#2013). Same in-place
  // treatment as retryBtn: a session becomes (or stops being) handoff-capable —
  // e.g. it goes Ready, or is archived from another client — WITHOUT a selection
  // change, so patchMainHead toggles it rather than deciding once at build time.
  private handoffBtn: HTMLElement | null = null;
  private handoffVisible = false;
  private proposalBtn: HTMLElement | null = null;
  private proposalVisible = false;
  // The tab bar for the selected session, (re)created per selection and patched in
  // place when the tab list or active tab changes (#1592 Phase 5 PR7). null when
  // nothing is selected (the empty state has no tabs).
  private tabBar: HTMLElement | null = null;
  // Watches the strip's box so the overflow cue (#6408) resyncs on a resize that
  // changes clientWidth without touching scrollLeft — a viewport change, a pane
  // split, or the phone composition reparenting the bar into the controls panel.
  private tabOverflowRO: ResizeObserver | null = null;
  // The tab identities (kind:name) drawn in the bar at its last render, stamped into a
  // dragged tab's payload by the delegated dragstart so a drop can detect a mid-drag
  // tab-set change and cancel (see split.ts). Kept live by renderTabBar.
  private currentTabIds: string[] = [];
  // The REAL daemon tab ids drawn in the bar at its last render ("" for a tab with
  // none), parallel to currentTabIds. Separate because only a real id may be
  // treated as a stable identity by a drop (#1779) — see tabRealId.
  private currentTabRealIds: string[] = [];
  // A signature of everything the bar DRAWS (see tabBarSig): the bar is rebuilt only
  // when this changes, so an unrelated status snapshot never churns its DOM (#1737).
  private lastTabBarSig = "";
  /** The (session, active tab) whose strip position was last revealed (#6420). */
  private lastRevealedActive: string | null = null;
  // The insertion indicator for a reorder drag over the bar (#1813): a thin accent
  // rule drawn in the gap a drop would land in. It lives INSIDE the bar (which CSS
  // makes its containing block) and is re-appended after every rebuild, since
  // renderTabBar replaceChildren()es the bar's contents.
  private tabInsert: HTMLElement | null = null;
  // The tab index an in-flight drag from THIS bar started at, captured at dragstart
  // (#1813). dragover cannot read the payload — the dataTransfer is in protected
  // mode until the drop — so this is the only way the bar can know, WHILE the drag is
  // over it, whether the grabbed tab is the pinned agent tab and must refuse to
  // reorder. null when no tab drag from this bar is in flight (including a foreign
  // drag carrying the same MIME, which then falls through to the drop's own checks).
  private dragFromIndex: number | null = null;

  // Last-applied state, for cheap change detection between updates.
  private pendingRestores?: ReadonlySet<string>;
  private lastSessions: SessionData[] | null = null;
  private lastSelectedId: string | null = null;
  private lastLive: EventStreamStatus | null = null;
  /** The "Reconnecting…" chip in the session header and its rail twin (#6430). */
  private readonly connNotice: HTMLElement;
  private readonly connRetry: HTMLElement;
  private readonly railConn: HTMLElement;
  private connState: AppState | null = null;
  private connDownSince: number | null = null;
  private connTimer: number | null = null;
  private lastKb: KeyboardFocus | null = null;
  private lastError: string | null = null;
  // The last value written to document.title, so an unrelated update doesn't
  // reassign it (see syncDocumentTitle).
  private lastDocTitle: string | null = null;
  // Whether the main pane has been rendered at least once. The constructor leaves it
  // an empty <section>, so the FIRST update must render it even when nothing is
  // selected (selectedId is null before AND after that first update, so the
  // selection-changed guard alone wouldn't fire) — otherwise the pane is blank on
  // load until a select-then-deselect. (#1592 Phase 5 PR9)
  private lastEmptyKey = "";
  private mainRendered = false;
  private readonly idleAgeTimer: number;

  // Drawer state is local UI ephemera; closing it restores session-first chrome.
  private readonly navToggle: HTMLButtonElement;
  /** Count pill on the drawer toggle, and the words line in the drawer (#6405). */
  private readonly navBadge: HTMLElement;
  private readonly railAttention: HTMLElement;
  private readonly navScrim: HTMLElement;
  private navOpen = false;

  constructor(
    private readonly actions: Actions,
    private readonly termHost: HTMLElement,
    private readonly modalHost: HTMLElement,
    /** The "Install app" affordance's root, mounted into the appbar (feat: PWA).
     *  Owned by index.ts rather than built here — it must outlive the shell, which is
     *  rebuilt on every logout/login. Optional so a caller that does not care about
     *  install (a harness) can leave it out. */
    private readonly installEl?: HTMLElement,
    /** The notifications control (#8796), owned by index.ts for the same
     *  reason; its row is in the Configuration view (#8901). */
    private readonly notifications?: NotifyHandle,
  ) {
    // The view switcher: one tab per top-level view, left-to-right in the [ / ] cycle
    // order (nav.ts VIEWS), the active one highlighted in update(). A click routes
    // through actions.switchView, exactly like the keyboard path.
    const { el: viewNav, tabs } = viewNavigation((view) => this.switchView(view));
    this.viewTabs = tabs;
    this.viewNav = viewNav;

    // The project switcher (redesign PR2): a button showing the current project and a
    // dropdown listing every project with counts. `margin-left:auto` (the wrap) pushes
    // it — and everything after it — to the right of the segmented view nav.
    this.projectSwitchName = h("span", { class: "af-project-switch-name" }, "—");
    const switchGlyph = icon("folder-git", "af-project-glyph");
    const switchCaret = icon("chevron-down", "af-project-caret");
    this.projectSwitchBtn = h(
      "button",
      { type: "button", class: "af-project-switch" },
      switchGlyph,
      this.projectSwitchName,
      switchCaret,
    );
    this.projectSwitchBtn.setAttribute("aria-haspopup", "listbox");
    this.projectSwitchBtn.setAttribute("aria-expanded", "false");
    this.projectSwitchBtn.setAttribute("aria-label", "Switch project");
    this.projectSwitchBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      // Switch project stops propagation, so the panel's delegated dismissal
      // never sees the activation; dismiss (not close) retires a carried
      // Session actions disclosure like every other panel action.
      this.appControls.dismiss();
      this.toggleProjectMenu();
    });
    this.projectMenu = h("div", { class: "af-project-menu" });
    this.projectMenu.setAttribute("role", "listbox");
    this.projectMenu.setAttribute("aria-label", "Switch project");
    this.projectMenu.hidden = true;
    this.projectSwitchWrap = h("div", { class: "af-project-switch-wrap" }, this.projectSwitchBtn, this.projectMenu);
    this.railProjectName = h("span", { class: "af-rail-project-name" }, "—");
    this.railProjectBtn = h(
      "button",
      { type: "button", class: "af-rail-project" },
      this.railProjectName,
      icon("chevron-down", "af-project-caret"),
    );
    this.railProjectBtn.setAttribute("aria-haspopup", "listbox");
    this.railProjectBtn.setAttribute("aria-expanded", "false");
    this.railProjectBtn.setAttribute("aria-label", "Switch project");
    this.railProjectBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      if (this.projectMenuOpen && this.railProjectSlot.contains(this.projectMenu)) this.closeProjectMenu();
      else this.openProjectMenu(true);
    });
    this.railProjectSlot = h("div", { class: "af-rail-project-slot" });
    // Leaving the phone layout hides the drawer's button, so a list it opened
    // closes and goes home (a session-first flip does this too, but the phone
    // list view has none).
    this.phone.addEventListener("change", () => this.closeRailProjectMenuOffPhone());
    // The drawer's button is a sibling of its slot, not inside it, so it gets
    // the handler too: Escape right after opening from the keyboard closes.
    for (const [wrap, btn] of [[this.projectSwitchWrap, this.projectSwitchBtn], [this.railProjectSlot, this.railProjectBtn], [this.railProjectBtn, this.railProjectBtn]] as [HTMLElement, HTMLElement][]) {
      wrap.addEventListener("keydown", (e) => {
        if (e.key !== "Escape" || !this.projectMenuOpen) return;
        e.preventDefault();
        e.stopPropagation();
        this.closeProjectMenu();
        btn.focus();
      });
    }
    // Dismiss the menu on any click outside the switcher (a click on the button or a
    // menu item is handled by their own listeners, which stopPropagation / close).
    document.addEventListener("click", (e) => {
      const t = e.target as Node;
      if (this.projectMenuOpen && !this.projectSwitchWrap.contains(t) && !this.railProjectSlot.contains(t) && !this.railProjectBtn.contains(t)) {
        this.closeProjectMenu();
      }
    });

    // The drawer toggle shares the compact session row at phone widths.
    this.navToggle = h("button", { type: "button", class: "af-nav-toggle" }, icon("menu"));
    this.navToggle.setAttribute("aria-label", "Toggle sessions");
    this.navToggle.setAttribute("aria-controls", "af-rail");
    this.navToggle.setAttribute("aria-expanded", "false");
    this.navToggle.addEventListener("click", () => this.toggleNav());
    this.navBadge = h("span", { class: "af-nav-badge" });
    this.navBadge.setAttribute("aria-hidden", "true");
    this.navBadge.hidden = true;
    this.navToggle.append(this.navBadge);

    // The Keys button (#8270): the mouse-side discovery path into the `?` keys
    // overlay — a GUI never shows its keyboard model. Desktop-only: on a phone
    // the keybar is the input surface, so keysOpenButton hides it at the appbar's
    // breakpoint and the ⋯ disclosure stays empty there. Constructed before
    // appControls so its breakpoint listener is registered first.
    this.keysButton = keysOpenButton(this.phone, () => {
      this.appControls.dismiss();
      this.actions.openKeys();
    });

    // Share one MediaQueryList so app-controls closes its old layout before
    // syncPhone reparents the session controls.
    this.appControls = appbarControls([
      ...(this.installEl ? [this.installEl] : []),
      this.keysButton.el,
    ], this.phone, () => {}, () => {
      // The phone disclosure owns the carried session actions. A user dismissal
      // retires that state, unlike layout-driven programmatic closes.
      const panel = this.terminalChrome?.menu.panel;
      if (panel && this.appControls.panel.contains(panel)) this.terminalChrome?.menu.dismiss();
    }, () => this.projectSwitchBtn);
    this.appControls.trigger.addEventListener("click", () => this.closeProjectMenu());

    const header = h(
      "header",
      { class: "af-appbar" },
      this.navToggle,
      h("span", { class: "af-brand" }, "Agent Factory"),
      viewNav,
      this.projectSwitchWrap,
      this.appControls.el,
    );

    this.header = header;
    // Run after every owner-specific media listener. That guarantees the app-controls
    // disclosure has finished its own close/reflow before an open picker is restored.
    this.phone.addEventListener("change", this.schedulePhoneSync);
    // Nested controls stop propagation so opening them does not dismiss their owner.
    // Other panel actions that reach this boundary are user dismissals.
    this.appControls.panel.addEventListener("click", event => {
      const target = (event.target as HTMLElement).closest("button, a");
      if (this.el.classList.contains("af-session-first") && target &&
        !target.closest(".af-viewnav")) this.appControls.dismiss();
    });

    this.railCount = h("span", { class: "af-rail-count" }, "0");
    const newBtn = h(
      "button",
      { type: "button", class: "af-rail-new", title: "New session" },
      icon("plus"),
      "New",
    );
    newBtn.addEventListener("click", () => this.runRailExit(() => this.actions.newSession()));

    // The status filter (feat: hide archived by default). A small funnel mark rather
    // than a word, so the rail head still fits the count + New at 18rem; the dot beside
    // it lights only when the filter is NARROWED from the default, so the normal state
    // (archived hidden) never nags. The shared icon helper keeps the funnel aligned
    // with every other control and currentColor preserves every button state.
    const filterGlyph = icon("funnel", "af-rail-filter-glyph");
    this.filterDot = h("span", { class: "af-rail-filter-dot" });
    this.filterDot.setAttribute("aria-hidden", "true");
    this.filterBtn = h("button", { type: "button", class: "af-rail-filter" }, filterGlyph, this.filterDot);
    this.filterBtn.setAttribute("aria-haspopup", "true");
    this.filterBtn.setAttribute("aria-expanded", "false");
    this.filterBtn.setAttribute("aria-label", "Filter sessions");
    this.filterBtn.setAttribute("title", "Filter sessions");
    this.filterBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      this.toggleFilterMenu();
    });
    this.filterMenu = h("div", { class: "af-filter-menu" });
    this.filterMenu.setAttribute("role", "group");
    this.filterMenu.setAttribute("aria-label", "Filter sessions");
    this.filterMenu.hidden = true;
    this.filterWrap = h("div", { class: "af-rail-filter-wrap" }, this.filterBtn, this.filterMenu);
    // Escape closes the menu and hands focus back to its button, the same disclosure
    // model components.ts gives the app controls. stopPropagation keeps the key from
    // also reaching a terminal (index.ts forwards Escape to the agent).
    this.filterWrap.addEventListener("keydown", (e) => {
      if (e.key !== "Escape" || !this.filterMenuOpen) return;
      e.preventDefault();
      e.stopPropagation();
      this.closeFilterMenu();
      this.filterBtn.focus();
    });
    // Dismiss on any click outside (the button + the checkboxes stopPropagation), so
    // the menu stays open across several toggles — the common act is narrowing to a
    // couple of states, not one click.
    document.addEventListener("click", (e) => {
      if (this.filterMenuOpen && !this.filterWrap.contains(e.target as Node)) {
        this.closeFilterMenu();
      }
    });

    const railHead = h(
      "div",
      { class: "af-rail-head" },
      h("span", { class: "af-rail-title" }, "Sessions"),
      this.railProjectBtn,
      this.railCount,
      h("div", { class: "af-rail-head-actions" }, this.filterWrap, newBtn),
    );
    this.connRetry = h("span", { class: "af-term-conn-retry" });
    this.connNotice = h("div", { class: "af-term-conn", role: "status" },
      icon("wifi-off", "af-term-conn-glyph"), h("span", { class: "af-term-conn-label" }, "Reconnecting…"), this.connRetry);
    this.connNotice.hidden = true;
    this.railConn = h("div", { class: "af-rail-conn", role: "status" });
    this.railConn.hidden = true;
    this.railAttention = h("div", { class: "af-rail-attention" });
    this.railAttention.setAttribute("role", "status");
    this.railAttention.hidden = true;
    this.railList = h("ul", { class: "af-rail-list" });
    this.railList.setAttribute("role", "listbox");
    this.railList.setAttribute("aria-label", "Sessions");
    const rail = h("nav", { class: "af-rail", id: "af-rail" }, railHead, this.railProjectSlot, this.railConn, this.railAttention, this.railList);

    this.main = h("section", { class: "af-main" });
    // The drawer scrim: a tap-to-dismiss layer over the terminal while the mobile rail
    // is open. CSS keeps it display:none except in the narrow-viewport drawer state.
    this.navScrim = h("div", { class: "af-nav-scrim" });
    this.navScrim.setAttribute("aria-hidden", "true");
    this.navScrim.addEventListener("click", () => this.setNav(false));
    this.sessionsBody = h("div", { class: "af-body" }, rail, this.main, this.navScrim);

    // The tasks view is a peer of the sessions body inside one viewport; update()
    // shows exactly one and hides the other by `state.view`. It owns its own subtree
    // (scoped to the selected project) so a task.* event patches only that pane.
    this.tasksPane = new TasksPane({
      retry: () => this.actions.retryTasks?.(),
      addProject: () => this.actions.addProject(),
      add: () => this.actions.addTask(),
      edit: (task: TaskData) => this.actions.editTask(task),
      toggle: (task: TaskData) => this.actions.toggleTask(task),
      trigger: (task: TaskData) => this.actions.triggerTask(task),
      remove: (task: TaskData) => this.actions.removeTask(task),
    });
    this.configPane = new ConfigSlot({
      save: (key: string, value: string) => this.actions.setConfigValue(key, value),
      openAssistant: () => this.actions.openConfigAssistant(),
      explain: (key: string) => this.actions.explainConfig(key),
      accounts: {
        register: (agent: string, name: string) => this.actions.registerAccount(agent, name),
        login: (agent: string, name: string) => this.actions.openAccountLogin(agent, name),
      },
      hosts: {
        check: (name: string) => this.actions.hostCheck(name),
        add: (draft: HostAddDraft) => this.actions.hostAdd(draft),
        remove: (name: string, clearDefault: boolean) => this.actions.hostRemove(name, clearDefault),
      },
      setTheme: (choice: ThemeChoice) => this.actions.setTheme(choice),
      disconnect: () => this.actions.disconnect(),
      notifications: this.notifications,
    });
    const viewport = h("div", { class: "af-viewport" }, this.sessionsBody, this.tasksPane.el, this.configPane.el);

    // A transient toast for failed tab ops: a fixed-position banner that fades in
    // only while `tabError` is set (index.ts clears it on a timer / selection change).
    this.toast = h("div", { class: "af-toast" });
    this.toast.setAttribute("role", "alert");
    // The modal host is a persistent overlay layer index.ts mounts modals into; it
    // sits above the app body and is empty except while a modal is open.
    this.el = h("main", { class: "af-app" }, header, viewport, this.toast, this.modalHost);
    // Local scopes keep daemon inline overrides out of migrated chrome until C.
    header.dataset.afTheme = currentMode();
    rail.dataset.afTheme = currentMode();
    this.navScrim.dataset.afTheme = currentMode();
    this.idleAgeTimer = window.setInterval(() => refreshIdleReasonAges(this.railList), 15_000);
  }

  /** Stop wall-clock-only rail work when logout replaces this shell. */
  dispose(): void {
    window.clearInterval(this.idleAgeTimer);
    // The reconnect countdown tick would otherwise outlive a shell that is dropped
    // mid-outage (logout, auth failure), retaining its DOM and last snapshot.
    if (this.connTimer !== null) window.clearInterval(this.connTimer);
    this.connTimer = null;
    this.connState = null;
    if (this.initialRailFrame !== null) window.cancelAnimationFrame(this.initialRailFrame);
    this.pendingInitialRail = null;
    this.terminalChrome?.dispose();
    this.phone.removeEventListener("change", this.schedulePhoneSync);
    this.sessionFirst?.setActive(false);
    this.keysButton.dispose();
    this.appControls.dispose();
    for (const menu of this.railMenus.values()) menu.dispose();
    applyProjectColor(this.el, null, themeSurfaces);
    applyProjectFavicon(null);
  }

  /** Points the browser tab at what is on screen, so a pinned/backgrounded tab and the
   *  history entry name the session and project rather than a static "Agent Factory".
   *  Assigns only on a real change (a rename, a selection, or a project switch). */
  private syncDocumentTitle(state: AppState): void {
    const title = documentTitle(state);
    if (this.lastDocTitle !== title) {
      this.lastDocTitle = title;
      document.title = title;
    }
  }

  /** Opens or closes the narrow-viewport session drawer (web mobile pass). A class on
   *  the app root that the @media CSS turns into a slide-in rail + scrim; on desktop the
   *  CSS ignores it, so this is a no-op there. Cheap-guarded so a redundant call from
   *  update() doesn't thrash the class or the aria state. */
  private setNav(open: boolean): void {
    if (this.navOpen === open) {
      return;
    }
    this.navOpen = open;
    // The drawer covers the terminal and the phone app bar's button (#8736).
    if (open) voiceInput().covered();
    this.el.classList.toggle("af-nav-open", open);
    this.navToggle.setAttribute("aria-expanded", open ? "true" : "false");
    // The drawer overlays the pane, so its transition need not change the host's
    // border box and ResizeObserver may correctly stay silent. It is still a usable-
    // area/visibility transition: explicitly reconcile xterm on the next paint.
    this.actions.layoutChanged();
  }

  /** Runs an action whose result lives outside the session drawer (#2226). Drawer
   *  dismissal belongs to the action's intent, not to where its click happened or
   *  whether it bubbled: Create and lifecycle controls stop at different DOM nodes,
   *  while both must expose the modal they open. Filter actions bypass this helper
   *  because their result remains inside the rail. */
  private runRailExit(action: () => void): void {
    this.setNav(false);
    action();
  }

  private toggleNav(): void {
    this.setNav(!this.navOpen);
  }

  /** Applies the latest state, touching only what changed. */
  update(state: AppState, prioritizeTerminal = false): void {
    const restoresChanged = this.pendingRestores !== state.pendingRestores;
    this.pendingRestores = state.pendingRestores;
    // Archive state is replaced, never mutated, so identity is the honest gate: any
    // transition (loading, a page's cursor, exhausted, error, retry) repaints the
    // rail's footer even when no session changed in the same update (#6201).
    const archiveChanged = archiveRepaintNeeded(this.lastArchive, state);
    this.lastArchive = state.archive;
    this.syncDocumentTitle(state);
    const color = projectColor(state.registeredProjects, state.selectedProject);
    applyProjectColor(this.el, color, themeSurfaces);
    applyProjectFavicon(color, scopeToProject(state.sessions, state.selectedProject).some(hasAttention));
    this.patchNavAttention(state);
    const selectedForPhone = selectedSession(state);
    const tabsForPhone = selectedForPhone ? sessionTabs(selectedForPhone) : null;
    const focusedForPhone = tabsForPhone ? tabsForPhone[state.activeTab] ?? tabsForPhone[0] : null;
    const focusedTab = focusedForPhone ? tabIdentity(focusedForPhone) : null;
    // The synthesized kind:name fallback, tracked separately from the resolved
    // identity: a snapshot that backfills a real id onto the same tab changes
    // tabIdentity but no pixel (#1779), and must not read as a context change.
    const focusedTabSynth = focusedForPhone ? `${focusedForPhone.kind}:${focusedForPhone.name}` : null;
    const focusedKind = focusedForPhone?.kind ?? null;
    // Observe the semantic owner before this update can replace or reparent its DOM.
    // Viewport-only recomposition leaves this context alone and therefore preserves
    // a user-opened disclosure; changing its view, session, or focused tab invalidates
    // carried state no matter which present or future action produced the store update.
    this.observeSessionComposition(state.view, state.selectedId, focusedTab, focusedKind, focusedTabSynth);
    // The keyboard-focus indicator (#1693): a modifier class on the app root that
    // CSS turns into an accent border on whichever pane owns the keyboard. The
    // terminal only "holds" it while a session is actually selected; with none
    // selected the main pane is the empty state, so the rail always reads as active.
    const kb: KeyboardFocus = state.selectedId && state.focus === "terminal" ? "terminal" : "rail";
    if (this.lastKb !== kb) {
      this.lastKb = kb;
      this.el.classList.toggle("af-kb-terminal", kb === "terminal");
      this.el.classList.toggle("af-kb-rail", kb === "rail");
    }

    const errorSignature = JSON.stringify([state.mutationError, state.tabError, state.tabNotice]);
    if (this.lastError !== errorSignature) {
      this.lastError = errorSignature;
      if (state.mutationError) {
        const notice = renderMutationOutcome(state.mutationError);
        const dismiss = h("button", { type: "button", class: "af-recovery-action" }, "Dismiss");
        dismiss.addEventListener("click", () => this.actions.dismissNotice?.());
        notice.append(dismiss);
        this.toast.replaceChildren(notice);
      } else {
        this.toast.replaceChildren(...(state.tabError ? [recoveryScreen({
          condition: state.tabNotice ? "Notice" : "Operation failed", detail: state.tabError,
          failed: !state.tabNotice, action: "Dismiss", run: () => this.actions.dismissNotice?.(),
        })] : []));
      }
      this.toast.classList.toggle("af-toast-show", Boolean(state.mutationError) || state.tabError !== null);
    }

    // The event-stream state is tracked and published, but no longer DRAWN: the
    // "Live / Connecting… / Reconnecting…" pip beside the project selector was
    // removed as chrome nobody wanted to look at (#2458). Only the indicator went
    // — the reconnect machinery behind it is untouched, and the state it produces
    // stays observable here as a data attribute.
    //
    // Not merely dead state kept alive for its own sake. The reconnect behaviour is
    // otherwise invisible from outside the app, so deleting its last observable
    // would have meant deleting the selftest that proves a blocked events endpoint
    // actually drives the client into `reconnecting` — greening the suite by
    // removing the only thing watching it.
    if (this.lastLive !== state.live) {
      this.lastLive = state.live;
      this.el.dataset.live = state.live;
    }
    this.patchConnection(state);

    // View switching: show the active view's body, hide the other, and highlight its
    // appbar tab. The sessions body is only HIDDEN (never removed), so the terminal
    // host inside it — and its focus/scrollback — survives a round trip to the tasks
    // view.
    if (this.lastView !== state.view) {
      this.lastView = state.view;
      this.sessionsBody.hidden = state.view !== "sessions";
      this.tasksPane.el.hidden = state.view !== "tasks";
      this.configPane.setHidden(state.view !== "config");
      for (const [v, tab] of this.viewTabs) {
        tab.classList.toggle("af-viewtab-active", v === state.view);
        tab.setAttribute("aria-selected", v === state.view ? "true" : "false");
      }
      // The mobile rail drawer belongs to the sessions view (tasks/config have no
      // rail): gate the hamburger's visibility on a root class, and fold the drawer
      // shut on any view switch so it never lingers open over another surface.
      this.el.classList.toggle("af-view-sessions", state.view === "sessions");
      this.setNav(false);
    }

    // The tasks pane mirrors the task projection, SCOPED to the selected project
    // (redesign PR2). It re-renders when either the task list or the project scope
    // changes, so switching projects re-scopes the tasks view too.
    if (this.lastTasks !== state.tasks || this.lastTasksProject !== state.selectedProject || this.lastTasksError !== state.tasksError) {
      this.lastTasksError = state.tasksError;
      this.lastTasks = state.tasks;
      this.lastTasksProject = state.selectedProject;
      this.tasksPane.update(state.tasks, state.selectedProject, state.tasksError);
    }

    // The config pane mirrors the manifest. Global config is NOT project-scoped —
    // config.toml applies to every repo — so unlike the tasks pane it re-renders on
    // the data alone, with no project in the change check.
    this.configPane.update(state.config, state.configPath, state.configStatus, state.accounts, state.quota, state.themeChoice, state.hosts, state.configScope);

    const sessionsChanged = this.lastSessions !== state.sessions;
    const selectionChanged = this.lastSelectedId !== state.selectedId;
    const projectChanged = this.lastSelectedProject !== state.selectedProject;
    // A registry-only change (registeredProjects updated without touching
    // sessions/selection/filter) still moves the skipped-repos notice — its labels
    // map repo_id -> root via the registry, so a freshly learned root (a rebind, or a
    // ListProjects recovery on projects.changed) must re-render the rail even though
    // the row set is unchanged. Captured before the project-switcher block below
    // overwrites lastRegisteredProjects.
    const registryChanged = this.lastRegisteredProjects !== state.registeredProjects;

    // Selecting a session on a phone should reveal its terminal, so fold the drawer
    // shut whenever the selection lands on a real session — the keyboard/programmatic
    // path (j/k then Enter) that never touches the rail's delegated click. Guarded on a
    // non-null id so a deselection doesn't yank a browsing user out of the rail.
    if (selectionChanged && state.selectedId) {
      this.setNav(false);
    }

    // The project switcher label + menu reflect the derived project list and the
    // current scope; rebuild when the sessions, the tasks (a task-only project), the
    // registered projects (the #2456 registry union — a just-added empty project that
    // changed NEITHER sessions nor the selection), or the selection changed. Omitting
    // registeredProjects here is why adding a project while another is selected left the
    // switcher stale until an unrelated event (the store spreads, so a registry-only
    // set never touched the sessions/tasks references or the reconciled selection).
    if (
      this.lastProjectSessions !== state.sessions ||
      this.lastProjectTasks !== state.tasks ||
      this.lastRegisteredProjects !== state.registeredProjects ||
      projectChanged
    ) {
      this.lastProjectSessions = state.sessions;
      this.lastProjectTasks = state.tasks;
      this.lastRegisteredProjects = state.registeredProjects;
      this.lastSelectedProject = state.selectedProject;
      this.renderProjectSwitch(state);
    }

    this.lastSessions = state.sessions;
    this.lastSelectedId = state.selectedId;

    // Rebuild the rail when the list, the highlighted row, the project scope, the
    // status filter, or the tree's folds changed (each changes which rows show). None touches
    // the terminal host (it lives in the main pane), so events never blur it.
    const filterChanged = this.lastStatusFilter !== state.statusFilter;
    this.lastStatusFilter = state.statusFilter;
    const treeChanged = this.lastTreeOpen !== state.treeOpen || this.lastTreeFolded !== state.treeFolded;
    this.lastTreeOpen = state.treeOpen;
    this.lastTreeFolded = state.treeFolded;
    if (sessionsChanged || selectionChanged || projectChanged || filterChanged || treeChanged || restoresChanged || registryChanged || archiveChanged) {
      // Mount/bind a routed terminal before spending the first frame on the rail.
      // Further updates coalesce into that first paint; later gestures stay immediate.
      if (!this.railPainted && prioritizeTerminal) {
        this.pendingInitialRail = state;
        if (this.initialRailFrame === null) {
          this.initialRailFrame = window.requestAnimationFrame(() => {
            this.initialRailFrame = null;
            this.railPainted = true;
            if (this.pendingInitialRail) this.updateRail(this.pendingInitialRail);
            this.pendingInitialRail = null;
          });
        }
      } else {
        if (this.initialRailFrame !== null) window.cancelAnimationFrame(this.initialRailFrame);
        this.initialRailFrame = null;
        this.pendingInitialRail = null;
        this.railPainted = true;
        this.updateRail(state);
      }
    }

    // The main pane's STRUCTURE only changes when the selected session changes (or on
    // the very first update, which lays down the initial empty-state placeholder);
    // otherwise we just patch its header (title, actions, published status), leaving
    // the terminal host — and its focus and scrollback — in place.
    const emptyKey = `${state.selectedProject}:${state.sessions.length}:${state.projectsError ?? ""}`;
    if (selectionChanged || !this.mainRendered || (!selectedSession(state) && emptyKey !== this.lastEmptyKey)) {
      this.lastEmptyKey = emptyKey;
      this.mainRendered = true;
      this.renderMain(state);
    } else {
      this.patchMainHead(state);
      // The tab bar reflects the live tab list and the active/shown highlight; any of
      // those can change without a selection change (a resync grows/shrinks the list, a
      // 1-9 key moves the highlight, a pane split changes the shown set). Rebuild ONLY
      // when that signature actually changes — NOT on every sessions snapshot: an
      // unrelated status-only event (a rail update) must not replaceChildren() the bar,
      // because that destroys the very button a user has grabbed to drag, breaking a
      // real HTML5 drag mid-gesture on a freshly-created tab (#1737 follow-up). termHost
      // (and its focused xterm) is untouched either way.
      if (tabBarSig(state) !== this.lastTabBarSig) {
        this.renderTabBar(state);
      }
    }

    // The dragstart caches are refreshed on EVERY snapshot, deliberately outside the
    // tab-bar's render gate (#1779). The gate keys on tabBarSig, which covers only
    // what the bar DRAWS — kind/name/active/shown — and so ignores tab IDs. That is
    // correct for the DOM (an id backfill changes no pixel, and rebuilding the bar
    // would destroy a button mid-drag, the #1737 regression) but wrong for the
    // caches: a just-created tab whose id the next snapshot backfills would keep a
    // stale "" here, and the drag it stamps would fall back to the legacy guard
    // instead of using the now-known stable id. Adding ids to the signature would fix
    // the cache by reintroducing exactly the #1737 rebuild — so the cache is synced
    // independently of the render instead.
    this.syncPhone();
    this.syncTabIdentityCaches(state);
  }

  private railPainted = false;
  private initialRailFrame: number | null = null;
  private pendingInitialRail: AppState | null = null;

  private updateRail(state: AppState): void {
    const railToken = listToken([
      state.selectedProject,
      Object.entries(state.statusFilter).filter(([, on]) => on).map(([kind]) => kind).sort().join(","),
    ]);
    const previous = this.lastRailToken;
    this.lastRailToken = railToken;
    rebuildKeepingScroll(this.railList, previous, railToken, () => this.renderRail(state));
  }

  /** Refreshes the ordered tab identity + REAL-id caches the delegated dragstart
   *  stamps into a payload. Cheap (two maps over ≤9 tabs) and pure bookkeeping — it
   *  touches no DOM, so it is safe to run on every snapshot. */
  private syncTabIdentityCaches(state: AppState): void {
    const selected = selectedSession(state);
    const tabs = selected ? sessionTabs(selected) : [];
    this.currentTabIds = tabs.map(tabIdentity);
    this.currentTabRealIds = tabs.map(tabRealId);
  }

  /** The CURRENT identity of the tab drawn at `index`, for a GESTURE fired from a
   *  button that may have been built against an older snapshot.
   *
   *  A tab button outlives every snapshot that leaves tabBarSig unchanged, so the tab
   *  object it closed over can go stale in the one way the signature cannot see: its
   *  IDENTITY. Reading the live cache instead means a gesture names the tab by what it
   *  is NOW, not by what it was when its button was drawn — the same reason the drag
   *  payload reads these caches rather than the render (#1779).
   *
   *  Read WHEN A GESTURE FIRES, and for a gesture with duration that means when it
   *  BEGINS — dragstart stamps its payload here, and a rename captures its subject here
   *  as the edit opens (beginTabRename). Deliberately not re-read when such a gesture
   *  COMMITS: by then this answers "who is at this position now?", which a close+recreate
   *  of the same name makes a different tab, invisibly to the signature.
   *
   *  The index is not stale in the same way, and that is structural rather than lucky:
   *  the signature pins the whole ORDERED kind/name list, so any snapshot that could
   *  move a tab to a different ordinal necessarily rebuilds the bar and replaces this
   *  button. A surviving button therefore still sits at its own index.
   *
   *  "" (matching no tab, so the action refuses rather than guesses) if the index is
   *  somehow past the roster — the same honest no-answer tabRealId returns. */
  private liveTabIdentity(index: number): string {
    return this.currentTabIds[index] ?? "";
  }

  /** Renders the rail SCOPED to the selected project (redesign PR2) and FILTERED by
   *  the status filter (feat: hide archived by default): only that project's sessions
   *  in a state the user asked to see, never the whole projection. No project at all
   *  (nothing created yet) → the "no sessions yet" empty rail; otherwise the visible
   *  rows, under a notice when there is something worth saying about what's missing. */
  private renderRail(state: AppState): void {
    const scoped = scopeToProject(state.sessions, state.selectedProject);
    const visible = visibleRailSessions(state);
    const count = String(visible.length);
    if (this.railCount.textContent !== count) this.railCount.textContent = count;
    const filterSignature = JSON.stringify([railKindCounts(state.archive, state.selectedProject, scoped), state.statusFilter]);
    if (filterSignature !== this.lastFilterSignature) {
      this.lastFilterSignature = filterSignature;
      this.renderFilterMenu(state, scoped);
    }
    const activeBefore = document.activeElement as HTMLElement | null;
    // The row that owns the rail's DOM focus, captured BEFORE the rebuild:
    // losing the selection strips a focused row's tabindex mid-reconcile,
    // which blurs it and drops document.activeElement to body, so after the
    // rebuild only this knows the rail was holding focus at all (#6409).
    const activeRowBefore = activeBefore && this.railList.contains(activeBefore)
      ? activeBefore.closest<HTMLElement>(".af-row")
      : null;
    let restoreChangedFocus: (() => void) | undefined;
    const reopened: Array<ReturnType<typeof actionsDisclosure>> = [];
    const rows = this.railRows.reconcile(
      state.selectedProject ? railTree(state) : [], (t) => sessionKey(t.session),
      t => JSON.stringify([t, t.session.id === state.selectedId, this.pendingRestores?.has(t.session.id ?? "") === true]),
      (t, previous) => {
        const s = t.session;
        const key = sessionKey(s);
        const oldMenu = this.railMenus.get(key);
        const wasOpen = oldMenu && !oldMenu.panel.hidden;
        const active = document.activeElement as HTMLElement | null;
        const focusedControl = previous?.contains(active) ? focusRestoreSelector(active) : null;
        oldMenu?.dispose();
        this.railMenus.delete(key);
        const row = sessionRow(s, s.id === state.selectedId,
          id => this.runRailExit(() => this.actions.open(id)),
          target => this.rowActions(target, s.id === state.selectedId), previous,
          { row: t, toggle: (open) => this.actions.setFold?.(s.id ?? "", open) });
        const menu = wasOpen ? this.railMenus.get(key) : undefined;
        if (menu) { menu.open(); reopened.push(menu); }
        if (focusedControl) restoreChangedFocus = () =>
          row.querySelector<HTMLElement>(focusedControl)?.focus({ preventScroll: true });
        return row;
      },
      key => { this.railMenus.get(key)?.dispose(); this.railMenus.delete(key); },
    );
    // Preserve the notice too: its controls may own focus during a snapshot.
    const noticeSignature = JSON.stringify([state.selectedProject, scoped.length,
      scoped.some(s => !isArchived(s)), archivedCount(state.archive, state.selectedProject, scoped),
      visible.length, state.statusFilter, archiveFooterSignature(state)]);
    if (noticeSignature !== this.lastRailNoticeSignature) {
      this.lastRailNoticeSignature = noticeSignature;
      this.cachedRailNotice = state.selectedProject ? this.railNotice(state, scoped, visible) : null;
      this.cachedArchiveFooter = state.selectedProject ? this.archiveFooter(state) : null;
    }
    // The skipped-repos notice is independent of the project scope and the status
    // filter: it reports snapshot incompleteness the daemon carried alongside the
    // rows, not a per-project empty/filter state, so it is rebuilt only when the
    // skip set itself changes. Its labels map repo_id -> root via the registry, so
    // the signature also carries the id/root pairs for the skipped repos — a
    // ListProjects recovery or a rebind that leaves the skip set untouched still
    // replaces a bare repo_id (or an obsolete root) with the now-known path.
    // Prepended before the rail notice so a project that IS the skipped one still
    // sees WHY its sessions vanished.
    const skipped = state.skippedRepos ?? [];
    // Key on RegisteredProject.repo_id (the RepoIDFromRoot hash the snapshot's
    // skipped_repos[].repo_id carries), not RegisteredProject.id (the `prj_...`
    // registry identity, which never matches a repo hash). Without this the
    // notice can never resolve a skipped repo to its root and falls back to the
    // bare hash even on the initial render.
    const skippedRoots = state.registeredProjects
      .filter(p => p.repo_id && skipped.some(s => s.repo_id === p.repo_id))
      .map(p => [p.repo_id, p.root] as [string, string]);
    const skippedSig = JSON.stringify([skipped, skippedRoots]);
    if (skippedSig !== this.lastSkippedNoticeSignature) {
      this.lastSkippedNoticeSignature = skippedSig;
      this.cachedSkippedNotice = this.skippedReposNotice(state);
    }
    const head: HTMLElement[] = [];
    if (this.cachedRailNotice) head.push(this.cachedRailNotice);
    const foot: HTMLElement[] = this.cachedArchiveFooter ? [this.cachedArchiveFooter] : [];
    orderChildren(this.railList, [...head, ...rows, ...foot]);
    // The skipped-repos notice is a role="alert": it must be a SIBLING of the
    // role="listbox", not one of its owned children (which the ARIA listbox contract
    // expects to be role="option" session rows). Mounting it inside the listbox made
    // assistive tech either drop the alert or miscount the listbox's options. Render
    // it just above the list, between the rail head and the listbox, so it is still
    // announced and visually precedes the rows without joining the listbox's owned
    // item set. Tracked separately from cachedSkippedNotice so a null notice (the
    // healthy steady state) removes the previously mounted element.
    const railNav = this.railList.parentElement;
    if (this.cachedSkippedNotice !== this.mountedSkippedNotice) {
      this.mountedSkippedNotice?.remove();
      if (this.cachedSkippedNotice && railNav) {
        railNav.insertBefore(this.cachedSkippedNotice, this.railList);
      }
      this.mountedSkippedNotice = this.cachedSkippedNotice;
    }
    for (const menu of reopened) if (!menu.panel.hidden) placeMenu(menu.trigger, menu.panel);
    restoreChangedFocus?.();
    if (!restoreChangedFocus && activeBefore && this.railList.contains(activeBefore) && document.activeElement !== activeBefore) {
      activeBefore.focus({ preventScroll: true });
    }
    // With nothing selected nothing owns the roving stop, so the first real
    // row carries it — the listbox never vanishes from the Tab order (#6409).
    // Every row is normalized here, not only at build time: a reused element
    // keeps whatever tabindex it last had, so a stale fallback would otherwise
    // sit in the order beside the newly selected row's own stop. Unselected
    // rows carry NO tabindex, not -1 — a plain click on an unfocusable li moves
    // no DOM focus, which is what keeps a forced click on a creating
    // placeholder from landing there either.
    const railRows = this.railList.querySelectorAll<HTMLElement>(".af-row");
    let hasStop = false;
    for (const railRow of railRows) {
      const isSelected = railRow.classList.contains("af-row-selected");
      // Write only on a real change: this pass runs on EVERY snapshot, and a
      // redundant setAttribute/tabIndex= still counts as a DOM write on an
      // unchanged row (web-perf's rail audit asserts unchanged rows get none).
      if (isSelected) {
        if (railRow.getAttribute("tabindex") !== "0") railRow.setAttribute("tabindex", "0");
      } else if (railRow.hasAttribute("tabindex")) {
        railRow.removeAttribute("tabindex");
      }
      hasStop ||= isSelected;
      // In-row controls rove with the row (#6409): the selected row's actions
      // trigger is a stop; other rows' leave the order. The
      // carve-out mirrors rowActions — a row that can never be selected (the
      // aria-disabled it carries: kill-only rows, the creating placeholder)
      // keeps its controls tabbable because they are its only keyboard route.
      rowControlStops(railRow, isSelected || railRow.getAttribute("aria-disabled") === "true");
    }
    if (!hasStop) {
      const fallback = [...railRows].find((railRow) => !railRow.classList.contains("af-row-creating"));
      if (fallback && fallback.getAttribute("tabindex") !== "0") {
        fallback.setAttribute("tabindex", "0");
      }
    }
    // DOM focus follows the j/k selection: without this the ring strands on the
    // row that lost the selection while Enter attaches the new one. Dead spots
    // only, though — a restore above may have placed focus on a control inside
    // a row (an open menu must keep its place across snapshots), so the ring
    // moves only when it landed on body or on the deselected li itself. The
    // gate cannot key on the row losing its selection: a row that KEEPS it can
    // still strand the ring when the focused control's replacement is absent —
    // an in-flight op drops the whole actions host, leaving the aria-label
    // restore nothing to land on — and then focus sits on document.body until
    // some unrelated render rescues it (#6684).
    if (activeRowBefore) {
      const after = document.activeElement as HTMLElement | null;
      const afterRow = after && this.railList.contains(after) ? after.closest<HTMLElement>(".af-row") : null;
      const deadSpot = !afterRow || (after === afterRow && !afterRow.classList.contains("af-row-selected"));
      if (deadSpot) {
        // The selected row first, then the row holding the roving stop when
        // nothing is selected: either is the rail's own keyboard entry point.
        (this.railList.querySelector<HTMLElement>(".af-row-selected")
          ?? this.railList.querySelector<HTMLElement>('.af-row[tabindex="0"]'))?.focus();
      }
    }
    const selectedMenu = state.selectedId ? this.railMenus.get(`id ${state.selectedId}`) : undefined;
    this.lifecycleBtn = selectedMenu?.panel.querySelector<HTMLElement>(".af-rail-lifecycle") ?? null;
    this.lifecycleAction = selectedSession(state)?.lifecycle_action ?? null;
  }

  private railRows = new KeyedRows<TreeRow, HTMLElement>();
  private lastFilterSignature = "";
  private lastRailNoticeSignature = "";
  private cachedRailNotice: HTMLElement | null = null;
  private cachedArchiveFooter: HTMLElement | null = null;
  private lastSkippedNoticeSignature = "";
  private cachedSkippedNotice: HTMLElement | null = null;
  // The element currently mounted as a sibling of the rail listbox; null when the
  // skip set is empty. Distinct from cachedSkippedNotice (the latest value) so a
  // transition to empty removes the previously mounted alert.
  private mountedSkippedNotice: HTMLElement | null = null;

  /** Quiet controls reserved beside every row carrying at least one daemon-owned
   *  capability (#2186, #2223, #2234). Archive/Restore and Kill narrow separately;
   *  the browser never reconstructs either policy from status pixels. */
  private railMenus = new Map<string, ReturnType<typeof actionsDisclosure>>();
  private rowActions(session: ManagedSession, selected: boolean): HTMLElement {
    const host = h("div", { class: "af-row-actions" });
    const buttons = this.sessionActionButtons(session, "rail", selected);
    if (!buttons.length) return host;
    const menu = actionsDisclosure(`Actions for ${session.title}`);
    menu.el.dataset.sessionId = session.id;
    this.railMenus.set(sessionKey(session), menu);
    // Only the selected row's actions button sits in the Tab order (#6409); a
    // keyboard user reaches another row's menu by moving the selection to it.
    // A managed row that can NEVER be selected — a kill-only row such as a
    // startup-unknown session, which j/k skips because it cannot open a pane —
    // keeps its stop, or its Delete would have no keyboard route at all.
    menu.trigger.tabIndex = selected || !isOpenableSession(session) ? 0 : -1;
    menu.trigger.replaceChildren("…");
    menu.trigger.addEventListener("click", () => {
      if (!menu.panel.hidden) placeMenu(menu.trigger, menu.panel);
    });
    menu.panel.append(...buttons);
    menu.el.addEventListener("click", (event) => event.stopPropagation());
    menu.panel.addEventListener("click", () => menu.dismiss(true), { capture: true });
    host.append(menu.el);
    return host;
  }

  /** Builds both rail and fallback-header controls from the same daemon capabilities.
   *  Placement chooses only presentation and whether a mobile rail exit is needed;
   *  target narrowing, labels, and callbacks remain one path. */
  private sessionActionButtons(
    session: ManagedSession,
    surface: "rail" | "head",
    selected = false,
  ): HTMLElement[] {
    const buttons: HTMLElement[] = [];
    if (isActionableSession(session)) {
      const lifecycleSession = session;
      const lifecycleClass =
        surface === "rail" ? "af-rail-action af-rail-lifecycle" : "af-ghost af-term-action af-term-lifecycle";
      const lifecycleBtn = h("button", { type: "button", class: lifecycleClass });
      lifecycleBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        const run = lifecycleBtn.dataset.action === "restore"
          ? () => this.actions.restore(lifecycleSession)
          : () => this.actions.archive(lifecycleSession);
        if (surface === "rail") {
          this.runRailExit(run);
        } else {
          this.appControls.dismiss();
          run();
        }
      });
      this.patchLifecycleButton(lifecycleBtn, lifecycleSession.lifecycle_action, lifecycleSession.title, surface);
      lifecycleBtn.disabled = lifecycleSession.lifecycle_action === "restore" && this.pendingRestores?.has(session.id) === true;
      if (surface === "rail" && selected) {
        this.lifecycleBtn = lifecycleBtn;
        this.lifecycleAction = lifecycleSession.lifecycle_action;
      }
      buttons.push(lifecycleBtn);
    }

    if (this.actions.reparent && session.id && !isArchived(session)) {
      const reparent = this.actions.reparent;
      const moveClass = surface === "rail" ? "af-rail-action af-rail-reparent" : "af-ghost af-term-action af-term-reparent";
      const moveBtn = h("button", { type: "button", class: moveClass }, "Move under…");
      const moveLabel = `Move “${session.title}” under another session`;
      moveBtn.setAttribute("aria-label", moveLabel);
      moveBtn.setAttribute("title", moveLabel);
      moveBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        if (surface === "rail") {
          this.runRailExit(() => reparent(session));
        } else {
          this.appControls.dismiss();
          reparent(session);
        }
      });
      buttons.push(moveBtn);
    }

    if (isKillableSession(session)) {
      const killSession = session;
      // Kill stays unmistakably destructive through its distinct octagon-x icon and
      // confirm, but its resting rail treatment remains muted instead of af-danger.
      const killClass = surface === "rail" ? "af-rail-action af-rail-kill" : "af-ghost af-term-action af-term-kill";
      const killBtn = h(
        "button",
        { type: "button", class: killClass },
        "Delete session",
      );
      const killLabel = `Delete session “${killSession.title}”`;
      killBtn.setAttribute("aria-label", killLabel);
      killBtn.setAttribute("title", killLabel);
      killBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        if (surface === "rail") {
          this.runRailExit(() => this.actions.kill(killSession));
        } else {
          this.appControls.dismiss();
          this.actions.kill(killSession);
        }
      });
      buttons.push(killBtn);
    }
    return buttons;
  }

  /** Applies the daemon-projected verb, icon, and target-qualified accessible name
   *  in one place so render and same-selection live patching cannot drift. */
  private patchLifecycleButton(
    btn: HTMLElement,
    action: LifecycleAction,
    sessionTitle: string,
    surface: "rail" | "head" = "rail",
  ): void {
    const verb = action === "restore" ? "Restore session" : "Archive session";
    const label = `${verb} “${sessionTitle}”`;
    btn.dataset.action = action;
    if (surface === "rail") {
      btn.textContent = verb.replace(" session", "");
    } else {
      btn.textContent = verb.replace(" session", "");
    }
    btn.setAttribute("aria-label", label);
    btn.setAttribute("title", label);
  }

  /**
   * The dim one-liner above the rows explaining what ISN'T there, or null when the
   * rail speaks for itself. Three things are worth saying, in precedence order:
   *
   *  - the project has no ACTIVE session — the redesign PR2 empty state, now
   *    accurate about the archive: with archived hidden it names the count sitting
   *    behind the filter (never silently missing), and offers to reveal it in place.
   *    It renders ABOVE any archived rows, so "no active sessions" reads as a
   *    statement about live work, not a contradiction of the rows below.
   *  - every row is filtered out by a narrowed filter — an honest "nothing matches"
   *    with the way back, rather than a rail that looks broken.
   *  - otherwise nothing: rows are showing.
   */
  /** The control under the archived rows (#6178): the archive is read a page at a
   *  time, so the rail says how many older sessions are still on the daemon and
   *  offers the next page, reports a read in flight, or names a failed one and
   *  offers the retry. Null while the archived group is hidden or fully loaded. */
  private lastArchive: ArchiveState | undefined;

  private archiveFooter(state: AppState): HTMLElement | null {
    const a = state.archive;
    if (!a.lazy || !state.statusFilter.archived) return null;
    if (a.error) {
      const retry = h("button", { type: "button", class: "af-rail-empty-new af-rail-archive-retry" }, "Retry");
      retry.addEventListener("click", () => this.actions.loadMoreArchived());
      return h("li", { class: "af-rail-archive-status" }, `Could not load archived sessions: ${a.error} `, retry);
    }
    if (a.loading) return h("li", { class: "af-rail-archive-status" }, "Loading archived sessions…");
    if (!archiveHasMore(a, state.selectedProject)) return null;
    const scoped = scopeToProject(state.sessions, state.selectedProject);
    const remaining = Math.max(0, archivedCount(a, state.selectedProject, scoped) - scoped.filter(isArchived).length);
    const more = h("button", { type: "button", class: "af-rail-empty-new af-rail-archive-more" },
      remaining > 0 ? `Show older archived · ${remaining} more` : "Show older archived");
    more.addEventListener("click", () => this.actions.loadMoreArchived());
    return h("li", { class: "af-rail-archive-status" }, more);
  }

  private railNotice(state: AppState, scoped: SessionData[], visible: SessionData[]): HTMLElement | null {
    // The pane owns zero-data guidance; keep only the rail count for that state.
    const archived = archivedCount(state.archive, state.selectedProject, scoped);
    if (scoped.length === 0 && archived === 0) return null;
    const name = projectName(state.selectedProject ?? "");
    const hasActive = scoped.some((s) => !isArchived(s));
    if (!hasActive) {
      const newBtn = h(
        "button",
        { type: "button", class: "af-rail-empty-new", title: "New session" },
        icon("plus"),
        "New",
      );
      newBtn.addEventListener("click", () => this.runRailExit(() => this.actions.newSession()));
      const empty = h("li", { class: "af-rail-empty-project" }, `No active sessions in ${name} — `, newBtn);
      if (archived > 0 && !state.statusFilter.archived) {
        const show = h("button", { type: "button", class: "af-rail-empty-new af-rail-show-archived" }, "Show archived");
        show.addEventListener("click", () => this.actions.setStatusFilter("archived", true));
        empty.append(` · ${archived} archived hidden `, show);
      }
      return empty;
    }
    if (visible.length === 0) {
      const reset = h("button", { type: "button", class: "af-rail-empty-new af-rail-reset-filter" }, "Reset filter");
      reset.addEventListener("click", () => this.actions.resetStatusFilter());
      return h(
        "li",
        { class: "af-rail-empty-project" },
        `No matches · ${hiddenCount(scoped, state.statusFilter)} hidden `,
        reset,
      );
    }
    return null;
  }

  /** A persistent incompleteness notice for the rail, naming the repos the daemon
   *  dropped at startup and the daemon's reason for each (#4742). This is the web's
   *  half of the contract the CLI's list/get/whoami honor by refusing or caveating:
   *  rather than presenting the truncated `instances` as a complete roster, the rail
   *  shows WHAT is missing and WHY so a user can tell "repo has no sessions" from
   *  "the daemon dropped this repo's sessions at startup". Returns null when no repo
   *  was skipped — the healthy steady state — so the rail renders nothing extra.
   *
   *  Each skipped repo is named by its project root when the registry knows it (the
   *  repo_id is a short hash, not a path), falling back to the bare id; the reason
   *  renders the daemon's stable code plus a one-line repair hint mirroring
   *  api/skipped_repos.go verbatim so the web and the CLI send the operator to the
   *  same remedy. An unknown/empty reason is treated as corrupted, which is all an
   *  older daemon ever sent. */
  private skippedReposNotice(state: AppState): HTMLElement | null {
    const skipped = state.skippedRepos ?? [];
    if (skipped.length === 0) return null;
    // Map the snapshot's skipped_repos[].repo_id (a RepoIDFromRoot hash) to the
    // registered project root through RegisteredProject.repo_id — the SAME identity
    // space — not the project's `id` (a `prj_...` registry key, which never matches
    // a repo hash). An unresolved registered project (no repo_id) cannot resolve a
    // skipped repo this way and falls back to the bare hash, which is correct: the
    // registry has no known root for it either.
    const knownRoot = new Map<string, string>();
    for (const p of state.registeredProjects) {
      if (p.repo_id && !knownRoot.has(p.repo_id)) knownRoot.set(p.repo_id, p.root);
    }
    const body = h("div", { class: "af-rail-skipped-body" });
    for (const s of skipped) {
      const label = knownRoot.get(s.repo_id) ?? s.repo_id;
      const reason = skippedRepoReasonLabel(s.reason);
      const hint = skippedRepoRepairHint(s.reason);
      const line = h("p", { class: "af-rail-skipped-row" },
        h("strong", {}, label),
        ` — ${reason}. `,
        hint,
      );
      if (s.failed_rows && s.failed_rows > 0) {
        line.append(` (${s.failed_rows} session(s) hidden)`);
      }
      body.append(line);
    }
    return h("div", { class: "af-rail-skipped", role: "alert" },
      h("div", { class: "af-rail-skipped-head" },
        "Some sessions are hidden — a daemon repo could not be loaded."),
      body,
    );
  }

  /** (Re)builds the filter menu: one checkbox per session state with its scoped
   *  count, plus a reset. Counts come from the PROJECT-scoped list (the filter is a
   *  rail control, and the rail is single-project), so they always describe the rows
   *  the menu governs. Rebuilt in place — the menu's open state is preserved across
   *  rebuilds so a live event never snaps it shut mid-narrowing. */
  private renderFilterMenu(state: AppState, scoped: SessionData[]): void {
    const counts = railKindCounts(state.archive, state.selectedProject, scoped);
    const narrowed = !isDefaultFilter(state.statusFilter);
    this.filterDot.classList.toggle("af-rail-filter-dot-on", narrowed);
    this.filterBtn.classList.toggle("af-rail-filter-narrowed", narrowed);
    const children: HTMLElement[] = [h("div", { class: "af-filter-menu-label" }, "Show sessions")];
    for (const kind of FILTER_KINDS) {
      children.push(this.filterItem(kind, state.statusFilter[kind], counts[kind]));
    }
    const reset = h("button", { type: "button", class: "af-ghost af-filter-reset" }, "Reset to default");
    // Keyed, like the checkboxes and the project menu's footer buttons, so an
    // in-place rebuild while this button holds focus hands focus to the filter
    // button fallback instead of dropping it to <body>: without a key the focus
    // helper conflated "focus is on a keyless in-menu child" with "focus is
    // elsewhere" and returned early after replaceChildren (#1914/#8001).
    reset.dataset.kind = "reset";
    reset.disabled = !narrowed;
    reset.addEventListener("click", (e) => {
      e.stopPropagation();
      this.actions.resetStatusFilter();
    });
    children.push(h("div", { class: "af-filter-menu-foot" }, reset));
    replaceFilterMenuChildren(this.filterMenu, children, this.filterBtn);
  }

  /** One state's checkbox in the filter menu: a check when shown, the state's label
   *  (the row's own words — status.ts OPERATOR_KIND_LABELS), and how many sessions in this
   *  project are in it. Clicking toggles just that state and leaves the menu open. */
  private filterItem(kind: OperatorKind, on: boolean, count: number): HTMLElement {
    const check = h("span", { class: "af-filter-check" }, ...(on ? [icon("check")] : []));
    check.setAttribute("aria-hidden", "true");
    const item = h(
      "button",
      { type: "button", class: `af-filter-item${on ? " af-filter-item-on" : ""}` },
      check,
      h("span", { class: "af-filter-item-label" }, filterLabel(kind)),
      h("span", { class: "af-filter-item-count" }, String(count)),
    );
    item.dataset.kind = kind;
    item.setAttribute("role", "checkbox");
    item.setAttribute("aria-checked", on ? "true" : "false");
    item.addEventListener("click", (e) => {
      e.stopPropagation();
      this.actions.setStatusFilter(kind, !on);
    });
    return item;
  }

  /** (Re)builds the project switcher: the button's current-project name and the
   *  dropdown menu of every project with its per-project counts (redesign PR2). The
   *  menu's open/closed state (`hidden`) is preserved across rebuilds so a rebuild
   *  triggered by a live event doesn't snap an open menu shut. */
  private renderProjectSwitch(state: AppState): void {
    const summaries = projectSummaries(state.sessions, state.tasks, state.registeredProjects.map((p) => p.root));
    const current = state.selectedProject;
    this.projectSwitchName.textContent = current ? projectName(current) : "No project";
    this.railProjectName.textContent = this.projectSwitchName.textContent;
    // The switcher is ALWAYS openable, even with no projects (#2456): its menu now
    // hosts "+ Add project", which is the coherent action for the zero-projects
    // empty state. Disabling it here would restore the dead end where a fresh web
    // user with no sessions has nowhere to register a repo.
    this.projectSwitchBtn.disabled = false;

    const children: HTMLElement[] = [h("div", { class: "af-project-menu-label" }, "Switch project")];
    if (summaries.length === 0) {
      children.push(h("div", { class: "af-project-menu-empty" }, "No projects yet — add one below."));
    }
    for (const p of summaries) {
      const record = state.registeredProjects.find((r) => r.root === p.root);
      children.push(this.projectItem(p, p.root === current, record));
    }

    // Footer actions. Add-project is ALWAYS present (#2456): it is the empty
    // state's coherent action and a convenience when projects already exist. The
    // delete-project control (#1735) rides alongside it, but only for the CURRENT
    // project (single-project IA).
    const footChildren: HTMLElement[] = [];

    const add = h("button", { type: "button", class: "af-ghost af-project-add" }, "+ Add project");
    add.dataset.projectFocus = "add";
    add.setAttribute("title", "Register a git checkout by path or git URL as a project");
    add.addEventListener("click", (e) => {
      e.stopPropagation();
      this.closeProjectMenu();
      this.appControls.dismiss();
      this.actions.addProject();
    });
    footChildren.push(add);

    const currentSummary = summaries.find((p) => p.root === current);
    if (currentSummary) {
      children.push(
        projectColorRow(projectColor(state.registeredProjects, currentSummary.root), currentSummary.name, (color) => {
          this.actions.setProjectColor(currentSummary.root, color);
        }),
      );
      const currentRecord = state.registeredProjects.find((r) => r.root === currentSummary.root);
      if (currentRecord) {
        // Rebind (`af projects rebind`): repoint the registration at the checkout
        // it should track now — the repair when the recorded root was moved or
        // recloned. Only a REGISTERED project can rebind — the verb moves a
        // registry identity, and a session-derived project has none.
        const rebind = h("button", { type: "button", class: "af-ghost af-project-rebind" }, "Rebind…");
        rebind.dataset.projectFocus = "rebind";
        rebind.setAttribute(
          "title",
          `Point ${currentSummary.name} at a different checkout — the repair after it was moved or recloned`,
        );
        rebind.addEventListener("click", (e) => {
          e.stopPropagation();
          this.closeProjectMenu();
          this.appControls.dismiss();
          this.actions.rebindProject(currentRecord.id, currentSummary.name);
        });
        footChildren.push(rebind);
      }
      const del = h("button", { type: "button", class: "af-ghost af-project-delete" }, "Delete project");
      del.dataset.projectFocus = "delete";
      const isRegistered = currentRecord !== undefined;
      // Delete-project ARCHIVES the project's regular live sessions (#1735) AND, for
      // a registered project, removes its durable registry record (#2456) so it leaves
      // the switcher. It is a silent no-op ONLY for a project with neither: a task-only,
      // UNregistered repo (its tasks are cleared from the Tasks view, not here), so it is
      // DISABLED just for that case. A registered project with no live sessions stays
      // deletable — without this, once its sessions were archived its Delete would be
      // permanently disabled and the registry entry could never be removed.
      if (currentSummary.liveCount === 0 && !isRegistered) {
        del.disabled = true;
        del.setAttribute(
          "title",
          `No live sessions in ${currentSummary.name} to archive — remove its tasks from the Tasks view to clear it`,
        );
      } else {
        del.setAttribute(
          "title",
          `Delete project ${currentSummary.name} (review session consequences)`,
        );
        del.addEventListener("click", (e) => {
          e.stopPropagation();
          this.closeProjectMenu();
          this.appControls.dismiss();
          this.actions.deleteProject(currentSummary.root, currentSummary.name);
        });
      }
      footChildren.push(del);
    }

    children.push(h("div", { class: "af-project-menu-foot" }, ...footChildren));
    const focusFallback = this.railProjectSlot.contains(this.projectMenu)
      ? this.railProjectBtn
      : this.projectSwitchBtn.getClientRects().length ? this.projectSwitchBtn : this.appControls.trigger;
    replaceProjectMenuChildren(this.projectMenu, children, focusFallback);
  }

  /** The project whose Space press is armed, awaiting its release (see projectItem). */
  private projectSpaceArmed: string | null = null;

  /** One project row in the switcher menu: a check on the current project, the name +
   *  full path, and the cross-project glance (session + working counts). Clicking it
   *  switches the active project and closes the menu. `record` is the registry
   *  registration behind the row, when there is one — a registration whose
   *  recorded root is gone (path_exists=false) is marked missing, the state the
   *  footer Rebind action repairs. */
  private projectItem(p: ProjectSummary, current: boolean, record: RegisteredProject | undefined): HTMLElement {
    const cls = `af-project-item${current ? " af-project-item-current" : ""}`;
    const check = h("span", { class: "af-project-check" }, ...(current ? [icon("check")] : []));
    check.setAttribute("aria-hidden", "true");
    const name = h("span", { class: "af-project-item-name" }, p.name);
    const dotColor = record ? projectColor([record], record.root) : null;
    if (dotColor !== null) {
      const dot = h("span", { class: "af-project-dot" });
      dot.style.setProperty("--af-swatch", dotColor);
      dot.setAttribute("aria-hidden", "true");
      name.prepend(dot, " ");
    }
    const label = h(
      "span",
      { class: "af-project-item-label" },
      name,
      h("span", { class: "af-project-item-path" }, p.path),
    );
    // The missing marker leads the glance: a dead checkout is the consequential
    // half, the counts the reassuring one (same order delete results use).
    const meta = h(
      "span",
      { class: "af-project-item-meta" },
      ...(record && !record.path_exists
        ? [h("span", { class: "af-project-missing" }, "checkout missing"), ` · ${projectMeta(p)}`]
        : [projectMeta(p)]),
    );
    // An anchor, not a button, so the browser's link affordances work: right-click
    // "Open in new tab", middle-click, and Ctrl/Cmd-click open the project in a new
    // tab via its #/project/ route. A plain left click still switches in place.
    const item = h("a", { class: cls, href: serializeProjectRoute({ project: p.root }) }, check, label, meta);
    item.dataset.projectFocus = `project:${p.root}`;
    item.setAttribute("role", "option");
    item.setAttribute("aria-selected", current ? "true" : "false");
    const activate = (e: Event): void => {
      e.preventDefault();
      e.stopPropagation();
      this.closeProjectMenu();
      this.appControls.dismiss();
      this.actions.switchProject(p.root);
    };
    // Ctrl/Cmd/Shift-click keep the browser's new tab/window. Alt-click is NOT
    // let through: browsers treat it as "download link", which would save the page.
    item.addEventListener("click", (e) => {
      if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey) {
        // Let the browser open the tab, but keep the phone panel open behind it.
        e.stopPropagation();
        return;
      }
      activate(e);
    });
    // A button activated on Space and a listbox option is chosen with it; an anchor
    // only answers Enter, so restore Space here. Like a button, act on release:
    // acting on press lets held-key repeats land on the switcher button that takes
    // focus after the menu closes, and reopen the menu.
    // The armed press lives on the shell, keyed by project root, not in this row's
    // closure: a live refresh rebuilds the menu between press and release and hands
    // focus to a fresh row for the same project, which must still see the release.
    item.addEventListener("keydown", (e) => {
      if (e.key !== " " || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault(); // no page scroll
      if (!e.repeat) this.projectSpaceArmed = p.root;
    });
    item.addEventListener("keyup", (e) => {
      if (e.key !== " " || this.projectSpaceArmed !== p.root) return;
      this.projectSpaceArmed = null;
      activate(e);
    });
    // Focus genuinely leaving the menu disarms; a rebuild's blur (no related target) does not.
    item.addEventListener("blur", (e) => {
      const to = e.relatedTarget;
      if (to instanceof Node && !this.projectMenu.contains(to)) this.projectSpaceArmed = null;
    });
    return item;
  }

  /** Invalidates carried disclosure state when its owning context changes. */
  private observeSessionComposition(
    view: View,
    selectedId: string | null,
    focusedTab: string | null,
    focusedKind: number | null,
    focusedTabSynth: string | null,
  ): void {
    const previous = this.sessionComposition;
    // An id-less tab tracked by its synthesized kind:name keeps the same context
    // when a later snapshot backfills its real id — the adoption is the same tab,
    // so only a genuine focused-tab change retires a carried disclosure.
    const sameFocusedTab = previous !== null && (
      previous.focusedTab === focusedTab
      || (previous.focusedTab === previous.focusedTabSynth
        && focusedTabSynth !== null && previous.focusedTabSynth === focusedTabSynth)
    );
    if (previous && (
      previous.view !== view
      || previous.selectedId !== selectedId
      || !sameFocusedTab
      || previous.focusedKind !== focusedKind
    )) {
      this.dismissCarriedActions();
    }
    this.sessionComposition = { view, selectedId, focusedTab, focusedTabSynth, focusedKind };
    this.terminalSelected = isSessionFirst(true, view, focusedKind);
  }

  /** Retires carried actions before a user-owned transition can recompose them. */
  private dismissCarriedActions(): void {
    // Dismiss through the owner in the CURRENT composition. A Web/VS Code tab is
    // not session-first, but its desktop Session actions disclosure can still be
    // carried open when a phone user selects a terminal tab.
    if (this.el.classList.contains("af-session-first")) this.appControls.dismiss();
    else this.terminalChrome?.menu.dismiss();
  }

  /** One user-owned view transition for both appbar tabs and document shortcuts. */
  switchView(view: View): void {
    // The store update can synchronously reparent the phone panel. Notify its
    // disclosure first, while it still owns the carried Session actions state.
    this.dismissCarriedActions();
    this.actions.switchView(view);
  }

  /** Tab buttons and 1-9 shortcuts share the same pre-recomposition dismissal. */
  openTab(index: number): void {
    this.dismissCarriedActions();
    this.actions.openTab(index);
  }

  switchTab(index: number): void {
    this.dismissCarriedActions();
    this.actions.switchTab(index);
  }

  closeTab(index: number): void {
    this.dismissCarriedActions();
    this.actions.closeTab(index);
  }

  /** A touch pane drop is a user-owned tab transition, but only if a pane accepts it. */
  private dropTabOnPaneAt(clientX: number, clientY: number, drag: DragPayload): boolean {
    // Hit-test before dismissal so a release outside both the bar and every pane
    // remains a cancel. The drop itself can synchronously recompose the active kind.
    if (!this.actions.paneDropHintAt(clientX, clientY)) return false;
    const drop = this.actions.dropTabOnPaneAt(clientX, clientY, drag);
    // Dismiss only when the drop committed: a landed-but-rejected drop (stale
    // payload, sole tab on its own edge) changed nothing, so retiring a
    // user-opened disclosure would imply a transition that did not happen
    // (#4434). The gesture is still consumed either way — landed means landed.
    if (drop.changed) {
      this.dismissCarriedActions();
    }
    return drop.landed;
  }

  private toggleFilterMenu(): void {
    // One rail popover at a time: opening the filter dismisses the project menu.
    if (!this.filterMenuOpen) this.closeProjectMenu();
    this.filterMenuOpen = !this.filterMenuOpen;
    this.filterMenu.hidden = !this.filterMenuOpen;
    this.filterBtn.setAttribute("aria-expanded", this.filterMenuOpen ? "true" : "false");
  }

  private closeFilterMenu(): void {
    if (!this.filterMenuOpen) {
      return;
    }
    this.filterMenuOpen = false;
    this.filterMenu.hidden = true;
    this.filterBtn.setAttribute("aria-expanded", "false");
  }

  private toggleProjectMenu(): void {
    if (this.projectMenuOpen) {
      this.closeProjectMenu();
    } else {
      this.openProjectMenu();
    }
  }

  private closeRailProjectMenuOffPhone(): void {
    if (!this.phone.matches && this.railProjectSlot.contains(this.projectMenu)) this.closeProjectMenu();
  }

  /** Opens the one project menu under the app bar's switcher, or, from the
   *  phone drawer's heading (#8900), under that heading instead. */
  private openProjectMenu(inRail = false): void {
    if (this.projectSwitchBtn.disabled) {
      return;
    }
    this.closeProjectMenu();
    this.closeFilterMenu();
    if (inRail) this.railProjectSlot.append(this.projectMenu);
    this.projectMenuOpen = true;
    this.projectMenu.hidden = false;
    (inRail ? this.railProjectBtn : this.projectSwitchBtn).setAttribute("aria-expanded", "true");
  }

  private closeProjectMenu(): void {
    if (!this.projectMenuOpen) {
      return;
    }
    this.projectMenuOpen = false;
    this.projectMenu.hidden = true;
    this.projectSwitchBtn.setAttribute("aria-expanded", "false");
    this.railProjectBtn.setAttribute("aria-expanded", "false");
    // Home again: the switcher (or, in a phone session, the More menu) shows it.
    if (this.projectMenu.parentNode !== this.projectSwitchWrap) this.projectSwitchWrap.append(this.projectMenu);
  }

  private renderMain(state: AppState): void {
    this.sessionFirst?.setActive(false);
    this.sessionFirst = null;
    this.el.classList.remove("af-session-first");
    this.terminalChrome?.dispose();
    this.terminalChrome = null;
    const selected = selectedSession(state);
    if (!selected) {
      this.headTitle = null;
      this.attentionChip = null;
      this.archiveWarning = null;
      this.headActions = null;
      this.headActionSig = "";
      this.retryBtn = null;
      this.retryKind = null;
      this.deliverBtn = null;
      this.deliverVisible = false;
      this.tabBar = null;
      // The old bar is gone too: stop watching its box for the overflow cue
      // (#6408) — a detached element's observer is dead weight and its callback
      // would resync a bar that no longer exists.
      this.tabOverflowRO?.disconnect();
      this.tabOverflowRO = null;
      // Detaches the terminal host if it was mounted; index.ts disposes the terminal.
      this.main.className = "af-main af-main-empty";
      delete this.main.dataset.afTheme;
      // Dropped rather than left at its last value: with no session attached there is
      // no terminal for a status to describe, and a stale "open" here would let a
      // selftest wait on the PREVIOUS attach and call it the new one.
      delete this.main.dataset.termStatus;
      this.main.replaceChildren(
        recoveryScreen(state.projectsError && state.selectedProject === null ? {
          condition: "Projects unavailable", detail: state.projectsError, failed: true,
          action: "Retry", run: () => this.actions.retryConnection?.(),
        } : state.selectedProject === null ? {
          condition: "No project registered", action: "Add project", run: () => this.actions.addProject(),
        } : scopeToProject(state.sessions, state.selectedProject).length === 0 ? {
          condition: "No sessions", action: "New session", run: () => this.actions.newSession(),
        } : {
          condition: "Select a session", action: "Choose a session", run: () => this.railList.querySelector<HTMLElement>(".af-row")?.focus(),
        }),
      );
      return;
    }
    const chrome = terminalChrome({
      mailFocus: () => this.appControls.trigger,
      title: selected.title,
      placement: { detail: placementDetail(selected), remote: selected.placement?.kind === "remote" },
      copyLink: () => this.actions.copyLink(),
      handoff: () => this.actions.handoff(),
      proposal: () => this.actions.proposal(),
      find: () => this.actions.find?.(),
      newTab: (kind) => {
        if (this.appControls.trigger.getAttribute("aria-expanded") === "true") this.appControls.dismiss();
        this.actions.newTab(kind);
      },
      retry: () => this.actions.retryLimit(),
      markDelivered: () => this.actions.markDelivered(),
      clearAttention: () => this.actions.clearAttention(),
      closePane: () => this.actions.closePane?.(),
      fontSizeStep: (delta) => this.actions.stepTerminalFontSize(delta),
      voiceTarget: () => this.actions.voiceTarget?.() ?? null,
      photoTarget: () => this.actions.photoTarget?.() ?? null,
    });
    this.terminalChrome = chrome;
    this.headTitle = chrome.title;
    this.attentionChip = chrome.attention;
    this.retryBtn = chrome.retry;
    const retryAction = retryActionForSession(selected);
    this.retryKind = retryAction?.kind ?? null;
    patchRetryButton(chrome.retry, retryAction);
    this.deliverBtn = chrome.deliver;
    this.deliverVisible = markDeliveredActionForSession(selected) !== null;
    chrome.deliver.hidden = !this.deliverVisible;
    this.handoffBtn = chrome.handoff;
    this.handoffVisible = handoffActionVisible(selected);
    chrome.handoff.hidden = !this.handoffVisible;
    this.proposalBtn = chrome.proposal;
    this.proposalVisible = canProposal(selected);
    chrome.proposal.hidden = !this.proposalVisible;
    this.headActions = chrome.actions;
    this.headActionSig = "";
    const tabBar = chrome.tabs;
    this.tabBar = tabBar;
    // The drag source is wired ONCE here on the (stable) bar container via delegation,
    // not per button — so EVERY tab, including one created after load, is a drag source
    // by construction, with no per-button binding to forget on a re-render (#1737).
    this.attachTabDrag(tabBar);
    // ...and the bar is also a drop TARGET, for reordering (#1813). Same delegation,
    // same reason. See attachTabReorder for how this stays unambiguous against the
    // drag-to-split drop the panes wire.
    this.tabInsert = h("div", { class: "af-tab-insert" });
    this.tabInsert.hidden = true;
    this.tabInsert.setAttribute("aria-hidden", "true");
    this.attachTabReorder(tabBar);
    // Rename is delegated from the same stable container. The first click of a
    // double-click can activate an inactive tab and synchronously replace every
    // button; a listener owned by the old button cannot receive the final dblclick.
    this.attachTabRename(tabBar);
    // Both drags above are HTML5 drag-and-drop, which a finger cannot start. Same
    // delegation again, giving a finger the same two capabilities (#2899).
    this.attachTabTouchDrag(tabBar);
    // The strip already scrolls when it overflows; what it owed the user was the
    // SIGNAL (#6408). Same stable-container binding again: the cue classes follow
    // scroll position AND box width, so they resync on scroll, on render, and on
    // any resize — a viewport change, a pane split, or the phone composition
    // moving the bar between parents.
    this.attachTabOverflow(tabBar);

    const head = chrome.head;
    head.insertBefore(this.connNotice, chrome.attention.el);
    // Voice input lives in the app bar beside Keys (#8736); the phone
    // composition below moves it beside the attention chip.
    this.header.insertBefore(chrome.voice, this.appControls.el);
    // The phone's Add photo button (#8927) right after the microphone.
    this.header.insertBefore(chrome.photo, this.appControls.el);
    this.mountAnswered(chrome);
    this.mountMail(chrome);
    const warningText = sessionWarningText(selected);
    const archiveWarning = h("div", { class: "af-archive-warning", role: "status" }, warningText);
    archiveWarning.hidden = warningText === "";
    this.archiveWarning = archiveWarning;

    this.main.className = "af-main af-main-term";
    this.main.dataset.afTheme = currentMode();
    // The persistent terminal host is (re)mounted here; renderMain runs only on a
    // selection change, so this reparent is rare and never happens mid-type.
    if (warningText === "") {
      this.main.replaceChildren(head, this.termHost);
    } else {
      this.main.replaceChildren(head, archiveWarning, this.termHost);
    }
    this.questionPanel.mountBefore(this.termHost);
    this.sessionFirst = sessionFirstComposition([
      // Restore runs in reverse and inserts each node before its old next sibling,
      // so a node must be listed before the sibling that follows it.
      [chrome.title, this.header],
      [this.viewNav, this.appControls.panel], [this.projectSwitchWrap, this.appControls.panel],
      ...Array.from(this.appControls.panel.children, node => [node as HTMLElement, this.appControls.panel] as [HTMLElement, HTMLElement]),
      [chrome.tabs, this.appControls.panel], [chrome.newTabs, this.header], [this.connNotice, this.header], [chrome.attention.el, this.header], [chrome.voice, this.header], [chrome.photo, this.header], [chrome.answered.el, this.header], [chrome.mail.el, this.header],
      [chrome.retry, this.appControls.panel], [chrome.menu.panel, this.appControls.panel],
    ]);
    this.renderTabBar(state);
    this.patchMainHead(state);
  }

  /** Mounts the answered-questions button right after voice input, in both
   *  compositions (#8793). The disclosure's own click handler has toggled the
   *  list by the time this one runs; an opened list is filled then, never
   *  before. */
  private mountAnswered(chrome: Pick<ReturnType<typeof terminalChrome>, "answered">): void {
    this.header.insertBefore(chrome.answered.el, this.appControls.el);
    this.answeredSig = "";
    this.openQuestionIds = null;
    chrome.answered.trigger.addEventListener("click", () => {
      if (!chrome.answered.panel.hidden) this.fillAnswered();
    });
  }

  /** "Mail from agents" (#8235): each opening reads afresh from a lazy chunk. */
  private mountMail(chrome: Pick<ReturnType<typeof terminalChrome>, "mail" | "mailEntry">, load = loadMailList): void {
    const menu = chrome.mail;
    this.header.insertBefore(menu.el, this.appControls.el);
    let list: InstanceType<MailListModule["MailList"]> | null = null;
    // A session switch disposes (closes) this chrome, so "open" is the guard.
    const current = () => !menu.panel.hidden;
    const fill = () => {
      const repo = this.mailRepo;
      const token = this.actions.readToken?.() ?? null;
      if (repo === "" || token === null) return;
      const note = (text: string) => menu.panel.replaceChildren(h("p", { class: "af-answered-error" }, text));
      note("Loading…");
      load((m) => {
        list ??= new m.MailList(menu.panel);
        void list.open(repo, token, current);
      }, current, () => { if (current()) note("Could not load mail. Close and open this list to try again."); });
    };
    menu.trigger.addEventListener("click", () => { if (!menu.panel.hidden) fill(); });
    chrome.mailEntry.addEventListener("click", () => {
      this.appControls.close();
      menu.open();
      fill();
    });
  }

  /** No project, no mailbox: the mail button and entry show only with one. */
  private patchMail(repo: string): void {
    this.mailRepo = repo;
    if (this.terminalChrome) this.terminalChrome.mail.el.hidden = this.terminalChrome.mailEntry.hidden = repo === "";
  }

  /** Closes the answered list when an open question arrives that was not open
   *  at the last patch (#8793 review): an agent is waiting on it, and on a
   *  phone the open list covers its card completely. Only on that arrival —
   *  the list can still be opened while a question is pending. */
  private noteOpenQuestions(ids: readonly string[]): void {
    const before = this.openQuestionIds;
    this.openQuestionIds = new Set(ids);
    if (before === null || ids.every((id) => before.has(id))) return;
    const menu = this.terminalChrome?.answered;
    if (menu && !menu.panel.hidden) menu.close();
  }

  /** Shows the answered-questions button exactly while the selected session
   *  has history, keeps its label current, and refreshes its list while open
   *  when the history changed (#8793). It never opens the list itself. */
  private patchAnswered(history: AnsweredHistory | null): void {
    this.answeredHistory = history;
    const menu = this.terminalChrome?.answered;
    if (!menu) return;
    menu.el.hidden = history === null;
    if (history === null) {
      menu.close();
      menu.panel.replaceChildren();
      this.answeredSig = "";
      return;
    }
    const label = answeredLabel(history.total);
    if (menu.trigger.title !== label) {
      menu.trigger.title = label;
      menu.trigger.setAttribute("aria-label", label);
      menu.panel.setAttribute("aria-label", label);
    }
    if (!menu.panel.hidden && answeredSignature(history) !== this.answeredSig) this.fillAnswered();
  }

  private fillAnswered(): void {
    const menu = this.terminalChrome?.answered;
    const history = this.answeredHistory;
    if (!menu || !history) return;
    this.answeredSig = answeredSignature(history);
    void this.questionPanel.fillHistory(menu.panel, history);
  }

  /**
   * Ends an inline tab rename that is open in the bar, through the edit's OWN blur
   * path — the same one a click elsewhere takes, so Enter/blur/Escape keep their
   * single meaning and this adds no fourth way to leave an edit.
   *
   * Called by renderTabBar before it rebuilds; see the note there for why the rebuild
   * must not be the thing that evicts the input. Deliberately a blur() rather than a
   * direct remove: the edit owns whether an exit commits, and blurring lets it decide
   * exactly as it would for a click away.
   */
  private settleTabEdit(): void {
    // Scoped to the bar's own edit, and only while it holds focus — an unfocused input
    // has already been settled (Enter/Escape restore the button before their blur
    // lands), so there is nothing to end.
    const edit = this.tabBar?.querySelector<HTMLElement>(".af-tab-edit");
    if (edit && document.activeElement === edit) {
      edit.blur();
    }
  }

  /** (Re)builds the tab bar's buttons from the selected session's tabs, with the
   *  active tab highlighted. Rebuilds only the bar's children, so the sibling
   *  termHost — and the focused xterm in it — is never touched. */
  private renderTabBar(state: AppState): void {
    const bar = this.tabBar;
    if (!bar) {
      return;
    }
    const selected = selectedSession(state);
    if (!selected) {
      return;
    }
    // Settle an open inline rename BEFORE rebuilding, rather than letting
    // replaceChildren() evict its input. The input is a CHILD of this bar, and Chromium
    // fires the blur of a focused node it is removing while that node is STILL
    // connected — so the blur handler's own DOM restore (input.replaceWith(btn)) lands
    // in the middle of the child list replaceChildren is walking, and replaceChildren
    // then throws NotFoundError on a node that "is no longer a child". That aborts the
    // repaint half-done, leaving a bar holding stale buttons and no fresh ones. Blurring
    // here runs the identical commit path with the list quiescent, so the rebuild below
    // starts from a bar that only holds buttons. A no-op when no edit is open, and
    // (`done`) when the edit was already settled by Enter/Escape.
    this.settleTabEdit();
    const tabs = sessionTabs(selected);
    const canRename = canMutateTabRoster(selected);
    const canClose = canCloseTabs(selected);
    // The active index is clamped: a resync that shrank the list must not leave the
    // highlight (and the streamed tab) pointing past the end.
    const active = Math.min(Math.max(state.activeTab, 0), tabs.length - 1);
    // Which tabs are currently rendered in a pane (feat: split tabs), so the bar can
    // mark an already-open tab distinctly from the focused one.
    const shown = new Set(state.shownTabs);
    // The dragstart caches are NOT refreshed here: this render is gated on tabBarSig,
    // which ignores tab ids, so an id backfill would never reach them. update() syncs
    // them on every snapshot instead — see syncTabIdentityCaches (#1779).

    const children: HTMLElement[] = tabs.map((tab, i) =>
      tabButton(tab, i, i === active, shown.has(i), canRename, canClose, this.actions,
        () => this.openTab(i), () => this.closeTab(i), () => this.liveTabIdentity(i),
        (id) => {
          const at = this.currentTabIds.indexOf(id);
          if (at > 0) {
            this.closeTab(at);
          }
        },
        selected.id ?? ""),
    );
    const chrome = this.terminalChrome;
    if (chrome) {
      const unavailable = tabCreationUnavailableReason(selected);
      const offered = offeredNewTabKinds(selected);
      chrome.offerNewTabs(offered);
      chrome.docsShortcuts.replaceChildren(...docsShortcuts(tabs, (i) => this.openTab(i)));
      chrome.tabUnavailable.hidden = unavailable === null;
      chrome.tabUnavailable.textContent = unavailable ?? "";
      chrome.tabUnavailable.title = unavailable ?? "";
      if (unavailable !== null) chrome.tabUnavailable.setAttribute("aria-label", `New tab unavailable · ${unavailable}`);
    }
    // Replacing every child resets a horizontally scrolled bar to its left edge.
    // Preserve the stable container's viewport so activating an off-screen tab does
    // not snap the row — or move a different tab under the second half of a gesture.
    const scrollLeft = bar.scrollLeft;
    bar.replaceChildren(...children);
    // The insertion indicator is absolutely positioned and sits outside the tab flow,
    // so it simply rides along as a last child — but replaceChildren above just
    // detached it, so it has to go back. Re-hidden with it: the rebuild that dropped
    // it may well be the one that ENDED the drag it was drawn for.
    if (this.tabInsert) {
      this.tabInsert.hidden = true;
      bar.append(this.tabInsert);
    }
    bar.scrollLeft = scrollLeft;
    // Reveal the active tab when IT changed (new tab, digit key, another session), and
    // only then: the line above exists so a deliberate scroll survives a re-render (#6420).
    const sessionKey = selected.id ?? "";
    if (shouldRevealActive(this.lastRevealedActive, sessionKey, active)) {
      this.lastRevealedActive = activeRevealKey(sessionKey, active);
      const btn = children[active];
      if (btn) {
        const b = bar.getBoundingClientRect();
        const r = btn.getBoundingClientRect();
        bar.scrollLeft += scrollDeltaToReveal(b.left, b.right, r.left, r.right);
      }
    }
    // Rebuilding the bar detaches EVERY tab button — including the source of an
    // in-flight drag. A native dragend can't fire on a detached node, so the delegated
    // dragend (on the bar) would never run and the drag flag would stick, leaving the UI
    // in "dragging" mode (pane hints + drop overlay, both gated on the flag). Clear it
    // here so a drag that loses its source still ends cleanly. A no-op when idle.
    document.body.classList.remove("af-dragging-tab");
    this.dragFromIndex = null;
    // Record the signature this render represents, so update() skips a rebuild until
    // the bar's inputs actually change again.
    this.lastTabBarSig = tabBarSig(state);
    // The rebuild changed which tabs exist (and possibly the scroll position the
    // reveal set), so the edge cues are restated now — scroll/resize keep them
    // honest between renders.
    this.syncTabOverflow();
  }

  /** Wires the tab bar as a DRAG SOURCE via event DELEGATION on the (stable) bar
   *  container. Binding once here — rather than per button in tabButton — means every
   *  tab is a drag source no matter when it was created, and a bar re-render can't drop
   *  the wiring for a subset of tabs (#1737 follow-up). dragstart reads the grabbed
   *  tab's index from its data-tab-index and stamps the payload: the index PLUS a
   *  snapshot of the live tab identities, so the drop cancels if the tab set changed
   *  mid-drag (split.ts). The body flag lets panes show drop hints. */
  private attachTabDrag(bar: HTMLElement): void {
    bar.addEventListener("dragstart", (e) => {
      const btn = (e.target as HTMLElement | null)?.closest<HTMLElement>(".af-tab");
      if (!btn || !bar.contains(btn) || !e.dataTransfer) {
        return;
      }
      const index = Number(btn.dataset.tabIndex);
      if (!Number.isInteger(index)) {
        return;
      }
      // Stamp the dragged tab's STABLE id (#1738) so the drop resolves it to the
      // tab's CURRENT ordinal — correct even if a concurrent client reordered/closed
      // tabs mid-drag. index + the identity snapshot ride along as a legacy fallback
      // for a tab without an id (pre-#1738 record). The id comes from the REAL-id
      // list, so a tab without one stamps "" and the drop takes the guarded legacy
      // branch rather than trusting a synthesized identity (#1779).
      const id = this.currentTabRealIds[index] ?? "";
      e.dataTransfer.setData(TAB_DND_MIME, JSON.stringify({ id, index, tabs: this.currentTabIds }));
      e.dataTransfer.effectAllowed = "move";
      document.body.classList.add("af-dragging-tab");
      // Remembered for the bar's own dragover, which cannot read the payload it just
      // stamped (#1813) — see dragFromIndex.
      this.dragFromIndex = index;
    });
    bar.addEventListener("dragend", () => {
      document.body.classList.remove("af-dragging-tab");
      this.dragFromIndex = null;
      this.hideTabInsert();
    });
  }

  /**
   * Makes a tab draggable by FINGER: long-press to pick it up, drag to reorder it in
   * the bar or onto a pane to split, release to land it (#2899).
   *
   * Both capabilities were HTML5 drag-and-drop only, which does not start from a
   * finger — Chrome on Android never fires `dragstart` for touch, Safari's support is
   * narrow and version-dependent — while every tab still advertised `draggable=true`.
   * So the gesture was offered and silently declined: no movement, no indicator, no
   * message. This is the #2787 shape, and the fix is the gesture, not a hint.
   *
   * The pick-up is a HOLD, and that is load-bearing. A horizontal finger drag on this
   * bar is genuinely ambiguous — it is also how an overflowed bar is scrolled — so
   * until the hold completes the finger belongs to the browser and any travel past
   * slop hands it back for good (tabtouch.ts). Only once the tab is picked up does
   * this suspend scrolling, and only on the bar.
   *
   * Everything after the pick-up reuses the mouse path rather than reimplementing it:
   * the same insertion math (tabreorder.ts), the same indicator (showTabInsert), the
   * same pane drop body (split.ts applyTabDrop, via the actions). The one thing a
   * finger needs that a mouse gets free is hit-testing — there is no `dragover` to
   * say which pane it is over — which is what paneDropHintAt/dropTabOnPaneAt supply.
   */
  private attachTabTouchDrag(bar: HTMLElement): void {
    interface TabPress {
      id: number;
      index: number;
      x: number;
      y: number;
      timer: number | null;
      held: boolean;
      /** The drag payload, built at POINTERDOWN exactly as dragstart builds it. Built
       *  here rather than at release because another client reordering or closing tabs
       *  mid-drag moves what sits at the pick-up ordinal: reading the id at release
       *  would name whichever tab now occupies that index and defeat the very
       *  resolveDragTab guard the mouse path relies on (Codex P1 on #2901). */
      drag: DragPayload;
    }
    let press: TabPress | null = null;

    const release = (): void => {
      if (press === null) {
        return;
      }
      if (press.timer !== null) {
        window.clearTimeout(press.timer);
      }
      if (press.held) {
        bar.classList.remove("af-tabbar-dragging");
        document.body.classList.remove("af-dragging-tab");
        this.hideTabInsert();
        this.actions.clearPaneDropHint();
      }
      if (bar.hasPointerCapture(press.id)) {
        bar.releasePointerCapture(press.id);
      }
      press = null;
    };

    const pickUp = (): void => {
      if (!press) {
        return;
      }
      press.held = true;
      press.timer = null;
      // Suspend the bar's own scrolling for the life of the drag ONLY. Set now rather
      // than up front so a finger that turns out to be scrolling never meets a bar
      // that will not scroll. touch-action alone cannot stop a gesture already in
      // flight, which is what the touchmove guard below is for.
      bar.classList.add("af-tabbar-dragging");
      // The pane drop overlays are gated on this body flag (styles.css
      // `.af-dragging-tab .af-drop-overlay.af-drop-show`), which only the MOUSE
      // dragstart used to set — so a finger dragging onto a pane got no visible split
      // target at all (Codex on #2901).
      document.body.classList.add("af-dragging-tab");
      this.showTabInsert(bar, press.x);
    };

    bar.addEventListener(
      "pointerdown",
      (e: PointerEvent) => {
        // Mouse and pen keep real drag-and-drop; this is the finger's path only.
        if (e.pointerType === "mouse" || e.pointerType === "pen") {
          return;
        }
        if (press?.held) {
          return; // a drag is already in flight; a second finger must not hijack it
        }
        // The × owns its whole press on touch exactly as it does on mouse (its
        // mousedown preventDefault suppresses dragstart there): a press that
        // begins on .af-tab-close must never arm the long-press pick-up, or a
        // held touch on the × lifts the tab into a reorder/pane-split and the
        // close confirm never opens (#6937 parity with #2899).
        if (e.target instanceof Element && e.target.closest<HTMLElement>(".af-tab-close")) {
          return;
        }
        const btn = e.target instanceof Element ? e.target.closest<HTMLElement>(".af-tab") : null;
        if (!btn || !bar.contains(btn)) {
          return;
        }
        const index = Number(btn.dataset.tabIndex);
        if (!Number.isInteger(index)) {
          return;
        }
        release();
        press = {
          id: e.pointerId,
          index,
          x: e.clientX,
          y: e.clientY,
          timer: window.setTimeout(pickUp, TAB_PRESS_LIMITS.holdMs),
          held: false,
          drag: { id: this.currentTabRealIds[index] ?? "", index, tabs: this.currentTabIds },
        };
        // Capture on the STABLE bar, not on the tab button the browser would implicitly
        // capture. A roster change mid-drag detaches that button, and the delegated
        // listeners below would then stop receiving the gesture — stranding the drag
        // and leaving the bar's scroll suppressed (Codex on #2901).
        try {
          bar.setPointerCapture(e.pointerId);
        } catch {
          // A pointer that has already ended cannot be captured; the press is harmless.
        }
      },
      { passive: true },
    );

    bar.addEventListener("pointermove", (e: PointerEvent) => {
      if (!press || e.pointerId !== press.id) {
        return;
      }
      if (!press.held) {
        // Still deciding. Any real travel means the finger is scrolling the bar.
        if (tabPressVerdict({ heldMs: 0, movedPx: pressDistance(press.x, press.y, e.clientX, e.clientY) }, TAB_PRESS_LIMITS) === "abandon") {
          release();
        }
        return;
      }
      // Picked up: this gesture is ours, so stop the page reacting to it as a scroll.
      e.preventDefault();
      // Three regions, mirroring the pointerup drop decision below: a pane shows its
      // split zone, the bar shows its insertion gap, and anywhere else (the header,
      // appbar controls, or empty space) shows nothing — a release there is a cancel,
      // so the indicator must not track a finger that is no longer over the bar. The
      // verdict lives in tabtouch.ts for the same reason `tabPressVerdict` does. The
      // pane hit-test shows its hint as a side effect, so it runs only when the pointer
      // is off the bar (short-circuit), exactly as before.
      const hit = document.elementFromPoint(e.clientX, e.clientY);
      const overBar = bar.contains(hit);
      const overPane = !overBar && this.actions.paneDropHintAt(e.clientX, e.clientY);
      if (tabDragFeedbackRegion(overBar, overPane) === "bar") {
        this.showTabInsert(bar, e.clientX);
      } else {
        this.hideTabInsert();
      }
    });

    bar.addEventListener("pointerup", (e: PointerEvent) => {
      if (!press || e.pointerId !== press.id) {
        return;
      }
      const held = press.held;
      const drag = press.drag;
      const x = e.clientX;
      const y = e.clientY;
      release();
      if (!held) {
        return; // a tap: the button's own click handler owns it
      }
      if (!bar.contains(document.elementFromPoint(x, y)) && this.dropTabOnPaneAt(x, y, drag)) {
        return; // landed in a pane: split or replaced
      }
      // Outside the bar is a CANCEL. The mouse path only reorders when the drop lands
      // on the bar itself; feeding any other release point into the insertion math
      // would let a release over the header — or empty space — silently move a tab
      // (Codex on #2901).
      const r = bar.getBoundingClientRect();
      if (x < r.left || x > r.right || y < r.top || y > r.bottom) {
        return;
      }
      // Re-resolve the tab by its STABLE id rather than trusting the index captured at
      // pointerdown. The bar rebuilds on every snapshot, so another client reordering
      // or closing a tab mid-drag would otherwise move whatever now sits at that
      // ordinal. Same resolution the mouse drop uses — one rule, not two.
      const source = this.resolveBarDragPayload(drag);
      if (source === null) {
        return; // the tab is gone, or the roster changed under the drag
      }
      const to = reorderTargetIndex(source, insertionIndexAt(tabCenters(bar), x));
      if (to === null) {
        // The pinned agent tab, or a release where the tab already sits. Only the
        // first is worth explaining, and it is the one a user will retry.
        if (source === 0) {
          this.actions.notice(TAB_PINNED_NOTICE);
        }
        return;
      }
      this.actions.reorderTab(source, to);
    });

    // touch-action is latched when the gesture BEGINS, so adding a class at pick-up
    // cannot stop the browser panning this finger — it would claim the drag for the
    // bar's horizontal scroll and cancel the pointer, and the tab would never land
    // (Codex on #2901). preventDefault on touchmove is the mechanism that does work,
    // and it is safe to apply only while a tab is actually picked up: no scroll has
    // begun yet, because the pick-up required the finger to stay still.
    bar.addEventListener(
      "touchmove",
      (e: TouchEvent) => {
        if (press?.held) {
          e.preventDefault();
        }
      },
      { passive: false },
    );

    // pointercancel only — NOT pointerleave. A touch pointer is implicitly captured by
    // the element that took the pointerdown, so a finger dragging toward a PANE leaves
    // the bar's bounds while the gesture is still very much alive; releasing on leave
    // would cancel exactly the drag-to-split this exists to enable. Capture also
    // guarantees the pointerup lands here, so there is no state to leak.
    bar.addEventListener("pointercancel", release, { passive: true });
  }

  /** Binds the overflow cue (#6408) once per bar element: a scroll handler for
   *  position changes and a ResizeObserver for box changes that move no
   *  scrollbar — a viewport resize, a pane split, or the phone composition
   *  reparenting the bar. Called from renderMain with the other one-time wiring;
   *  renderMain rebuilds the chrome per selection, so the previous observer is
   *  released before the new bar is watched. */
  private attachTabOverflow(bar: HTMLElement): void {
    bar.addEventListener("scroll", () => this.syncTabOverflow(), { passive: true });
    this.tabOverflowRO?.disconnect();
    this.tabOverflowRO = null;
    if (typeof ResizeObserver === "function") {
      this.tabOverflowRO = new ResizeObserver(() => this.syncTabOverflow());
      this.tabOverflowRO.observe(bar);
    }
  }

  /** Re-derives which strip edges still hide tabs and restates the cue classes.
   *  Writes are guarded so an unchanged answer emits no DOM write — the same
   *  steady-state-mutation rule the rail rove obeys (the perf gate counts them). */
  private syncTabOverflow(): void {
    const bar = this.tabBar;
    if (!bar) {
      return;
    }
    const { left, right } = tabOverflowFlags(bar.scrollLeft, bar.clientWidth, bar.scrollWidth);
    if (bar.classList.contains("af-tabbar-more-left") !== left) {
      bar.classList.toggle("af-tabbar-more-left", left);
    }
    if (bar.classList.contains("af-tabbar-more-right") !== right) {
      bar.classList.toggle("af-tabbar-more-right", right);
    }
  }

  /** Owns inline rename on the stable bar rather than on an individual button.
   *  Activating an inactive tab rebuilds the buttons synchronously on the first
   *  click of a double-click. Depending on geometry, Chromium may then target the
   *  second click at the replacement button or at the gap it moved away from, and
   *  may emit no useful dblclick at all. Capture the first click's stable identity,
   *  then consume click #2 before its button handler can rebuild again. This makes
   *  the intended tab — not a transient DOM node or coordinate — own the gesture. */
  private attachTabRename(bar: HTMLElement): void {
    let firstIdentity: string | null = null;
    bar.addEventListener(
      "click",
      (e) => {
        const target = e.target instanceof Element ? e.target.closest<HTMLElement>(".af-tab") : null;
        const button = target && bar.contains(target) ? target : null;
        const targetIntent = button ? tabRenameIntents.get(button) : undefined;

        if (e.detail === 1) {
          firstIdentity = targetIntent?.identity() ?? null;
          return;
        }
        if (e.detail !== 2) {
          firstIdentity = null;
          return;
        }

        const intendedIdentity = firstIdentity;
        firstIdentity = null;
        if (!intendedIdentity) {
          return;
        }

        // `detail === 2` is the browser's declaration that this is one multi-click
        // gesture. Its DOM target is not authoritative: rebuilding an overflowed bar
        // can reset scroll between the two clicks, putting an entirely different tab
        // under the unchanged pointer. Resolve the CURRENT button from the FIRST
        // click's identity, so the visual jump cannot turn rename into a second tab
        // selection or rename the neighbour that happened to move underneath it.
        const current = barTabs(bar).find(
          (candidate) => tabRenameIntents.get(candidate)?.identity() === intendedIdentity,
        );
        const intent = current ? tabRenameIntents.get(current) : undefined;
        if (!intent) {
          return;
        }

        // The first click already selected the tab. Stop the second click before its
        // ordinary openTab handler can replace the button whose edit is opening.
        e.preventDefault();
        e.stopPropagation();
        intent.begin();
      },
      { capture: true },
    );
  }

  /**
   * Wires the tab bar as a drop TARGET, for reordering tabs within it (#1813).
   *
   * The gesture is disambiguated from drag-to-split by WHERE the drag is released,
   * and the two regions are disjoint DOM subtrees that never overlap: the bar sits
   * inside the header, which is a sibling of the terminal host, and every split drop
   * handler is bound inside a .af-pane within that host (split.ts
   * wireDrop). A drag released over the strip reorders; over a pane it splits or
   * replaces. Neither handler can see the other's event — there is no shared
   * ancestor between them below <main>, so no bubbling to suppress and no
   * coordinate test to get wrong. That is also why the agent tab stays draggable:
   * it can't be reordered, but dragging it into a pane to split is the oldest
   * gesture the feature has, and pinning it at the DROP rather than the source
   * keeps that working.
   */
  private attachTabReorder(bar: HTMLElement): void {
    const isTabDrag = (e: DragEvent): boolean => e.dataTransfer?.types.includes(TAB_DND_MIME) ?? false;
    bar.addEventListener("dragover", (e: DragEvent) => {
      // The pinned agent tab is refused HERE, by declining to be a drop target at
      // all: no preventDefault means no drop event fires, so the browser shows a
      // "no drop" cursor and the gesture reads as impossible rather than as a
      // silently-ignored one. Dragging it onto a PANE is unaffected.
      if (!isTabDrag(e) || this.dragFromIndex === 0) {
        return;
      }
      e.preventDefault(); // allow the drop
      if (e.dataTransfer) {
        e.dataTransfer.dropEffect = "move";
      }
      this.showTabInsert(bar, e.clientX);
    });
    bar.addEventListener("dragleave", (e: DragEvent) => {
      // Ignore leave events that only cross into a child of the bar (a tab button).
      const to = e.relatedTarget as Node | null;
      if (to && bar.contains(to)) {
        return;
      }
      this.hideTabInsert();
    });
    bar.addEventListener("drop", (e: DragEvent) => {
      if (!isTabDrag(e)) {
        return;
      }
      e.preventDefault();
      this.hideTabInsert();
      const from = this.resolveBarDrag(e.dataTransfer?.getData(TAB_DND_MIME));
      if (from === null) {
        return;
      }
      const to = reorderTargetIndex(from, insertionIndexAt(tabCenters(bar), e.clientX));
      if (to === null) {
        return; // the agent tab, or a drop where the tab already sits
      }
      this.actions.reorderTab(from, to);
    });
  }

  /** The dragged tab's CURRENT ordinal, or null to ignore the drop. Resolves the
   *  payload by stable id exactly as a pane drop does (layout.ts resolveDragTab), so
   *  a tab closed or reordered by another client mid-drag cancels rather than moving
   *  whatever now sits at the drag-time index. */
  private resolveBarDrag(raw: string | undefined): number | null {
    if (!raw) {
      return null;
    }
    let drag: { id?: string; index: number; tabs: string[] };
    try {
      drag = JSON.parse(raw) as { id?: string; index: number; tabs: string[] };
    } catch {
      return null;
    }
    if (typeof drag.index !== "number" || !Array.isArray(drag.tabs)) {
      return null;
    }
    return this.resolveBarDragPayload(drag);
  }

  /** The identity resolution itself, for a payload already in hand — the touch drag
   *  builds its payload directly rather than round-tripping it through a dataTransfer
   *  string, and must resolve it by exactly the same rule. */
  private resolveBarDragPayload(drag: DragPayload): number | null {
    return resolveDragTab(drag, this.currentTabRealIds, this.currentTabIds, this.currentTabIds.length);
  }

  /** Draws the insertion indicator in the gap a drop at `clientX` would land in. */
  private showTabInsert(bar: HTMLElement, clientX: number): void {
    const marker = this.tabInsert;
    const tabs = barTabs(bar);
    if (!marker || tabs.length === 0) {
      return;
    }
    const at = insertionIndexAt(tabCenters(bar), clientX);
    // The gap's left edge: the next tab's left, or — for the gap past the end — the
    // last tab's right. Converted into the bar's own coordinates (its border box is
    // the marker's containing block) and offset by any horizontal scroll.
    const edge =
      at < tabs.length
        ? (tabs[at]?.getBoundingClientRect().left ?? 0)
        : (tabs[tabs.length - 1]?.getBoundingClientRect().right ?? 0);
    marker.style.left = `${edge - bar.getBoundingClientRect().left + bar.scrollLeft}px`;
    marker.hidden = false;
  }

  private hideTabInsert(): void {
    if (this.tabInsert) {
      this.tabInsert.hidden = true;
    }
  }

  /** The "Reconnecting…" state (#6430): drawn once a socket has been down for the
   *  grace period (a blink of reconnect stays invisible), with the time of the next
   *  attempt, and cleared on reconnect. Static glyph plus words, so reduced motion
   *  needs no fallback. The 1s tick runs only while a drop is in progress. */
  private patchConnection(state: AppState): void {
    this.connState = state;
    const down = isDown(connectionInput(state));
    if (!down) {
      this.connDownSince = null;
    } else if (this.connDownSince === null) {
      this.connDownSince = Date.now();
    }
    this.renderConnection();
    if (down && this.connTimer === null) {
      this.connTimer = window.setInterval(() => this.renderConnection(), 1000);
    } else if (!down && this.connTimer !== null) {
      window.clearInterval(this.connTimer);
      this.connTimer = null;
    }
  }

  private renderConnection(): void {
    const state = this.connState;
    const notice = state ? connectionNotice(connectionInput(state), this.connDownSince, Date.now()) : null;
    const words = notice ? connectionWords(notice) : null;
    this.connNotice.hidden = !words;
    this.railConn.hidden = !words;
    if (!words) return;
    this.connRetry.textContent = words.retry ? ` ${words.retry.replace("retry in ", "")}` : "";
    this.connNotice.setAttribute("aria-label", words.full);
    this.connNotice.title = words.full;
    if (this.railConn.textContent !== words.full) this.railConn.textContent = words.full;
  }

  /** Surface other sessions' attention requests without opening the drawer: a count
   *  on the toggle, the state in words on the toggle's label and at the top of the
   *  drawer (#6405). Words, not hover: a touch screen has no hover. */
  private patchNavAttention(state: AppState): void {
    const scoped = scopeToProject(state.sessions, state.selectedProject);
    const count = otherAttentionCount(scoped, selectedSession(state)?.id ?? null);
    const words = attentionWords(count);
    this.navBadge.hidden = count === 0;
    if (this.navBadge.textContent !== String(count)) this.navBadge.textContent = count ? String(count) : "";
    this.navToggle.setAttribute("aria-label", words ? `Toggle sessions, ${words}` : "Toggle sessions");
    this.navToggle.toggleAttribute("data-attention", count > 0);
    this.railAttention.hidden = count === 0;
    if (this.railAttention.textContent !== words) this.railAttention.textContent = words;
  }

  private patchMainHead(state: AppState): void {
    const selected = selectedSession(state);
    if (!selected || !this.headTitle) {
      return;
    }
    applyTerminalTitle(this.headTitle, selected.title);
    if (this.terminalChrome) applyTerminalPlacement(this.terminalChrome.placement, placementDetail(selected), selected.placement?.kind === "remote");
    if (this.terminalChrome) {
      this.terminalChrome.closePane.hidden = state.paneCount < 2;
    }
    this.attentionChip?.patch(hasAttention(selected), attentionReason(selected), selected.attention !== undefined);
    const warningText = sessionWarningText(selected);
    if (this.archiveWarning) {
      if (this.archiveWarning.textContent !== warningText) {
        this.archiveWarning.textContent = warningText;
      }
      this.archiveWarning.hidden = warningText === "";
      if (warningText === "") {
        this.archiveWarning.remove();
      } else if (!this.archiveWarning.isConnected) {
        this.main.insertBefore(this.archiveWarning, this.termHost);
      }
    }
    const open = (state.questions ?? []).filter((e) => e.sessionId === selected.id);
    this.questionPanel.update(open);
    this.noteOpenQuestions(open.map((e) => e.view.id));
    const answered = state.answered;
    this.patchAnswered(answered && answered.sessionId === selected.id && answered.total > 0 ? answered : null);
    this.patchMail(selected.worktree?.repo_path ?? "");
    // The terminal's connection state is published without being drawn, for the same
    // reason as the event stream above (#2458): the pane header no longer shows
    // "Live · master", but the status still has to be observable for the selftests
    // that wait on a real attach rather than on a sleep.
    this.main.dataset.termStatus = state.termStatus;

    this.patchHeadActions(state, selected);

    // Flip the selected rail row's lifecycle glyph + accessible verb when the
    // daemon-owned action changes without a selection change (#1932, #2186, #2234).
    // A fresh Snapshot usually rebuilds the rail too, but this patch keeps the
    // same-selection path correct without relying on that incidental repaint.
    const nowAction = selected.lifecycle_action ?? null;
    if (this.lifecycleBtn && nowAction && nowAction !== this.lifecycleAction) {
      this.patchLifecycleButton(this.lifecycleBtn, nowAction, selected.title);
      this.lifecycleAction = nowAction;
    }

    // Patch Retry as the selected session enters/leaves a limit wall or retains an
    // ambiguous handoff mission. Either transition can happen without a selection
    // change, so deciding once in renderMain would strand the recovery action.
    const retryAction = retryActionForSession(selected);
    const retryKind = retryAction?.kind ?? null;
    if (this.retryBtn && retryKind !== this.retryKind) {
      this.retryKind = retryKind;
      patchRetryButton(this.retryBtn, retryAction);
    }

    // Show/hide Mark delivered as the selected session's pending mission becomes
    // (or stops being) confirmable without a selection change (#4429) — the same
    // in-place path Retry above uses, for the same reason.
    const nowDeliver = markDeliveredActionForSession(selected) !== null;
    if (this.deliverBtn && nowDeliver !== this.deliverVisible) {
      this.deliverVisible = nowDeliver;
      this.deliverBtn.hidden = !nowDeliver;
    }

    // Show/hide Handoff as the selected session becomes (or stops being)
    // handoff-capable without a selection change (#2013): a fresh session finishing
    // startup, or one archived/killed from another client, flips can_handoff while it
    // stays selected — the same in-place path Retry above uses, for the same reason.
    const nowHandoff = handoffActionVisible(selected);
    if (this.handoffBtn && nowHandoff !== this.handoffVisible) {
      this.handoffVisible = nowHandoff;
      this.handoffBtn.hidden = !nowHandoff;
    }

    // Same in-place treatment as Handoff for Proposal (#6753): archiving or
    // re-hosting the selected session from another client flips proposal
    // reachability without a selection change.
    const nowProposal = canProposal(selected);
    if (this.proposalBtn && nowProposal !== this.proposalVisible) {
      this.proposalVisible = nowProposal;
      this.proposalBtn.hidden = !nowProposal;
    }
  }

  /** Keeps management reachable when the selected session's rail row is filtered
   *  out, and only then. Capability and row visibility are both positive evidence:
   *  malformed/inert projections gain no controls, while a visible row remains the
   *  sole action surface. */
  private patchHeadActions(state: AppState, selected: SessionData): void {
    const host = this.headActions;
    if (!host) {
      return;
    }
    const managed = isActionableSession(selected) || isKillableSession(selected) ? selected : null;
    // The drawn rows: a row folded away has no menu either (#8906).
    const rowVisible = railTree(state).some((t) => t.session.id === selected.id);
    if (!managed || rowVisible) {
      if (this.headActionSig !== "") {
        host.replaceChildren();
        this.headActionSig = "";
      }
      host.hidden = true;
      return;
    }

    const sig = JSON.stringify([
      managed.id,
      managed.title,
      managed.lifecycle_action ?? null,
      managed.can_kill === true,
      this.pendingRestores?.has(managed.id) === true,
    ]);
    if (sig !== this.headActionSig) {
      host.replaceChildren(...this.sessionActionButtons(managed, "head"));
      this.headActionSig = sig;
    }
    host.hidden = false;
  }
}

/** The product name, and the browser-tab title when there is nothing to qualify it. */
const APP_NAME = "Agent Factory";

/**
 * The browser-tab title for a state: "‹session› — ‹project› · Agent Factory" while a
 * session is selected, degrading to "‹project› · Agent Factory" when only a project is
 * scoped and to the bare app name when neither is. It reads the SELECTED session's own
 * repo root rather than the scoped project, so the title always names the project the
 * session actually lives in.
 *
 * Pure (state in, string out) and exported so it is unit-testable without a DOM;
 * AppShell.syncDocumentTitle owns the assignment.
 */
export function documentTitle(state: AppState): string {
  const sel = selectedSession(state);
  const root = sel?.worktree?.repo_path ?? state.selectedProject;
  const parts: string[] = [];
  if (sel && sel.title !== "") {
    parts.push(sel.title);
  }
  if (root) {
    parts.push(projectName(root));
  }
  const lead = parts.join(" — ");
  return lead === "" ? APP_NAME : `${lead} · ${APP_NAME}`;
}

/** The currently selected session row, or null. */
function selectedSession(state: AppState): SessionData | null {
  return state.selectedId ? (state.sessions.find((s) => s.id === state.selectedId) ?? null) : null;
}

/** A signature of everything the tab BAR draws for the selected session: which session
 *  it is, the ordered tabs (kind + name), the active index, the shown-in-a-pane set, and
 *  whether tabs are manageable (the create explanation / × affordances). The bar is rebuilt ONLY when
 *  this changes (ui update()), so an unrelated session-status snapshot — a rail event
 *  that leaves the tab list, highlight, and split layout alone — no longer
 *  replaceChildren()es the bar. That churn was the real cause of "a freshly-created tab
 *  can't be dragged": a new terminal tab's shell flaps status right after creation, and
 *  each snapshot destroyed the button the user had just grabbed, aborting the native
 *  HTML5 drag mid-gesture (#1737 follow-up).
 *
 *  Encoded with JSON.stringify over a STRUCTURED tuple, not a delimiter-joined string:
 *  a tab name containing a separator character must not be able to collide two distinct
 *  tab sets into the same signature and suppress a required rebuild. Exported for unit
 *  coverage.
 *
 *  THE PREMISE, stated because it is not this file's to enforce: the ordered [kind, name]
 *  list is a faithful key only because the daemon refuses to mint two tabs with the same
 *  name in one session (session/tab_names.go — uniqueShellName, "shell" → "shell-2";
 *  uniqueTabNameExcluding, "dup" → "dup-2"). That is what lets tab IDs stay OUT of this
 *  signature, which they must: adding them would rebuild the bar on an id backfill and
 *  reintroduce the #1737 drag-destroying churn above (the drag caches are synced outside
 *  this gate instead — see syncTabIdentityCaches). It is also what keeps every CAPTURED
 *  ordinal in the bar honest — tabButton's closeTab(index)/openTab(index), attachTabDrag's
 *  dragFromIndex, liveTabIdentity(index) — since a unique name means any permutation
 *  necessarily moves a [kind, name] and rebuilds the button. Were duplicate names ever to
 *  become representable (a daemon rule change, or tabLabel teaching a new kind to render
 *  `name`), a swap of two such tabs would be invisible here: no rebuild, and every one of
 *  those ordinals silently acts on the WRONG tab, with no error and no failing test.
 *  Whoever changes that rule owes this signature the id back, and #1737 a new answer. */
export function tabBarSig(state: AppState): string {
  const selected = selectedSession(state);
  if (!selected) {
    return "";
  }
  const tabs = sessionTabs(selected);
  const active = Math.min(Math.max(state.activeTab, 0), tabs.length - 1);
  // Every verdict that changes what the bar renders belongs in the sig, or a
  // session whose close-ability changed keeps a stale bar (#1809's lesson).
  const canRename = canMutateTabRoster(selected);
  const canClose = canCloseTabs(selected);
  const createReason = tabCreationUnavailableReason(selected);
  // The MENU's kinds, not just whether creation is available at all. Two snapshots
  // can both allow something — so createReason is null in each — while swapping
  // WHICH kind is allowed, and every other value here stays equal. The bar would
  // then not rebuild and the menu would keep offering the kind that just became
  // refused while omitting the one that just became available.
  const creatable = NEW_TAB_MENU_KINDS.filter((kind) => canCreateTabKind(selected, kind));
  const shown = [...new Set(state.shownTabs)].sort((a, b) => a - b);
  return JSON.stringify([
    selected.id ?? "",
    tabs.map((t) => [t.kind, t.name, t.exit != null]),
    active,
    shown,
    canRename,
    canClose,
    createReason,
    creatable,
  ]);
}

/** The bar's tab buttons in render order. Excludes the + button and the insertion
 *  indicator, which are children of the bar but not tabs. */
function barTabs(bar: HTMLElement): HTMLElement[] {
  return [...bar.querySelectorAll<HTMLElement>(".af-tab")];
}

/** The rename intent captured by each currently rendered tab button. The stable bar
 *  carries a double-click across a button replacement by matching these identities;
 *  WeakMap ownership means detached buttons and their stale captures disappear
 *  together. */
const tabRenameIntents = new WeakMap<HTMLElement, { identity: () => string; begin: () => void }>();

/** Each tab's horizontal centre, in viewport px — the geometry the pure insertion
 *  math takes (tabreorder.ts). Measured rather than derived: tab widths vary with
 *  their labels, and a bar can scroll. */
function tabCenters(bar: HTMLElement): number[] {
  return barTabs(bar).map((t) => {
    const r = t.getBoundingClientRect();
    return r.left + r.width / 2;
  });
}

/** One tab-bar button: its label, an active-state highlight, a "shown in a pane"
 *  marker, and — for a closable (non-agent) tab of a tab-managed session — a × that
 *  closes it. Clicking the button points the focused pane at the tab AND attaches
 *  (like a session-row click); clicking the × closes the tab without attaching
 *  (stopPropagation so it isn't also a switch).
 *
 *  The button is also a DRAG SOURCE (feat: drag-and-drop split tabs): dragging it
 *  onto a pane edge splits that pane with this tab; onto a pane center replaces it.
 *  It carries draggable=true plus its index in data-tab-index; the actual dragstart is
 *  handled once, via delegation, on the bar container (AppShell.attachTabDrag) so a tab
 *  created after load is a drag source with no per-button rebinding (#1737). */
function tabButton(
  tab: { id?: string; name: string; kind: number; exit?: TabExitData | null },
  index: number,
  active: boolean,
  shown: boolean,
  canRename: boolean,
  canClose: boolean,
  actions: Actions,
  openTab: () => void,
  closeTab: () => void,
  /** This tab's identity as of the LATEST snapshot — see AppShell.liveTabIdentity.
   *  A getter rather than a value because this button outlives the render that built
   *  it: it is called when a GESTURE fires, so the identity is the one the roster the
   *  user is looking at carries, not the one `tab` happened to be stamped with. */
  liveIdentity: () => string,
  /** Closes a tab by IDENTITY, resolving it against the CURRENT roster — the
   *  press-capture guard's path. Its gesture can span a roster rebuild (another
   *  client closes or reorders tabs between down and up), where this button's
   *  bound ordinal would name whichever tab has since moved into the slot —
   *  the same reason closeSessionTab re-resolves its target while the modal is
   *  open. A resolution that comes up empty means the pressed tab is already
   *  gone, and the close refuses rather than guessing at a neighbour. */
  closeTabByIdentity: (id: string) => void,
  /** The selected session's id as of THIS render — a value, not a getter, precisely
   *  because it must be the session the edit OPENS on: the bar is rebuilt whenever the
   *  selection changes (a new tab set, a new signature), so a button only ever belongs
   *  to the session selected when it was built. Carried into an inline rename so its
   *  commit can tell a vanished tab from the user's own session switch. */
  selectedSessionId: string,
): HTMLElement {
  // A SHELL tab with a recorded exit owns a dead pane (#7944): the strip dims
  // it the same way the TUI tree marks the row " · dead", so the strip reads
  // dead before the pane it points at is even looked at. Shell kind only —
  // process tabs keep their master's rendering (the pane itself shows "Pane
  // is dead").
  const deadShell = tab.exit != null && tab.kind === TabKind.Shell;
  const cls = `af-tab${active ? " af-tab-active" : ""}${shown && !active ? " af-tab-shown" : ""}${deadShell ? " af-tab-dead" : ""}`;
  const btn = h("button", { type: "button", class: cls, draggable: true });
  btn.setAttribute("role", "tab");
  btn.setAttribute("aria-selected", active ? "true" : "false");
  // The index the delegated dragstart reads to build the drag payload.
  btn.dataset.tabIndex = String(index);
  // The kind icon (#1813), a DECORATIVE sibling of the label rather than part of
  // its text: the pane headers render the very same icon+label pair from the very
  // same two functions, so the two surfaces agree by construction — but keeping the
  // icon out of .af-tab-label leaves that node's text the bare label, which is what
  // both the bar's own aria-selected semantics and every existing label assertion
  // read. tabDisplayLabel() supplies the plain-text title without leaking an icon
  // name into the accessible surface.
  btn.append(icon(tabIcon(tab.kind), "af-tab-glyph"), h("span", { class: "af-tab-label" }, tabLabel(tab)));
  btn.addEventListener("click", openTab);
  // Rename-in-place (#1813), offered ONLY where a name is actually rendered: an
  // agent/shell tab draws a fixed label and ignores its name, so an edit there could
  // only appear to work (see isRenameableTab). A tab-managed session is required for
  // the same reason the + / × are: an archived/remote session's tab list is not the
  // web's to mutate.
  // Rename is roster mutation; the × below is a close. Two daemon rules, two
  // parameters — one bool here is what stranded closable tabs behind a create
  // verdict (#3060).
  const renameable = canRename && isRenameableTab(tab.kind);
  btn.title = `${tabDisplayLabel(tab)}${deadShell ? " — dead" : ""}${renameable ? " — double-click to rename" : ""}`;
  if (renameable) {
    tabRenameIntents.set(btn, {
      identity: liveIdentity,
      begin: () => {
        // Resolved HERE, as the edit OPENS — the identity is captured, never a getter
        // the commit could re-read against a roster the user never saw. See
        // beginTabRename. The session id is captured with it, for the same reason.
        beginTabRename(btn, tab, actions, liveIdentity(), selectedSessionId);
      },
    });
  }
  // The agent tab (index 0) is unclosable — killing the session tears it down.
  if (index > 0 && canClose) {
    const close = h("span", { class: "af-tab-close", title: `Delete tab “${tabDisplayLabel(tab)}”` }, icon("x"));
    close.setAttribute("aria-hidden", "true");
    // #6937: pressing the × of a tab clipped in the scrolled strip must open the
    // close flow, never activate the tab. On WebKit the press takes DOM focus —
    // the button is the ×'s nearest focusable ancestor — and a focus reveal can
    // then slide the strip between down and up, moving the release onto the
    // label so its click activates instead. Keeping the press unfocused removes
    // the reveal's reason to scroll: a touch tap reaches this same path through
    // the compat mousedown, and keyboard is unaffected since the × is an
    // aria-hidden span that never held focus to begin with.
    close.addEventListener("mousedown", (e) => e.preventDefault());
    // Residual guard for anything that still shifts the strip mid-press (a
    // reveal armed before the gesture, a rebuild swapping the buttons out):
    // whatever such a gesture's click lands on inside the strip is a victim,
    // not a choice — the press began on the ×, so resolve its click back to
    // the close instead of letting it activate. The close resolves by the
    // pressed tab's IDENTITY, never this button's bound ordinal, since the
    // gesture can span a roster change. A fresh press anywhere, a cancel, or
    // a blur disarms the guard before it could capture an unrelated click;
    // the same listener also self-clears on the first click it sees, whether
    // or not it acts on it.
    close.addEventListener("pointerdown", (e) => {
      if (!e.isPrimary || e.button !== 0) {
        return;
      }
      const strip = btn.closest<HTMLElement>(".af-tabbar");
      if (!strip) {
        return;
      }
      // The pressed TAB's identity, captured at gesture start: the gesture can
      // outlive this button (a roster rebuild swaps the bar's children
      // mid-press), and only an identity still names the tab the user pressed
      // on the roster the release lands in.
      const pressedId = liveIdentity();
      const disarm = () => {
        window.removeEventListener("click", onClick, true);
        window.removeEventListener("pointerdown", disarm, true);
        window.removeEventListener("pointercancel", disarm, true);
        window.removeEventListener("blur", disarm);
      };
      const onClick = (ev: MouseEvent) => {
        disarm();
        const target = ev.target;
        // detail === 0 is a synthesized click (Enter/Space, .click()): it never
        // rode a pointer release, so it is no hijack victim — leave it alone.
        // Resolving the strip off the CLICK's target (not the stale reference
        // captured at pointerdown) keeps the guard correct even when a roster
        // rebuild swapped the bar's children mid-gesture.
        if (ev.detail === 0) {
          return;
        }
        if (target instanceof Element && target !== close && target.closest<HTMLElement>(".af-tabbar") !== null) {
          ev.preventDefault();
          ev.stopPropagation();
          closeTabByIdentity(pressedId);
        }
      };
      window.addEventListener("click", onClick, true);
      window.addEventListener("pointerdown", disarm, true);
      window.addEventListener("pointercancel", disarm, true);
      window.addEventListener("blur", disarm);
    });
    close.addEventListener("click", (e) => {
      e.stopPropagation();
      closeTab();
    });
    btn.append(close);
  }
  return btn;
}

/**
 * Swaps a tab button for an inline edit of its NAME (#1813): Enter or blur commits,
 * Escape cancels, and either way the button goes back in its place.
 *
 * The input REPLACES the button rather than nesting inside it — an <input> within a
 * <button> is invalid HTML and swallows its own clicks and keys.
 *
 * What is edited is `tab.name`, never the rendered label: they differ for a web tab
 * with no name (which draws "Web"), and seeding the field with "Web" would turn a
 * blur into a rename to the literal string "Web". Committing is likewise gated on a
 * real change to a non-empty name, so the two ways to leave an edit untouched —
 * blurring immediately, or clearing the field — both do nothing rather than fire a
 * request the daemon would reject.
 *
 * The daemon, not this input, decides the final name (it may dup-suffix, `dup` →
 * `dup-2`), and the session.updated it publishes is what repaints the bar. So the
 * button restored here still carries the OLD name; it is a placeholder until that
 * event lands, never a claim the rename resolved to what was typed.
 *
 * What the commit CARRIES is the tab's stable identity — never the ordinal it was
 * drawn at. The two are not interchangeable: an ordinal names a tab only relative to
 * one roster, and an edit spans two whenever another window reorders or closes a lower
 * tab while the input is open. That is not a hypothetical race but the ordinary path,
 * because the repaint which serves that change is itself what evicts the input from the
 * bar, and evicting a focused input FIRES ITS BLUR — so the stale slot would be
 * dereferenced by the very event that ends the edit, and whichever tab had shifted into
 * it would be renamed instead. renderTabBar settles an open edit before it rebuilds;
 * this makes that commit name the right tab.
 *
 * That identity is CAPTURED WHEN THE EDIT BEGINS (`editedId`) and carried to the
 * commit — never re-read at commit. An edit has DURATION, and the two readings answer
 * different questions: "which tab is the user editing?" versus "who is sitting at this
 * position NOW?". Only the first is the rename's subject.
 *
 * They come apart on a path the signature cannot see. tabBarSig covers what the bar
 * DRAWS — kind/name/active/shown — so another client CLOSING a tab and RECREATING one
 * with the same name in the same slot is signature-identical: the bar is not rebuilt,
 * this button and its open input survive, and the per-snapshot cache a commit-time read
 * consults has meanwhile been restamped with the REPLACEMENT's id. That is not a narrow
 * race: events dropped while the socket is down are never replayed, so the reconnect's
 * single re-Snapshot (events.ts) is exactly where a close and a recreate arrive fused
 * into one roster change. Committing that read renames a tab the user never edited.
 *
 * A captured id cannot go stale in the opposite direction, and that is structural
 * rather than lucky: every tab the daemon serves carries an id (every Tab constructor
 * mints one; restoreLocalTabs backfills a legacy pre-#1738 record on load), ids are
 * minted once and never reused, and tabIdentity therefore never falls back to its
 * synthesized kind:name here — the selftest asserts that premise against a live
 * Snapshot, because it is enforced two layers away in another language. So the only
 * thing that can change the identity at an index is a DIFFERENT tab arriving, which
 * must abort rather than inherit the edit.
 *
 * When the captured id no longer resolves, the tab being edited is GONE: index.ts
 * reports a miss and renames nothing. It deliberately does NOT fall back to the ordinal
 * or to whoever now holds the slot — that is this same bug wearing a helpful face.
 */
function beginTabRename(
  btn: HTMLElement,
  tab: { id?: string; name: string; kind: number },
  actions: Actions,
  /** The edited tab's identity, resolved as the edit OPENS (tabButton). A value, not
   *  a getter: the capture is what makes the commit name the right tab, so the type
   *  is what keeps a later reader from re-reading it. */
  editedId: string,
  /** The session the edit opened on, captured with editedId (tabButton). Carried to
   *  the commit so it can tell a vanished tab (report a miss) from the user switching
   *  session while the input was open (abandon silently). */
  editedSessionId: string,
): void {
  const input = h("input", { type: "text", class: "af-tab-edit", value: tab.name });
  input.setAttribute("aria-label", `Rename tab ${tabLabel(tab)}`);
  let done = false;
  const finish = (commit: boolean): void => {
    if (done) {
      return; // Enter/Escape already settled it; the blur they cause is a no-op
    }
    done = true;
    const next = input.value.trim();
    input.replaceWith(btn);
    if (commit && next !== "" && next !== tab.name) {
      actions.renameTab(editedId, next, editedSessionId);
    }
  };
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter") {
      e.preventDefault();
      finish(true);
    } else if (e.key === "Escape") {
      // Settled synchronously, BEFORE the blur this may cause: `done` then makes
      // that blur's commit a no-op, so Escape can never save what it cancelled.
      e.preventDefault();
      finish(false);
    }
  });
  input.addEventListener("blur", () => finish(true));
  // A drag started on the input would be a text selection, not a tab drag; the bar's
  // delegated dragstart only fires for a .af-tab, so there is nothing to suppress.
  btn.replaceWith(input);
  input.focus();
  input.select();
}

/** Why a managed-but-inert row cannot be opened, appended to its title (#4394).
 *  Killable without lifecycle_action means lifecycleActionFor withheld the verb
 *  for a durable cause the projection still names: a kill tombstone awaiting
 *  teardown or retry, a startup whose runtime was never confirmed, or a
 *  committed account swap still in flight. user_killed proves the intent, not
 *  an active operation — a failed kill leaves the tombstone as a retry handle,
 *  so the wording says pending rather than in progress. An unrecognized cause
 *  still gets the bare refusal rather than going silent again. */
function inertRowReason(s: SessionData): string {
  let cause = "";
  if (s.user_killed === true) {
    cause = "kill pending";
  } else if (s.startup_state_unknown === true) {
    cause = "startup could not be confirmed";
  } else if (s.pending_account_swap !== undefined) {
    cause = "account swap in progress";
  }
  return cause === "" ? "cannot be opened" : `cannot be opened · ${cause}`;
}

/** One session row: a status dot, the (prefixed) title, the branch line, and a reserved
 *  slot for its daemon-projected management actions (#2186, #2223). Clicking opens
 *  only a lifecycle-actionable session by stable id; a kill-only startup-unknown row
 *  retains its button without becoming attachable. Every inert row carries
 *  aria-disabled, and a managed-but-inert one's title says why (#4394). */
/** Whether the rail must repaint because the archive state moved. */
export function archiveRepaintNeeded(last: ArchiveState | undefined, state: Pick<AppState, "archive">): boolean {
  return last !== state.archive;
}

/** The inputs archiveFooter reads, as a string, so the rail rebuilds it only when
 *  they change. */
function archiveFooterSignature(state: AppState): string {
  const a = state.archive;
  return JSON.stringify([a.lazy, a.loading, a.error ?? "", archiveHasMore(a, state.selectedProject), state.statusFilter.archived]);
}

export function sessionRow(
  s: SessionData,
  selected: boolean,
  openSession: (id: string) => void,
  buildActions: (session: ManagedSession) => HTMLElement,
  previous?: HTMLElement,
  tree?: { row: TreeRow; toggle: (open: boolean) => void },
): HTMLElement {
  const status = rowStatus(s);
  const operator = operatorKind(s);
  const creating = isCreating(s);
  const actionable = isOpenableSession(s);
  const killable = isKillableSession(s);
  const managed = isActionableSession(s) || killable;

  // The prefixes and the name are separate boxes so CSS gives the name its share
  // and shrinks the prefixes first (#8712); the row's text, and so its accessible
  // name, is still every prefix followed by the name.
  const parts = rowTitleParts(s);
  const title = h("div", { class: "af-row-title" });
  if (parts.prefixes.length > 0) {
    title.append(
      h(
        "span",
        { class: "af-row-prefixes" },
        ...parts.prefixes.map((p) => h("span", { class: p.reset ? "af-row-reset" : "af-row-badge" }, p.text)),
      ),
    );
  }
  title.append(h("span", { class: "af-row-name" }, parts.name));
  // The outage detail outranks the idle reason: it explains why every other
  // fact on the row may be stale, so it renders even on unselected rows — the
  // TUI keeps it for the same reason (#5571 W1.3). The pause detail sits in
  // the same slot (#5571 W11): a suspended row's stillness is its story.
  // A pending kill outranks both (#8381): the session is going away whichever
  // way the sandbox is. An off-box setup still running (#5571 W2.6) takes the
  // slot last: it is why the agent may be slow to come up.
  const killDetailText = killPendingDetail(s);
  const pauseDetailText = killDetailText === "" ? pausedDetail(s) : "";
  const unreachableText = unreachableDetail(s);
  const setupDetailText = killDetailText || pauseDetailText || unreachableText ? "" : setupRunningDetail(s);
  const outageDetail = killDetailText || pauseDetailText || unreachableText || setupDetailText;
  const idleDetail = outageDetail === "" ? idleReasonDetail(s) : outageDetail;
  const branchParts: Array<Node | string> = [];
  if ((selected || outageDetail !== "") && idleDetail) {
    const idle = h("span", { class: "af-idle-reason" }, idleDetail);
    idle.dataset.idleReason = s.idle_reason ?? "";
    if (killDetailText !== "") {
      // Repaint hook: refreshIdleReasonAges re-ages the kill like the outage.
      idle.dataset.killPending = JSON.stringify(s.kill_pending ?? {});
    } else if (pauseDetailText !== "" && s.paused?.since && !s.resuming) {
      // Repaint hook: refreshIdleReasonAges re-ages the pause like the outage.
      idle.dataset.pausedSince = s.paused.since;
      idle.dataset.pausedReason = s.paused.reason ?? "";
    } else if (setupDetailText !== "" && s.setup_running?.since) {
      // Repaint hook: refreshIdleReasonAges re-ages the running setup.
      idle.dataset.setupSince = s.setup_running.since;
      idle.dataset.setupOutput = s.setup_running.output?.at(-1) ?? "";
    } else if (outageDetail !== "" && s.unreachable) {
      // Repaint hook: refreshIdleReasonAges re-ages the outage without a
      // session event, exactly like the pane-churn arm below.
      idle.dataset.unreachableSince = s.unreachable.since ?? "";
      idle.dataset.unreachableError = s.unreachable.error ?? "";
    } else if (s.last_pane_churn_at) {
      idle.dataset.paneChurnAt = s.last_pane_churn_at;
    }
    branchParts.push(idle);
  }
  if (s.branch) {
    if (branchParts.length > 0) {
      branchParts.push(" · ");
    }
    branchParts.push(
      h("span", { class: "af-row-branch-name" }, icon("git-branch", "af-branch-icon"), s.branch),
    );
  }
  const place = placementShort(s);
  if (place) {
    const placed = h("span", { class: "af-row-place" }, place);
    placed.title = placementDetail(s);
    branchParts.push(" · ", placed);
  }
  // The way out is a command to copy, so the line it sits on wraps.
  const wraps = killDetailText !== "" && !!s.kill_pending?.remedy;
  const branch = h("div", { class: `af-row-branch${wraps ? " af-row-branch-wrap" : ""}` }, ...branchParts);
  // The glyph is aria-hidden and the rail shows no state words, so the option's
  // accessible name carries the state in visually hidden text.
  const stateLabel = h("span", { class: "af-visually-hidden" }, ` ${OPERATOR_KIND_LABELS[operator]}`);
  const main = h("div", { class: "af-row-main" }, title, stateLabel, branch);

  const cls = `af-row af-row-operator-${operator}${selected ? " af-row-selected" : ""}${isArchived(s) ? " af-row-archived" : ""}${
    actionable ? "" : " af-row-inert"
  }${creating ? " af-row-creating" : ""}`;
  const row = previous ?? h("li", { class: cls });
  row.className = cls;
  row.replaceChildren();
  row.onclick = null;
  row.removeAttribute("aria-disabled");
  row.dataset.state = status.kind;
  const statusSlot = h("span", { class: "af-row-status" });
  statusSlot.setAttribute("aria-hidden", "true");
  const dot = rowDot(s);
  if (dot) {
    statusSlot.append(h("span", { class: `af-dot af-dot-${dot.kind}` }, icon(dot.icon)));
  }
  row.append(statusSlot);
  row.append(main);
  const depth = tree?.row.depth ?? 0;
  if (depth > 0) row.style?.setProperty("--af-depth", String(depth));
  else row.style?.removeProperty("--af-depth");
  if (tree && tree.row.below > 0) row.append(foldButton(s.title, tree.row, tree.toggle));
  if (managed) {
    const actions = buildActions(s);
    // The row's aria-disabled below says it cannot be opened — it must not
    // read onto the still-working controls inside it. A managed-but-inert
    // row's Delete button stays live, so the actions host opts back out of
    // the disabled state the row carries (#4394 review).
    if (!actionable) {
      actions.setAttribute("aria-disabled", "false");
    }
    row.append(actions);
  }
  row.setAttribute("role", "option");
  row.setAttribute("aria-selected", selected ? "true" : "false");
  // The rail pays a bounded Tab cost however many rows it holds (#6409): the
  // selected row is the one listbox stop, with its in-row controls next. An
  // unselected row carries NO tabindex, not -1 — it must stay as unfocusable
  // as a plain li was, or a click would move DOM focus onto it (and a forced
  // click on a creating placeholder would focus a row that cannot open).
  if (selected) {
    row.setAttribute("tabindex", "0");
  } else {
    row.removeAttribute("tabindex");
  }
  const modelChange = s.model_change
    ? `; model changed from ${s.model_change.before} to ${s.model_change.after}`
    : "";
  const idleReason = idleDetail ? `; ${idleDetail}` : "";
  const archiveWarning = archiveWarningText(s);
  const callbackWarning = callbackUnavailableText(s);
  const agentConfigSkipped = agentConfigSkippedText(s);
  // A managed-but-inert row keeps its Kill button but cannot be opened; its
  // title says why. The reason rides a dataset fragment like the other title
  // parts so refreshIdleReasonAges preserves it on an idle-age repaint.
  const inertReason = managed && !actionable ? `; ${inertRowReason(s)}` : "";
  const reason = attentionReason(s);
  row.dataset.idleTitleBase = `${s.title} — ${OPERATOR_KIND_LABELS[operator]}${reason ? `: ${reason}` : ""}`;
  row.dataset.idleTitleModel = modelChange;
  row.dataset.idleTitleArchive = archiveWarning === "" ? "" : `; ${archiveWarning}`;
  row.dataset.idleTitleCallback = callbackWarning === "" ? "" : `; ${callbackWarning}`;
  row.dataset.idleTitleAgentConfig = agentConfigSkipped === "" ? "" : `; ${agentConfigSkipped}`;
  row.dataset.idleTitleInert = inertReason;
  row.setAttribute(
    "title",
    `${row.dataset.idleTitleBase}${idleReason}${row.dataset.idleTitleModel}${row.dataset.idleTitleArchive}${row.dataset.idleTitleCallback}${row.dataset.idleTitleAgentConfig}${inertReason}`,
  );
  if (actionable) {
    row.onclick = () => openSession(s.id);
  } else {
    // Every inert row says so (#4394). An unmanaged row is a creating row with
    // no session yet or an id-less row with no unambiguous mutation target; a
    // managed-but-inert one still draws its Kill button, so without this it
    // looked live while swallowing every click.
    row.setAttribute("aria-disabled", "true");
  }
  return row;
}

/** How renderRail finds a focused in-row control again in the rebuilt row: by
 *  its accessible name, except the fold button, whose name flips between "Show…"
 *  and "Fold…" as it acts — so Enter twice folds and unfolds, never attaches
 *  (#8906). */
export function focusRestoreSelector(el: Element | null): string | null {
  if (!el) return null;
  if (el.classList.contains("af-row-fold")) return ".af-row-fold";
  const name = el.getAttribute("aria-label");
  return name ? `[aria-label="${CSS.escape(name)}"]` : null;
}

/** Puts a rail row's own controls — its actions trigger and its fold button
 *  (#8906) — in the Tab order only when the row is reachable, so the rail keeps
 *  its bounded set of stops however many rows it holds (#6409). */
export function rowControlStops(railRow: ParentNode, reachable: boolean): void {
  const wanted = reachable ? 0 : -1;
  for (const ctrl of railRow.querySelectorAll<HTMLElement>(".af-row-actions .af-term-more, .af-row-fold")) {
    if (ctrl.tabIndex !== wanted) ctrl.tabIndex = wanted;
  }
}

/** The control that opens or folds the rows under a rail row (#8899). A folded
 *  row says how many sessions are below and, when one of them needs the person,
 *  shows the same mark a row of its own would. A real button, so tapping the
 *  rest of the row still opens the session. */
export function foldButton(title: string, row: TreeRow, toggle: (open: boolean) => void): HTMLElement {
  const count = row.below === 1 ? "1 session" : `${row.below} sessions`;
  const needs = !row.open && row.belowNeedsYou ? " · one needs you" : "";
  const label = `${row.open ? "Fold" : "Show"} ${count} under ${title}${needs}`;
  const btn = h("button", { type: "button", class: "af-ghost af-row-fold" }, icon("chevron-down", "af-row-fold-chevron"));
  if (!row.open) {
    if (row.belowNeedsYou) {
      const mark = h("span", { class: "af-dot af-dot-attention" }, icon("circle"));
      mark.setAttribute("aria-hidden", "true");
      btn.append(mark);
    }
    btn.append(h("span", { class: "af-row-fold-count" }, String(row.below)));
  }
  btn.setAttribute("aria-expanded", row.open ? "true" : "false");
  btn.setAttribute("aria-label", label);
  btn.setAttribute("title", label);
  btn.addEventListener("click", (e) => {
    e.stopPropagation();
    toggle(!row.open);
  });
  return btn;
}

/** Patch relative pane ages without waiting for a session event or rebuilding
 * the rail. The row's branch, controls, selection, and scroll position survive. */
export function refreshIdleReasonAges(root: ParentNode, now: Date = new Date()): void {
  for (const idle of root.querySelectorAll<HTMLElement>(".af-idle-reason[data-kill-pending]")) {
    const pending = JSON.parse(idle.dataset.killPending ?? "{}") as SessionData["kill_pending"];
    repaintIdleDetail(idle, killPendingDetail({ user_killed: true, kill_pending: pending } as SessionData, now));
  }
  for (const idle of root.querySelectorAll<HTMLElement>(".af-idle-reason[data-paused-since]")) {
    const detail = pausedDetail(
      {
        paused: { since: idle.dataset.pausedSince, reason: idle.dataset.pausedReason },
      } as SessionData,
      now,
    );
    if (detail !== "") {
      idle.textContent = detail;
    }
  }
  for (const idle of root.querySelectorAll<HTMLElement>(".af-idle-reason[data-setup-since]")) {
    const output = idle.dataset.setupOutput ? [idle.dataset.setupOutput] : [];
    repaintIdleDetail(idle, setupRunningDetail({ setup_running: { since: idle.dataset.setupSince, output } } as SessionData, now));
  }
  for (const idle of root.querySelectorAll<HTMLElement>(".af-idle-reason[data-unreachable-since]")) {
    const detail = unreachableDetail(
      {
        unreachable: { since: idle.dataset.unreachableSince, error: idle.dataset.unreachableError },
      } as SessionData,
      now,
    );
    repaintIdleDetail(idle, detail);
  }
  for (const idle of root.querySelectorAll<HTMLElement>(".af-idle-reason[data-pane-churn-at]")) {
    const detail = idleReasonDetail(
      {
        idle_reason: idle.dataset.idleReason as SessionData["idle_reason"],
        last_pane_churn_at: idle.dataset.paneChurnAt,
      } as SessionData,
      now,
    );
    repaintIdleDetail(idle, detail);
  }
}

function repaintIdleDetail(idle: HTMLElement, detail: string): void {
  idle.textContent = detail;
  const row = idle.closest(".af-row") as HTMLElement | null;
  if (row) {
    const reason = detail ? `; ${detail}` : "";
    row.setAttribute(
      "title",
      `${row.dataset.idleTitleBase ?? ""}${reason}${row.dataset.idleTitleModel ?? ""}${row.dataset.idleTitleArchive ?? ""}${row.dataset.idleTitleCallback ?? ""}${row.dataset.idleTitleAgentConfig ?? ""}${row.dataset.idleTitleInert ?? ""}`,
    );
  }
}

/** What the open answered list shows: rebuilt only when this changes, so an
 *  unrelated update never resets its scroll (#8793). */
function answeredSignature(history: AnsweredHistory): string {
  return `${history.sessionId}:${history.total}:${history.questions.map((q) => `${q.id}@${q.answer?.created_at ?? ""}`).join(",")}`;
}
