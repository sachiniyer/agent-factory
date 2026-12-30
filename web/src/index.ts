// Entry point for the Agent Factory web client (#1592 Phase 5). PR3 filled the
// authed app with the live session rail; PR4 makes selecting a session open its
// LIVE TERMINAL — a real xterm.js pane over the daemon's binary WS PTY stream
// (terminal.ts). Selection keys off the stable session id (not the title, which
// collides across repos): the rail highlights the id, and the terminal dials
// /v1/sessions/{id}/stream for it.
//
// The bundle is fully self-contained (esbuild output + imported CSS incl. xterm's,
// no CDN, no off-origin fetch) so the daemon's CSP holds — the only network calls
// are same-origin /v1/ requests, the /v1/events WebSocket, and the per-session
// /v1/sessions/{id}/stream WebSocket.

import "./styles.css";
import "./tokens.css";
import "./recovery.css";
import { appendMutationOutcome, type MutationOutcomeNotice } from "./recovery.js";
import { parseRoute, serializeRoute, parseProjectRoute, replaceRoute, restoreLoginRoute, stashLoginRoute, clearLoginRoute, sessionURL } from "./route.js";
import { copyText } from "./clipboard.js";
import {
  addTask,
  ApiError,
  archiveSession,
  clearAttention,
  clearToken,
  closeTab,
  createSession,
  type CreateSessionInput,
  createTab,
  createVSCodeTab,
  deleteProject,
  registerProject,
  registerProjectURL,
  rebindProject,
  setProjectColor,
  type RegisteredProject,
  errorText,
  explainConfig,
  fetchArchivedPage,
  fetchSessionSnapshot,
  fetchSessionsById,
  type ArchivedSummary,
  type SessionSnapshot,
  killSession,
  getConfig,
  isMutationCommittedError,
  isMutationOutcomeUncertain,
  looksLikeGitURL,
  isProjectReboundError,
  checkHost,
  daemonHealth,
  editHosts,
  handoffSession,
  listBackends,
  listDirectory,
  listOnComplete,
  listProjects,
  listPrograms,
  suggestSessionName,
  listTasks,
  setConfigValue,
  listAccounts,
  quotaReport,
  registerAccount as registerAccountRPC,
  startAccountLogin,
  loadToken,
  probeAuthRequired,
  removeTask,
  renameTab,
  reorderTab,
  restoreSession,
  resumeFromLimit,
  confirmHandoffDelivery,
  fetchKeptBranch,
  shouldForgetToken,
  storeToken,
  triggerTask,
  updateTask,
} from "./api.js";
import { createKeyedQueue, type ExplainOutcome, GLOBAL_CONFIG_SCOPE, saveNotice } from "./config.js";
import {
  bindTerminalFontPersist,
  setTerminalFontSizes,
  stepTerminalFontSize,
  terminalFontClassForKey,
  terminalFontSizesFromConfig,
} from "./terminal-font.js";
import { emptyAccountsState } from "./accounts.js";
import { effectiveHostKeyPosture, emptyHostsState, hostRows, hostsEditRefusal, type HostAddDraft } from "./hosts.js";
import { emptyQuotaState } from "./quota.js";
import { accountSkewMessage } from "./account_scope.js";
import { type AccountLoginController, loginWithoutPaneCopy, openAccountLogin } from "./account_login_overlay.js";
import { type ConfigAssistantController, openConfigAssistant } from "./config_assistant.js";
import { type HostOption, moveTargetOption } from "./backends.js";
import { MOVE_DIALOG_FAILED, type MoveModalModule, moveModalLoader } from "./move_modal_slot.js";
import { EventStream, type EventStreamStatus } from "./events.js";
import {
  addProjectModal,
  confirmDeleteProjectModal,
  confirmModal,
  type KeptBranch,
  markDeliveredModal,
  type ModalHandle,
  newSessionModal,
  rebindProjectModal,
  removeTaskModal,
  voicePrivacyModal,
} from "./modals.js";
import { setVoicePrivacyPrompt, voiceInput } from "./voice-input.js";
import { confirmDeleteTabModal } from "./delete_tab_modal.js";
import { InstallAffordance } from "./install.js";
import { NotificationsControl, resetBadgeMemo } from "./notifications.js";
import { decideKey, type KeyboardFocus, type View } from "./nav.js";
import { keysOverlay } from "./keys_overlay.js";
import { shortcutRepeatGuard, tabCreateKey } from "./tab_create.js";
import { defaultFilter, loadFilter, persistFilter, withKind } from "./filter.js";
import { deleteProjectStatement, loadProjectChoice, persistProjectChoice, pickerProjects, projectSummaries, reconcileProject, sameDeleteProjectStatement, scopeToProject } from "./project.js";
import {
  clampActiveTab,
  pickSelection,
  rebindTargetAfterAwait,
  tabRebindRefusalNotice,
  type TabRebindVerb,
  tabToKeepOnClose,
} from "./sessions.js";
import type { DragPayload } from "./layout.js";
import { synthIdentities } from "./layout.js";
import { SplitView } from "./split.js";
import { archiveKey, archiveFromSnapshot, archiveNeedsFirstPage, emptyArchive } from "./archive.js";
import { settleLookup } from "./route_lookup.js";
import { reconcileWindow } from "./archive_window.js";
import { canHandoff, canProposal, hasAttention, isArchived, operatorKind, type OperatorKind } from "./status.js";
import { isRenameableTab, tabDisplayLabel } from "./tablabel.js";
import { PendingRestores, type RestoreEvidence } from "./pending_restores.js";
import { CreateSelectionIntent, OptimisticSessions } from "./optimistic.js";
import { Store } from "./store.js";
import { registerServiceWorker } from "./serviceworker.js";
import {
  bootStampTheme,
  connectionAttemptMayCommit,
  persistThemeChoice,
  refreshThemeMode,
  stampTheme,
  type ThemeChoice,
} from "./theme.js";
import { createFencedRefetcher, createLatestRequestGate, retryWithBackoff, type LatestRequest } from "./refetch.js";
import { type AddTaskInput, buildTask, patchedCronExpr, patchedTargetSession, patchedWatchCmd } from "./tasks.js";
import { TASK_FORM_FAILED, type TaskFormModule, taskFormLoader } from "./task_form_slot.js";
import type { ProgramCatalog } from "./programs.js";
import type { TerminalStatus } from "./terminal.js";
import {
  AppShell,
  isActionableSession,
  isOpenableSession,
  railTree,
  orderedSessions,
  clearLoginDraft,
  renderLogin,
  sessionTabs,
  restoreRequiresConfirmation,
  isOffBoxWorkspace,
  canMutateTabRoster,
  offeredNewTabKinds,
  canCloseTabs,
  tabIdentity,
  tabRealId,
  type ActionableSession,
  type AppState,
  type KillableSession,
  type ManagedSession,
  type NewTabKind,
} from "./ui.js";
import { foldOutlived, loadTreeOpen, moveTargets, persistTreeOpen } from "./session_tree.js";
import { SESSION_DIALOG_FAILED, type SessionDialogsModule, sessionDialogsLoader } from "./session_dialogs_slot.js";
import { createLatestWriter } from "./project_color_writes.js";
import { captureTabDeleteTarget } from "./tab_delete_target.js";
import { type AccountsResponse, type DaemonHealth, type HostEntry, type SessionData, type SkippedRepo, TabKind, type TaskData, type WireEvent } from "./types.js";
import { publishProposalChange, publishProposalResync } from "./docs_tab.js";
import { parseProposalChange } from "./proposal_api.js";
import { QUESTIONS_POLL_MS, QuestionsSync } from "./questions_sync.js";
import { AnsweredSync } from "./answered_sync.js";
import type { AnswerInput, QuestionEntry } from "./questions.js";
import { trackViewportInsets } from "./viewport-insets.js";

// Boot stamp (redesign PR1): apply the saved theme choice to <html> BEFORE the app
// mounts (before first paint), so an explicit light/dark choice shows no flash. This
// is the CSP-safe stamp — it ships in the same-origin bundle, not an inline <script>
// the daemon's `default-src 'self'` would block. Runs at module top, above the store.
const initialThemeChoice = bootStampTheme();

// Register the service worker (feat: PWA). Best-effort and side-effect-free for the
// app: it is what clears Chrome's installability bar, and it deliberately does
// nothing on an insecure context. See serviceworker.ts and src/sw.js.
registerServiceWorker();

const store = new Store<AppState>({
  phase: "login",
  view: "sessions",
  config: [],
  configPath: "",
  configScope: GLOBAL_CONFIG_SCOPE,
  configStatus: null,
  accounts: emptyAccountsState(),
  hosts: emptyHostsState(),
  quota: emptyQuotaState(),
  selectedProject: null,
  authRequired: true,
  // Start in the connecting state: mount() immediately probes /v1/auth-info, and
  // showing the paste form before that resolves would flash a token field a
  // tokenless (loopback / require_token=false) daemon doesn't need (#1696). The
  // login view renders a neutral placeholder while connecting; bootstrap clears
  // this only when it lands on the real paste-token form.
  connecting: true,
  loginError: null,
  sessions: [],
  archive: emptyArchive(),
  // No skipped repos until a Snapshot carries the incompleteness channel (#4742);
  // the rail renders no notice in this default state.
  skippedRepos: [],
  selectedId: null,
  live: "connecting",
  termStatus: "connecting",
  focus: "rail",
  activeTab: 0,
  shownTabs: [0],
  openTabs: [],
  paneCount: 1,
  tabError: null,
  tasks: [],
  registeredProjects: [],
  themeChoice: initialThemeChoice,
  // Resume the persisted filter (feat: hide archived by default) before first paint,
  // for the same reason the theme is boot-stamped: rendering the default set first
  // would flash rows the user has filtered away. Falls back to the default — every
  // state but archived — when nothing is stored.
  statusFilter: loadFilter(),
  // The rail rows opened on this device (#8899), before first paint like the filter.
  treeOpen: loadTreeOpen(),
});

// The durable status filter: the user's last explicit choice, mirrored from
// localStorage at boot. A deep link widens the in-memory `statusFilter` for the
// visit only (a transient reveal), so it must NOT contaminate this durable
// copy. setStatusFilter / resetStatusFilter rebase persistence on it, so a
// route-only override (e.g. revealing Archived) can never become the saved
// preference through a later unrelated menu edit. See resolveRoute() / #6323.
let durableFilter = loadFilter();

// The credential and the push stream are process-local singletons: one token
// drives the REST resync fetch, the events WS, and the PTY stream; one events
// stream is live at a time (started on connect, stopped on disconnect).
//
// THREE-STATE, not truthy (#1696): `null` = logged out / not connected; a
// non-empty string = a real bearer token; the EMPTY STRING = connected but the
// daemon requires no token for this client (loopback, or require_token=false) —
// a fully authorized connection. Every "am I connected?" guard MUST test
// `token === null`, never `!token`, or a tokenless client's create/kill/archive/
// restore/retry/attach would be silently skipped because `!"" === true`.
let token: string | null = null;

let connectionGeneration = 0;
let pendingRestoreResync = false;
let stream: EventStream | null = null;
const optimisticSessions = new OptimisticSessions();
const pendingRestores = new PendingRestores(
  ids => store.set({ pendingRestores: ids }),
  e => isMutationCommittedError(e) || isMutationOutcomeUncertain(e),
  isMutationCommittedError,
  () => globalThis.performance.now(),
  requestPendingRestoreResync,
);
const connectionGate = createLatestRequestGate();

// The open `af ask` questions (#8448): read on a poll and soon after any
// session's attention request changes, committed with the session rows they
// mark. See questions_sync.ts.
const questionsSync = new QuestionsSync({
  readToken: () => token,
  sessions: () => store.get().sessions,
  commit: (questions, sessions) => store.set({ questions, sessions }),
  notice: (message) => surfaceNotice(message),
  answered: () => void answeredSync.refresh(),
});
// The selected session's answered questions (#8448 follow-up), read on the
// same poll, on a new selection and after an answer. See answered_sync.ts.
const answeredSync = new AnsweredSync({
  readToken: () => token,
  selected: () => {
    const st = store.get();
    return st.phase === "app" ? st.sessions.find((s) => s.id === st.selectedId) ?? null : null;
  },
  commit: (answered) => store.set({ answered: answered ?? undefined }),
});
store.subscribe(() => answeredSync.note());
// A fold held against the selection lasts until the selection moves (#8906).
// Dropped in a microtask, not by a store.set nested in this notification, which
// would hand later subscribers the older state after the newer one. It still
// lands before the browser paints, and heldFolds ignores it meanwhile.
store.subscribe((state) => {
  const held = state.treeFolded;
  if (!foldOutlived(held, state.selectedId)) return;
  queueMicrotask(() => { if (store.get().treeFolded === held) store.set({ treeFolded: undefined }); });
});
window.setInterval(() => {
  if (store.get().phase === "app") {
    void questionsSync.refresh();
    void answeredSync.refresh();
  }
}, QUESTIONS_POLL_MS);
/** Fetches the agent catalog for a project (#1970), shared by the three forms that
 *  offer a program picker: new session, add task, edit task. One helper rather than
 *  three copies of the token dance — the hardcoded-list bug this RPC exists to
 *  delete started as exactly that kind of duplication.
 *
 *  Tokenless ("") is a valid credential (#1696), so a null token — not a falsy one —
 *  is the "not authorized yet" case. Rejecting there is safe: every caller degrades
 *  to the repo default rather than blocking its form. */
/** The listed hosts for a project (ListBackends.hosts, #5571 W6.3). */
const loadHosts = (repoPath: string): Promise<HostOption[]> =>
  token === null
    ? Promise.reject(new Error("not authorized"))
    : listBackends(repoPath, token).then((catalog) => catalog.hosts ?? []);

const loadPrograms = (repoPath: string): Promise<ProgramCatalog> =>
  token === null ? Promise.reject(new Error("not authorized")) : listPrograms(repoPath, token);
/** The create form's account registry (#3844). The registry itself is not
 *  per-project — accounts live in the DAEMON's home, not in a repo — but the
 *  default it reports is (#3386), so this takes the picked project's path like the
 *  two catalogs beside it. */
const loadCreateAccounts = (repoPath: string): Promise<AccountsResponse> =>
  token === null ? Promise.reject(new Error("not authorized")) : listAccounts(token, repoPath);
// Debounces the re-Snapshot that archived/restored events and reconnects trigger,
// so a burst of events collapses into a single authoritative refetch.
let resyncTimer: number | null = null;
let resyncCompletions: Array<{ resolve: () => void; reject: (error: unknown) => void }> = [];
// Whether the session projection has been re-read since the events stream last
// opened (#7201). Events are not replayed, so between a drop and the resync that
// the next open triggers, sessions started or ended meanwhile are missing from
// the store; a count read then is one nobody observed. Cleared on every stream
// status change, before it is published, and set when a resync's Snapshot
// commits while the stream is open.
let sessionsSettled = false;
// Snapshot and events are two asynchronous projections of the same session state.
// Fence them independently so a Snapshot requested before a session event cannot
// resolve afterwards and rewind the event's newer roster (#2330).
let sessionEventGeneration = 0;
let resyncRequestGeneration = 0;
// Debounces the ListTasks refetch that task.* events trigger (#1592 Phase 5 PR8),
// so a burst of task deltas collapses into one authoritative refetch.
let taskResyncTimer: number | null = null;
// Debounces the ListProjects refetch that projects.changed events trigger (#2456
// union), so a burst of registrations/deletes collapses into one refetch.
let projectsResyncTimer: number | null = null;
// The auto-dismiss timer for the operation-error toast, and how long it shows.
let tabErrorTimer: number | null = null;
const TAB_ERROR_MS = 6000;

// The app-phase DOM (built once per login) and the persistent terminal host that
// lives inside it. Keeping the host stable across renders is what lets the focused
// xterm survive rail updates (see ui.ts AppShell). The host now holds a SPLIT LAYOUT
// (split.ts) rather than a single xterm: one leaf by default (today's behavior), or
// multiple concurrent panes when the user drags tabs into splits.
let shell: AppShell | null = null;
const termHost = document.createElement("div");
termHost.className = "af-term-host";

// The persistent overlay layer modals mount into (empty unless a modal is open),
// and the one live modal at a time. Modals are managed imperatively (not via the
// store) so their inputs keep focus/typed text across a busy/error cycle — the
// same reason the terminal host lives outside the re-rendered tree.
const modalHost = document.createElement("div");
modalHost.className = "af-modal-host";
let modal: ModalHandle | null = null;
// The open config-assistant chat overlay (#2467), if any. Tracked alongside `modal`
// so any overlay-open or teardown path reaps it — an orphaned controller would keep a
// hidden terminal streaming and never fire its close-time DELETE.
let configAssistant: ConfigAssistantController | null = null;
// The open account-login overlay (#3385), tracked for the same reason: an orphaned
// controller would keep streaming a login pane in a removed overlay and never fire
// its close-time account refresh.
let accountLogin: AccountLoginController | null = null;

// The appbar's "Install app" affordance (feat: PWA). Built ONCE here, for the same
// reason termHost and modalHost are: rerender() drops `shell` on logout and builds a
// fresh AppShell on the next login, so constructing this inside the shell would stack
// another pair of window listeners on every cycle — and strand the stashed
// beforeinstallprompt on a discarded copy. It stays hidden unless the browser says
// the app is installable; see install.ts.
const installAffordance = new InstallAffordance();

// Phone notifications and the app-icon badge (#8796), built once for the same
// reason. The badge is the count of sessions that need the user over every
// project, kept by the control and shown only while notifications are on. It
// is written whenever the sessions change and again when the page comes back
// into view: a push can only raise it, so a request answered elsewhere is
// corrected here. Its row is in the Configuration view (#8901), but the
// control lives here, so the badge works with that view never opened.
const notificationsControl = new NotificationsControl({
  token: () => token,
  ready: () => store.get().phase === "app",
});
let notifyPhase = store.get().phase;
store.subscribe((state) => {
  if (state.phase === "app") notificationsControl.setCount(state.sessions.filter(hasAttention).length);
  // Past the login screen the daemon can be told about this device.
  if (state.phase !== notifyPhase) {
    notifyPhase = state.phase;
    if (state.phase === "app") void notificationsControl.refresh();
  }
});
// On by default (#8901): a device that never chose is asked once, from its
// first tap in the app. A capturing listener that cancels nothing, so the tap
// still does what it was meant to; the browser accepts the question only from a tap.
document.addEventListener("click", (e) => notificationsControl.onTap(e.target), true);
document.addEventListener("visibilitychange", () => {
  if (document.visibilityState !== "visible") return;
  resetBadgeMemo();
  void notificationsControl.refresh();
});
// The service worker asks an open app to show a session rather than opening a
// second window (sw.js notificationclick).
navigator.serviceWorker?.addEventListener("message", (event: MessageEvent) => {
  const data = event.data as { type?: string; session?: string } | null;
  if (data?.type === "af-open-session" && typeof data.session === "string" && data.session) {
    const hash = serializeRoute({ session: data.session });
    if (location.hash !== hash) location.hash = hash;
  }
});

// Overlays lay out against the visible area above a soft keyboard, not the layout
// viewport the keyboard does not shrink (#6431).
trackViewportInsets(document.documentElement);

// The split-pane view bound to termHost: it owns the per-instance layout tree and one
// live AttachTerminal per pane, rebuilt/reconciled as the selection, tab list, or
// layout changes (see syncSplit). It diffs the session internally, so syncSplit can
// call setSession on every store change without tearing down unchanged panes.
const splitView = new SplitView(termHost, {
  onStatus: (s: TerminalStatus, retryAt?: number) => store.set({ termStatus: s, termRetryAt: retryAt ?? null }),
  // Keep the nav-vs-terminal mode (#1693) in sync with real xterm focus across every
  // pane, so a click straight into a pane enters terminal mode (and clicking/tabbing
  // away from all panes returns to rail mode) without going through Enter/Escape.
  onFocusChange: (focused: boolean) => store.set({ focus: focused ? "terminal" : "rail" }),
  // Mirror the layout into the store so the tab bar can highlight the focused pane's
  // tab (activeTab) and flag which tabs are shown across panes (shownTabs). Fired only
  // on a real change, so this write never loops back through rerender → syncSplit.
  onLayout: ({ focusedTab, shownTabs, openTabs, paneCount }) => store.set({ activeTab: focusedTab, shownTabs, openTabs, paneCount }),
});

let root: HTMLElement | null = null;

function mount(): void {
  root = document.getElementById("app");
  if (!root) {
    throw new Error("af-web: #app root element missing from index.html");
  }
  restoreLoginRoute();
  window.addEventListener("hashchange", resolveRoute);
  store.subscribe(rerender);
  rerender();

  // The keyboard/focus state machine (#1693), wired once at the document level in
  // the CAPTURE phase so it decides BEFORE xterm's textarea handler: in rail mode
  // j/k always navigate; in terminal mode keys fall through to the agent — Escape
  // included, so it can interrupt the agent (#2517) — and only the ctrl+] detach
  // chord is swallowed here (stopPropagation) so it never leaks into the PTY.
  document.addEventListener("keydown", onKeydown, true);
  document.addEventListener("keyup", (e) => tabShortcutRepeat.release(e.code), true);

  // Follow the OS theme while the choice is System (redesign PR1).
  watchSystemTheme();

  void bootstrap();
}

/** Decides the opening view (#1696): probe whether the daemon requires a token for
 *  THIS client. If not (loopback, or require_token=false), connect straight through
 *  with no credential — and store nothing. If it does, resume the token kept in
 *  localStorage (so a new tab / a browser restart logs in once, not every visit),
 *  else land on the paste-token login. A resumed token the daemon rejects clears
 *  itself and falls back to the paste form, once. A probe transport failure also
 *  falls back to the token login — never auto-connects on uncertainty. */
async function bootstrap(): Promise<void> {
  store.set({ connecting: true, loginCondition: undefined, loginError: null });
  let required = true;
  try {
    required = await probeAuthRequired();
  } catch {
    store.set({ connecting: false, loginCondition: "unavailable" });
    return;
  }
  if (!required) {
    // Tokenless client (loopback / require_token=false): connect straight through
    // with no credential. `connecting` stays true so the placeholder shows until
    // connect() flips the phase to "app" — the paste form never flashes.
    store.set({ authRequired: false });
    void connect("");
    return;
  }
  const existing = loadToken();
  if (existing) {
    // Resume a stored token silently — again, placeholder until connect() lands.
    store.set({ authRequired: true });
    void connect(existing);
    return;
  }
  // Token required and none stored: reveal the paste-token form.
  store.set({ authRequired: true, connecting: false });
}

/** Reflects the current store state into the DOM: the login view, or the app shell
 *  (built lazily) patched in place plus the terminal lifecycle synced to selection. */
function rerender(): void {
  if (!root) {
    return;
  }
  const state = store.get();
  if (state.phase === "login") {
    stashLoginRoute();
    if (shell) {
      shell.dispose();
      shell = null; // dropped from the tree by renderLogin below
    }
    disposeSplit();
    closeOverlays();
    renderLogin(root, state, actions);
    return;
  }
  if (!shell) {
    shell = new AppShell(actions, termHost, modalHost, installAffordance.el, notificationsControl);
    root.replaceChildren(shell.el);
  }
  // Unrelated event paints must not overwrite a hashchange queued by the browser.
  if (!resolvingRoute && state.selectedId !== routeSelection) {
    replaceRoute(state.selectedId ? { session: state.selectedId } : null);
  }
  routeSelection = state.selectedId;
  shell.update(state, parseRoute(location.hash) !== null);
  syncSplit(state);
  maybeLoadArchive(state);
}

/** Validates the token (Snapshot probe), and on success persists it, seeds the rail
 *  from the probe's snapshot, subscribes to /v1/events, and shows the app; on
 *  failure surfaces an actionable error on the login view — forgetting the stored
 *  token only when the daemon REJECTED it (shouldForgetToken). */
async function connect(candidate: string): Promise<void> {
  const attempt = connectionGate.begin();
  pendingRestores.reset();
  const restoreSnapshot = pendingRestores.beginSnapshot();
  store.set({ connecting: true, loginError: null, loginCondition: undefined });
  let sessions: SessionData[];
  let operationLockTimeoutMs: number | undefined;
  let operationClockMs: number | undefined;
  let daemonBootId: string | undefined;
  let skippedRepos: SkippedRepo[] | undefined;
  let archived: ArchivedSummary | undefined;
  try {
    const snapshot = await fetchSessionSnapshot(candidate);
    sessions = snapshot.sessions;
    archived = snapshot.archived;
    operationLockTimeoutMs = snapshot.operationLockTimeoutMs;
    operationClockMs = snapshot.operationClockMs;
    daemonBootId = snapshot.daemonBootId;
    skippedRepos = snapshot.skippedRepos;
  } catch (e) {
    if (!attempt.isCurrent()) return;
    // A rejected credential is forgotten so the next load prompts cleanly instead of
    // retrying a dead token forever; a transport failure keeps it, because "the
    // daemon is down" is not evidence the token is bad (see shouldForgetToken).
    // Either way we land on the login view exactly once — no retry loop.
    if (shouldForgetToken(e)) {
      clearToken();
      // The credential was rejected. Flip authRequired so loginView routes to the
      // paste form with the "Login expired" title — mirroring the resync path that
      // calls disconnect(describeError(error), true). Without this flip a tokenless
      // client (authRequired === false from an earlier probe) stays routed to
      // noAuthLoginView, which re-issues the same empty-token request that just 401'd
      // and never surfaces a token field for in-app recovery.
      store.set({ phase: "login", connecting: false, authRequired: true, loginError: describeError(e), loginCondition: "expired" });
      return;
    }
    store.set({ phase: "login", connecting: false, loginError: describeError(e), loginCondition: e instanceof ApiError && e.status === 0 ? "unavailable" : undefined });
    return;
  }
  if (!attempt.isCurrent()) return;
  token = candidate;
  // Persist only a REAL token so the next visit can resume it; the empty-token
  // sentinel (no-auth client, #1696) is never stored — bootstrap re-probes
  // /v1/auth-info on every load, so a tokenless daemon needs nothing on disk.
  storeToken(candidate);
  // Fetch the tasks BEFORE choosing the initial project scope (redesign PR2, Greptile
  // follow-on Fix 2): the persisted selection must reconcile against the FULL project
  // list — sessions AND tasks — so a persisted TASK-ONLY project restores AS ITSELF,
  // not as a temporary session-backed fallback that would then stick (reconcile keeps
  // a valid current selection). A transport failure degrades to no tasks (the events
  // plane / a view switch refetches); the scope then falls back until they load.
  const [taskResult, projectResult, configResult] = await Promise.all([
    listTasks(candidate).then(tasks => ({ tasks, error: "" }))
      .catch(error => ({ tasks: [] as TaskData[], error: errorText(error) })),
    fetchRegisteredProjects(candidate),
    // The terminal font sizes MUST be resolved before the first attach — #5500:
    // an attach that opened at the compiled-in defaults and jumped when the
    // config landed would size its first OpResize on the wrong pitch. A failed
    // read degrades to those defaults, same as the tasks fetch degrades to
    // none; the terminals still come up correctly formed, just unpersisted-
    // sized until the next config read lands.
    getConfig(candidate).catch(() => null),
  ]);
  const { tasks, error: tasksError } = taskResult;
  const { projects: registeredProjects, error: projectsError } = projectResult;
  // Fence the final app commit against a disconnect during tasks/projects loading.
  if (!connectionAttemptMayCommit(attempt, token, candidate)) return;
  // Landed ahead of phase:"app", so the first AttachTerminal's constructor —
  // and the grid its initial OpResize reports — already reflects the persisted
  // sizes rather than the defaults the controller started on.
  if (configResult) {
    setTerminalFontSizes(terminalFontSizesFromConfig(configResult.entries));
  } else {
    // The connect-time read fell back to the compiled defaults. That must not
    // be the last word — a transient GetConfig failure would otherwise leave
    // the terminal on un-persisted sizes until an unrelated action refetched,
    // and on a reconnect the module singleton would keep the PREVIOUS
    // connection's sizes. The bounded reconcile retries through the fenced
    // refetcher, so the first landed read applies the served values through
    // the normal commit — always, not only when this fetch succeeded.
    void reconcileConfigRead(candidate, attempt);
  }
  // Scope to a project on connect: resume the persisted choice if it is still a real
  // project (session-, task-, OR registry-derived), else the most-recently-active default.
  const selectedProject = reconcileProject(sessions, tasks, loadProjectChoice(), null, projectRoots(registeredProjects));
  connectionGeneration++;
  optimisticSessions.reset(sessions);
  resolvingRoute = true;
  store.set({
    phase: "app",
    view: "sessions",
    selectedProject,
    connecting: false,
    loginError: null,
    sessions,
    archive: archiveFromSnapshot(emptyArchive(), archived),
    skippedRepos: skippedRepos ?? [],
    selectedId: pickSelection(sessions, store.get().selectedId),
    live: "connecting",
    focus: "rail",
    activeTab: 0,
    shownTabs: [0],
    openTabs: [],
    paneCount: 1,
    tabError: null,
    mutationError: undefined,
    tasks,
    tasksError,
    projectsError,
    registeredProjects,
  });
  applySessions(sessions, {
    kind: "snapshot", generation: restoreSnapshot,
    operationLockTimeoutMs, operationClockMs, daemonBootId, skippedRepos, archived,
  }, sessions);
  resolvingRoute = false;
  resolveRoute();
  clearLoginRoute();
  startStream(candidate);
  if (pendingRestoreResync) {
    pendingRestoreResync = false;
    requestResync();
  }
}

/** The roots of the daemon's registered projects — the #2456 union input the
 *  derived project lists consume (projectSummaries / pickerProjects /
 *  reconcileProject take roots; the registry's identity fields are what state
 *  keeps the RECORDS for, so a stale registration can be rebound). */
function projectRoots(projects: RegisteredProject[]): string[] {
  return projects.map((p) => p.root);
}

/** Fetches the daemon's registered-project records for the #2456 union, degrading
 *  to none on a transport failure (like the tasks fetch): the union is additive, so a
 *  missing registry just means the derived-from-sessions list until the next
 *  projects.changed resync. The records — not just their roots — are kept: a
 *  registration's id + path_exists are what the rebind affordance needs. */
async function fetchRegisteredProjects(tok: string): Promise<{ projects: RegisteredProject[]; error: string }> {
  try {
    return { projects: await listProjects(tok), error: "" };
  } catch (e) {
    return { projects: [], error: errorText(e) };
  }
}

/** Forgets the token — in memory AND in storage — tears down the push stream +
 *  terminal, and returns to login. This is the "forget the saved token" affordance
 *  now that the credential persists across visits: on a shared machine, or after a
 *  rotation, Disconnect is what makes the next load prompt again. */
function disconnect(loginError: string | null = null, authRequired = store.get().authRequired): void {
  if (loginError && root) clearLoginDraft(root);
  store.set({ loginCondition: loginError ? "expired" : undefined });
  connectionGate.invalidate();
  connectionGeneration++;
  // An in-flight rebind belongs to the connection just torn down; its
  // completions are fenced off, so its guard goes with it.
  rebindInFlight = null;
  pendingRestores.reset();
  optimisticSessions.reset();
  questionsSync.reset();
  answeredSync.reset();
  stopStream();
  closeOverlays();
  token = null;
  clearToken();
  store.set({
    phase: "login",
    view: "sessions",
    selectedProject: null,
    authRequired,
    connecting: false,
    loginError,
    sessions: [],
    selectedId: null,
    live: "connecting",
    focus: "rail",
    activeTab: 0,
    shownTabs: [0],
    openTabs: [],
    paneCount: 1,
    tabError: null,
    questions: [],
    mutationError: undefined,
    tasks: [],
    registeredProjects: [],
    // The hosts-edit capability bit belongs to the connection just torn down —
    // the next daemon may not honour hosts_edit at all, and a stale `true`
    // would arm the send that writes an empty hosts table on it. `busy` goes
    // with it: an in-flight edit's finally is fenced off by the generation
    // bump, so it would never lift the row's buttons itself. So do the earned
    // results: a verdict was probed against THIS connection's host table, and
    // the rows index checks by name alone — a stale "ready" would sit beside a
    // different destination the next daemon saved under the same name.
    hosts: { ...store.get().hosts, editable: null, checks: {}, status: null, busy: [] },
  });
}

// --- keyboard focus (nav vs terminal, #1693) -------------------------------

/** The ordered tab identities of `id` in `list` — the list a retained layout's leaf
 *  ordinals mean something relative to. Empty for a session that isn't there (a
 *  never-shown or just-removed one), which reads as "nothing to remap against". */
function tabIdsOf(list: SessionData[], id: string | null): string[] {
  const s = id ? list.find((x) => x.id === id) : null;
  return s ? sessionTabs(s).map(tabIdentity) : [];
}

/** Each tab's legacy kind:name, parallel to tabIdsOf — pairs a backfilled real id
 *  with the id-less tab it replaced (layout.remapByIdentity, #6001). */
function tabSynthOf(list: SessionData[], id: string | null): string[] {
  const s = id ? list.find((x) => x.id === id) : null;
  return s ? synthIdentities(sessionTabs(s).map((t) => t.kind), sessionTabs(s).map((t) => t.name)) : [];
}

// Resolve only against an authenticated snapshot, never a partially loaded rail.
let resolvingRoute = false;
let routeSelection: string | null = null;
// The session id a deep link (#/session/<id>) to an ARCHIVED session is visiting.
// resolveRoute sets it to its target; applySessions reads it to hold the visited
// session's repo scoped for the visit (reconcileProject's visitedRoot) against the
// #1735 archived-only demotion that would otherwise clear the selection the visit
// just built. A live target's repo is already a project, so visitedRoot only holds
// for an archived target; applySessions clears visitId once the visit ends.
let visitId: string | null = null;
const createSelectionIntent = new CreateSelectionIntent();
function resolveRoute(): void {
  createSelectionIntent.navigate();
  // Each resolution re-derives the visit: a prior visit ends unless this resolution
  // re-establishes it against its target session below.
  visitId = null;
  if (store.get().phase !== "app") {
    stashLoginRoute();
    return;
  }
  const route = parseRoute(location.hash);
  const projectRoute = route ? null : parseProjectRoute(location.hash);
  resolvingRoute = true;
  let lookup = false;
  try {
    const session = route && store.get().sessions.find((s) => s.id === route.session);
    // The live-only startup snapshot leaves the archive out (#6178): an id it does
    // not hold may be an archived session, which one read by id settles.
    lookup = !session && route !== null && store.get().archive.lazy && store.get().archive.total > 0;
    if (session?.id) {
      if (session.worktree?.repo_path) switchProject(session.worktree.repo_path);
      store.set({ statusFilter: withKind(durableFilter, operatorKind(session), true) });
      openFromRail(session.id);
      // Track the target ONLY when it is already archived at route resolution: the
      // hold exists to defeat the #1735 archived-only demotion for an archived-row
      // visit, and a live target's repo is already a project. Gating here closes the
      // window between this assignment and the next applySessions commit — without
      // it, a live visit (track set, applySessions not yet run) would become a held
      // archived visit if another client archived the target before the next commit,
      // bypassing the demotion the delete flow needs (#1735).
      visitId = isArchived(session) ? session.id : null;
    } else if (lookup && route) {
      void resolveArchivedRoute(route.session, createSelectionIntent.snapshot());
    } else if (projectRoute) {
      // A project link (the switcher's rows, opened in a new tab): land on that
      // project's sessions view with nothing selected, like a menu click would.
      const { sessions, tasks, registeredProjects } = store.get();
      const known = pickerProjects(sessions, tasks, projectRoots(registeredProjects))
        .includes(projectRoute.project);
      if (known) {
        switchProject(projectRoute.project);
        store.set({ selectedId: null, view: "sessions", focus: "rail", activeTab: 0 });
      } else {
        showTransientNotice("No project at that path in this daemon");
      }
    } else {
      store.set({ selectedId: null, view: "sessions", focus: "rail", activeTab: 0 });
      if (route) showTransientNotice("No session with that id in this daemon");
    }
  } finally {
    resolvingRoute = false;
    const id = store.get().selectedId;
    // A pending archived lookup owns the hash until it answers.
    if (!lookup) replaceRoute(id ? { session: id } : null);
  }
}

/** Resolves a deep link to a session the live-only snapshot did not hold: reads it
 *  by id, adopts it when it is an archived row, and re-runs the route against the
 *  list that now has it. An id the daemon does not know is the same "no such
 *  session" the route reported before the archive became lazy. A read that fails
 *  for a NON-auth reason (transport / 5xx, neither a token problem) is "could not
 *  check", not "gone" — the distinction adoptSessionsById documents ("Throws when
 *  the read fails, so the caller can tell 'gone' from 'could not check'") and
 *  loadArchivedPage's error+Retry path draws: the lookup is left unsettled and the
 *  #/session/<id> hash is kept, so a refresh or full reconnect (which re-runs
 *  resolveRoute against location.hash) can re-resolve the still-present fragment
 *  instead of being false-reported as a deleted session and erased in place. */
async function resolveArchivedRoute(id: string, ticket: number): Promise<void> {
  const tok = token;
  const generation = connectionGeneration;
  const fence = optimisticSessions.snapshotFence();
  let rows: SessionData[] = [];
  try {
    if (tok !== null) rows = await fetchSessionsById(tok, [id]);
  } catch (e) {
    if (tok !== null && token === tok && shouldForgetToken(e)) {
      disconnect(describeError(e), true);
      return;
    }
    // The daemon never answered (transport failure `ApiError(0, …)` or a 5xx,
    // neither of which shouldForgetToken covers): this is "could not check", not
    // "gone". Falling through with `rows === []` would settle the lookup as
    // missing() — false-reporting the session as deleted, resetting the pane,
    // and replaceRoute(null)-erasing the #/session/<id> fragment so the shared
    // deep link is lost on a momentary blip. Instead leave the lookup unsettled
    // so the hash stays owned until a successful answer, and a refresh or full
    // reconnect (which re-runs resolveRoute against location.hash) can re-resolve
    // the still-present fragment. Surface a "could not check" notice so the user
    // is not left with a silently empty pane — but only while THIS navigation is
    // still the user's latest: a rail click / new hash / back-forward since the
    // read was issued (settleLookup's staleness contract) means the user moved
    // on, and toasting about a session they navigated away from would itself be
    // a false report. A disconnect during the read already surfaced its own
    // feedback, so the notice is gated on the connection being unchanged too.
    if (
      tok !== null && token === tok && connectionGeneration === generation &&
      createSelectionIntent.isCurrent(ticket)
    ) {
      showTransientNotice(
        `Could not look up that session: ${errorText(e)} The link is preserved — try again.`,
      );
    }
    return;
  }
  if (token !== tok || connectionGeneration !== generation) return;
  // The one terminal state of an unknown id: the empty pane (the previous
  // selection must not linger), one toast, and the URL reset to /.
  const missing = (): void => {
    store.set({ selectedId: null, view: "sessions", focus: "rail", activeTab: 0 });
    showTransientNotice("No session with that id in this daemon");
    replaceRoute(null);
  };
  settleLookup(createSelectionIntent, ticket, id, rows, {
    found: (row) => {
      if (optimisticSessions.adopt([row], fence).length === 0) {
        // An event newer than the read refused it. If that event already put the
        // session in the model, the route resolves against that row; only a row
        // the model does not hold is genuinely missing (a kill, #6209).
        if (store.get().sessions.some((s) => s.id === id)) resolveRoute();
        else missing();
        return;
      }
      applySessions(optimisticSessions.project());
      resolveRoute();
    },
    missing,
  });
}

/** Reads the sessions with these stable ids that the lazy startup snapshot left out
 *  (archived rows) and adopts them into the model, so an item's runs can open and
 *  restore a session the Sessions archive filter has not paged in yet. Throws when
 *  the read fails, so the caller can tell "gone" from "could not check". */
async function adoptSessionsById(ids: string[]): Promise<void> {
  const tok = token;
  if (tok === null) return;
  const known = new Set(store.get().sessions.map((s) => s.id));
  const want = ids.filter((id) => !known.has(id));
  if (want.length === 0) return;
  const generation = connectionGeneration;
  const fence = optimisticSessions.snapshotFence();
  const rows = await fetchSessionsById(tok, want);
  if (token !== tok || connectionGeneration !== generation) return;
  if (optimisticSessions.adopt(rows, fence).length > 0) applySessions(optimisticSessions.project());
}

/** Moves the rail selection to a session by its stable id and puts the keyboard in
 *  rail-nav mode. This is the keyboard path (j/k): selecting a row never steals the
 *  keyboard into the terminal — you attach explicitly with Enter. Resetting focus to
 *  "rail" here also clears any stale "terminal" mode left by a since-disposed
 *  terminal, so j/k keep working after the selected session goes away. The active tab
 *  follows the layout the split view will actually show (settledTab) — a session shown
 *  before keeps its retained pane, and only one never shown starts on its agent tab. */
function moveSelection(id: string): void {
  createSelectionIntent.navigate();
  clearTabError();
  store.set({
    selectedId: id,
    focus: "rail",
    // Clamped like syncSplit's initialTab, so the store's claim and the pane's binding
    // are the same statement even if the roster shrank since the tree was retained.
    activeTab: clampActiveTab(store.get().sessions, id, splitView.settledTab(id, tabIdsOf(store.get().sessions, id), tabSynthOf(store.get().sessions, id))),
  });
}

/** The click/Enter path: selects the session AND hands the keyboard to its terminal
 *  (attach). moveSelection rebuilds the terminal synchronously (via rerender), so
 *  focusTerminal then focuses the fresh instance. Also switches to the sessions view:
 *  this is the projects pane's jump-to-session affordance too (a project's session
 *  row calls open), so opening a session always lands on the sessions view. */
function openFromRail(id: string): void {
  if (store.get().view !== "sessions") {
    store.set({ view: "sessions" });
  }
  moveSelection(id);
  focusTerminal();
}

/** Gives the keyboard to the selected session's FOCUSED pane (attach): keys now reach
 *  the agent. The xterm focus event echoes back through onFocusChange and confirms
 *  the "terminal" mode.
 *
 *  When the focused pane has NO terminal — a web or VS Code tab, which renders an
 *  iframe — there is nothing to attach to, so we fall back to the rail instead of
 *  claiming "terminal" mode over a terminal that does not exist. That state strands
 *  the user: nav.ts resolves every key but the ctrl+] detach to {kind:"none"} while
 *  focus is "terminal", so j/k/digits/t/w reach neither an xterm nor the rail handler
 *  and are silently swallowed until ctrl+] (or a non-keyboard rail exit).
 *
 *  The decision lives HERE, behind SplitView.focus()'s boolean, rather than at each
 *  call site: openTab, createSessionTab and openFromRail all route through this
 *  function, so a new caller (or a new tab kind without a PTY) cannot drift back into
 *  the bug. The rail — not the iframe — is the fallback because rail keys keep working
 *  there, and a cross-origin iframe's focus is not reliably observable anyway.
 *  switchTab already sets focus:"rail" for exactly this reason. */
function focusTerminal(): void {
  const selected = selectedSessionData();
  if (!selected || !isOpenableSession(selected)) {
    // A kill-only startup-unknown row has a stable management target but no
    // confirmed runtime binding. Keep every caller behind the same daemon-owned
    // lifecycle fence as row clicks; focusing whatever SplitView happens to
    // retain would turn an explicit teardown capability into attach authority.
    focusRail();
    return;
  }
  if (!splitView.focus()) {
    focusRail();
    return;
  }
  store.set({ focus: "terminal" });
}

/** Returns the keyboard to the rail (ctrl+] / detach, or a non-keyboard rail exit):
 *  blurs every pane so document-level j/k navigate again. */
function focusRail(): void {
  store.set({ focus: "rail" });
  splitView.blur();
}

// --- top-level view switching (#1592 Phase 5 PR8) --------------------------

/** Switches the top-level view (sessions | tasks). Leaving the sessions
 *  view hands the keyboard back to the rail AND blurs the (still-live but now hidden)
 *  terminal, so a stray key in the tasks view never leaks to the agent — the
 *  view switch composes with the #1694 focus model instead of fighting it. Switching
 *  INTO the tasks view refreshes the task list so it is current on arrival. */
function switchView(view: View): void {
  createSelectionIntent.navigate();
  if (store.get().view === view) {
    return;
  }
  clearTabError();
  if (view !== "sessions") {
    splitView.blur();
    // Tasks and Config have no terminal and hide the button: stop listening (#8736).
    voiceInput().abort();
  }
  store.set({ view, focus: "rail" });
  if (view === "tasks") {
    refreshTasks();
  }
  if (view === "config") {
    refreshConfig();
    // The accounts read rides with the config read for the same reason: the
    // section shows them as they are NOW, including an account registered from
    // the CLI or logged in from the TUI since this tab was opened.
    refreshAccounts();
    // And the usage report (#2983): a session parked at a limit since this tab
    // was opened is exactly the signal the section exists to show.
    refreshQuota();
    // And the hosts-edit capability bit (#5571 W10.5): the Hosts section's
    // mutating controls stay refused until it answers true.
    refreshHostsCapability();
  }
}

/**
 * Shows/hides one session state in the rail (feat: hide archived by default) and
 * persists the whole filter so the choice sticks per browser.
 *
 * The SELECTION is deliberately left alone, even when this hides the selected row.
 * The filter governs what the rail draws, not what you are attached to: a session's
 * state changes on its own (a Ready agent starts working the moment it is prompted),
 * so tying detach to visibility would rip the terminal out from under a user who
 * filtered to "Ready" and then typed into one. The row leaves the rail; the pane
 * keeps streaming, and the rail re-highlights it when its state is shown again.
 */
function setStatusFilter(kind: OperatorKind, on: boolean): void {
  const next = withKind(durableFilter, kind, on);
  durableFilter = next;
  persistFilter(next);
  // A new filter reveals its matches, held folds included (#8906).
  store.set({ statusFilter: next, treeFolded: undefined });
}

/** Opens or folds the rows under a rail row (#8899). An opening is saved for this
 *  device; a fold is saved too, and also holds against the selection's own
 *  opening of its ancestors until the selection moves. */
function setFold(id: string, open: boolean): void {
  const state = store.get();
  const was = state.treeOpen ?? [];
  const next = open ? [...was.filter((v) => v !== id), id] : was.filter((v) => v !== id);
  const held = state.treeFolded?.selectedId === state.selectedId ? state.treeFolded.ids : [];
  store.set({
    treeOpen: persistTreeOpen(next, state.sessions),
    treeFolded: { selectedId: state.selectedId, ids: open ? held.filter((v) => v !== id) : [...held, id] },
  });
}

/** Restores the default filter — every state but archived. */
function resetStatusFilter(): void {
  const next = defaultFilter();
  durableFilter = next;
  persistFilter(next);
  // A new filter reveals its matches, held folds included (#8906).
  store.set({ statusFilter: next, treeFolded: undefined });
}

/** Switches the active project (redesign PR2): persist the explicit choice so a
 *  reload resumes it, scope the rail + views to `root`, and drop a selection that
 *  doesn't belong to the new project (its terminal detaches). The in-memory update
 *  is a no-op when already on that project, but persistence is still load-bearing:
 *  reconciliation can choose this valid fallback while storage names a project that
 *  just disappeared (#2276). */
function switchProject(root: string): void {
  createSelectionIntent.navigate();
  persistProjectChoice(root);
  if (store.get().selectedProject === root) {
    return;
  }
  clearTabError();
  // Keep the current selection only if it lives in the newly selected project; else
  // clear it so the main pane returns to its empty state instead of showing a session
  // hidden from the scoped rail.
  const sel = selectedSessionData();
  const keep = sel && sel.worktree?.repo_path === root ? store.get().selectedId : null;
  splitView.blur();
  // A KEPT selection keeps its pane too, so its active tab is whatever that pane shows
  // — not 0, which would desync the bar from it (#1855, same as moveSelection).
  store.set({
    selectedProject: root,
    selectedId: keep,
    focus: "rail",
    activeTab: keep
      ? clampActiveTab(store.get().sessions, keep, splitView.settledTab(keep, tabIdsOf(store.get().sessions, keep), tabSynthOf(store.get().sessions, keep)))
      : 0,
  });
}

// --- lifecycle actions (modals) --------------------------------------------

/** The currently selected session's stable id + display title, or null if none.
 *  The id is the collision-proof key the daemon resolves actions by; the title is
 *  for the modal chrome and the daemon's lifecycle event (#1592 Phase 5 follow-up). */
function selectedSession(): { id: string; title: string } | null {
  const { sessions, selectedId } = store.get();
  const s = sessions.find((x) => x.id === selectedId);
  // A legacy/disk-only row may carry no id; send "" and the daemon falls back to
  // its title lookup, exactly as before this fix (the id is the fast path, not a
  // hard requirement).
  return s ? { id: s.id ?? "", title: s.title } : null;
}

let restoreModalFocus: (() => void) | null = null;
/** Advances on every dialog open and close, so an async read that mounts a dialog
 *  (the delete confirm's branch read, #6233) can tell a newer dialog or a close
 *  superseded it while it was in flight. */
let modalGeneration = 0;
let stopModalProjectionWatch: (() => void) | null = null;

/** Closes and clears the open modal, if any. */
function closeModal(): void {
  modalGeneration++;
  if (modal) {
    const restoreFocus = restoreModalFocus;
    restoreModalFocus = null;
    stopModalProjectionWatch?.();
    stopModalProjectionWatch = null;
    modal.close();
    modal = null;
    restoreFocus?.();
  }
}

/** Closes the open config-assistant overlay, if any: disposes its terminal and reaps
 *  the assistant. Idempotent — the controller's own close() latches. */
function closeConfigAssistant(): void {
  if (configAssistant) {
    configAssistant.close();
    configAssistant = null;
  }
}

/** Closes any open account-login overlay and its terminal stream. */
function closeAccountLogin(): void {
  accountLogin?.close();
  accountLogin = null;
}

/** Reaps every imperative overlay owned by modalHost. Keep the complete owner list
 *  here so host teardown and replacement cannot orphan a controller by omission. */
function closeOverlays(): void {
  closeModal();
  closeConfigAssistant();
  closeAccountLogin();
}

/** The only opener-facing path to modalHost: reap every current owner before giving
 *  a constructor access to the shared mount point. A new overlay gets replacement
 *  semantics by using this seam instead of reproducing the owner list. */
function mountOverlay<T>(open: (mountHost: HTMLElement) => T): T {
  closeOverlays();
  return open(modalHost);
}

interface ModalInvoker {
  sessionId?: string;
  actionLabel: string | null;
  header: boolean;
}

/** Stable return identity survives optimistic removal and retained-dialog remounts. */
function captureModalInvoker(): ModalInvoker {
  const focused = document.activeElement as HTMLElement | null;
  const row = focused?.closest(".af-row");
  return {
    sessionId: row?.querySelector<HTMLElement>("[data-session-id]")?.dataset.sessionId,
    actionLabel: focused?.getAttribute("aria-label") ?? null,
    header: !row && !!focused?.closest(".af-term-head"),
  };
}

/** Mounts a fresh modal, replacing any currently open overlay. Controllers are
 *  reaped before their DOM is replaced so no hidden terminal keeps streaming. */
function openModal(m: ModalHandle, focusCard = false, explicitInvoker?: ModalInvoker): void {
  modalGeneration++;
  mountOverlay((mountHost) => {
    const focused = document.activeElement as HTMLElement | null;
    const invoker = explicitInvoker ?? captureModalInvoker();
    const { sessionId, actionLabel } = invoker;
    const row = explicitInvoker ? !invoker.header && sessionId : focused?.closest(".af-row");
    const header = invoker.header ? root?.querySelector<HTMLElement>(".af-term-head") : null;
    if (focusCard || row) {
      restoreModalFocus = () => {
        const canFocus = (el: HTMLElement | null | undefined): el is HTMLElement =>
          !!el && el.isConnected && el !== document.body && !el.matches(":disabled") &&
          el.getClientRects().length > 0 && getComputedStyle(el).visibility === "visible";
        // Header actions do not live in the rail; return to their invoking control.
        if (!row && !explicitInvoker && canFocus(focused)) {
          focused.focus({ preventScroll: true });
          return;
        }
        if (!row && header?.isConnected) {
          // Pending-state reconciliation can replace the original header button.
          const action = actionLabel ? header.querySelector<HTMLButtonElement>(`button[aria-label="${CSS.escape(actionLabel)}"]`) : null;
          const target = canFocus(action) ? action : header.querySelector<HTMLButtonElement>(".af-term-more");
          if (canFocus(target)) {
            target.focus({ preventScroll: true });
            return;
          }
        }
        // A phone row action closes the drawer before mounting its dialog. Hidden
        // rail controls still have rectangles, but cannot receive keyboard focus.
        const toggle = root?.querySelector<HTMLButtonElement>(".af-nav-toggle");
        if (!root?.querySelector(".af-app.af-nav-open") && canFocus(toggle)) {
          focusRail();
          toggle.focus({ preventScroll: true });
          return;
        }
        focusRail();
        const menu = sessionId ? root?.querySelector<HTMLElement>(`[data-session-id="${CSS.escape(sessionId)}"]`) : null;
        const action = actionLabel ? menu?.querySelector<HTMLButtonElement>(`button[aria-label="${CSS.escape(actionLabel)}"]`) : null;
        const target = canFocus(action) ? action : menu?.querySelector<HTMLButtonElement>("button");
        if (canFocus(target)) target.focus({ preventScroll: true });
        else {
          const rail = root?.querySelector<HTMLElement>(".af-rail");
          if (canFocus(rail)) { rail.tabIndex = -1; rail.focus({ preventScroll: true }); }
        }
      };
    }
    modal = m;
    mountHost.replaceChildren(m.el);
    // Reinstall this handle's Tab trap. A fresh modal already installed it in
    // modalChrome, so this reaps and re-adds the same listener (a no-op); a
    // retained handle remounted after a refused RPC — openModal re-inserts the
    // existing el without rebuilding it — had its trap reaped by any modalChrome
    // that ran in between (an intervening modal opened and closed), so the
    // reopened error dialog would otherwise have no Tab containment.
    m.reactivate?.();
    if (focusCard) m.el.querySelector<HTMLElement>(".af-modal-card")?.focus({ preventScroll: true });
  });
}

/** Opens the `?` keys overlay (#8270): the static legend of the keyboard model,
 *  generated from the same KEY_BINDINGS table decideKey dispatches on. Both entry
 *  points land here — the `?` key (a nav-mode binding) and the appbar's Keys
 *  button. focusCard puts focus inside the dialog (there is no field to focus),
 *  and closeModal restores it on Escape / `?` / Close. */
function openKeysOverlay(): void {
  openModal(keysOverlay(() => closeModal()), true);
}

/** Opens the conversational config assistant (#2467): spawn-or-reuse, stream into a
 *  chat overlay, reap on close. Needs a token (a tokenless "" client is authorized —
 *  only a null token, "not authorized yet", is refused). One at a time. */
function doOpenConfigAssistant(): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  configAssistant = mountOverlay((mountHost) => openConfigAssistant({
    token: tok,
    mountHost,
    onClosed: () => {
      configAssistant = null;
    },
  }));
}

/** Opens the new-session modal, its picker seeded from the live projects. Submit
 *  closes immediately: the daemon publishes its authoritative OpCreating row on
 *  the events stream, then either replaces it with the completed projection or
 *  removes it. A failure surfaces through the shared operation toast because the
 *  form is deliberately no longer held open by the RPC. */
function newSession(): void {
  const invoker = captureModalInvoker();
  const projects = pickerProjects(store.get().sessions, store.get().tasks, projectRoots(store.get().registeredProjects));
  openModal(
    newSessionModal(projects, store.get().selectedProject, {
      // The backend catalog is per-repo and read at choose time (#1933), so the
      // modal asks for the picked project's on open and on every project change.
      // Tokenless ("") is a valid credential (#1696), so a null token — not a
      // falsy one — is the "not authorized yet" case.
      loadBackends: (repoPath: string) => (token === null ? Promise.reject(new Error("not authorized")) : listBackends(repoPath, token)),
      // The agent catalog, same contract (#1970): the daemon owns the enum.
      loadPrograms,
      // The credential-account registry (#3844): the daemon owns it, and it lives
      // on the daemon's host rather than in any repo — but the account default it
      // reports is the project's (#3386), so this follows the project picker.
      loadAccounts: loadCreateAccounts,
      // The autocreate-name suggestion (#2470): the daemon owns the wordlist, so
      // the web asks rather than generating a name of its own.
      suggestName: () => (token === null ? Promise.reject(new Error("not authorized")) : suggestSessionName(token)),
      onSubmit: (values: CreateSessionInput) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        clearTabError();
        // Latch the detached form against a duplicate submit, then release the UI
        // immediately. Project Creating before sending the RPC; only the daemon
        // response may replace this local identity with an attachable session.
        m.setBusy(true);
        closeModal();
        const requestedAccount = values.account ?? "";
        const navigationAtSubmit = createSelectionIntent.submit();
        const mutation = optimisticSessions.beginCreate(values);
        applySessions(optimisticSessions.project());
        void createSession(values, tok)
          .then((created) => {
            if (!created || typeof created.title !== "string") throw new Error("The daemon response did not identify the created session.");
            if (!optimisticSessions.succeed(mutation, created)) return;
            requestResync();
            // Preserve later create submissions and navigation while the RPC was pending.
            const maySelect = createSelectionIntent.isCurrent(navigationAtSubmit) && store.get().view === "sessions";
            applySessions(optimisticSessions.project());
            if (created.id && maySelect && store.get().selectedProject === values.repoPath &&
                store.get().sessions.some(session => session.id === created.id)) {
              store.set({ selectedId: created.id, activeTab: 0, tabError: null });
            }
            // Version skew on the account field (#3844): a daemon predating account
            // support drops it silently, and the row just selected is about to be
            // shown — and reported by every later surface — as the session the user
            // asked for. Checked against what came BACK, because the daemon is the
            // authority on what it stored, and SURFACED rather than thrown: the
            // session exists, so the message names it as something to remove instead
            // of implying the create failed.
            //
            // It runs AFTER the upsert, not before, because the store.set above
            // carries `tabError: null` — raising the notice first would have it
            // cleared by the very update that puts the wrongly-scoped row on screen.
            const skew = accountSkewMessage(requestedAccount, created);
            if (skew !== "") {
              surfaceTabError(new Error(skew));
            }
          })
          .catch((e) => {
            const uncertain = isMutationOutcomeUncertain(e);
            const outcome = optimisticSessions.reject(mutation, uncertain);
            if (outcome === "stale") return;
            applySessions(optimisticSessions.project());
            // The daemon publishes session.killed for the provisional id. Resync as a
            // direct fallback so even a missed delete event cannot strand a
            // phantom creating row, and surface the daemon's unmodified error text.
            requestResync();
            if (outcome !== "reverted") {
              surfaceMutationError(outcome === "uncertain"
                ? new Error(`The create response could not confirm the outcome. ${errorText(e)}`)
                : e, outcome);
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
            // If another overlay has taken the slot or the credential moved on, the
            // outcome notice is the path — openModal would reap a live assistant/login
            // overlay (the create modal closes itself before awaiting the RPC, so the
            // slot may be reoccupied by the time a definitive refusal arrives).
            if (!modal && !configAssistant && !accountLogin && token === tok) {
              openModal(m, true, invoker);
              m.el.querySelector<HTMLElement>(".af-modal-card input, .af-modal-card select, .af-modal-card textarea")
                ?.focus({ preventScroll: true });
            }
            else surfaceMutationError(e);
          });
      },
      onCancel: closeModal,
    }),
  );
}

/** Opens the kill/archive/restore confirm modal for the rail row that invoked it.
 *  This cannot derive its target from selection now that hover exposes actions on
 *  unselected rows (#2223). Restore remains the reverse of archive (#1932). */
function openConfirm(
  action: "kill" | "archive" | "restore", session: ActionableSession | KillableSession,
  invoker: ModalInvoker = captureModalInvoker(),
): void {
  if (action === "restore" && pendingRestores.has(session.id)) return;
  const target = { id: session.id, title: session.title };
  const dialogGeneration = ++modalGeneration;
  const immediateRestore = action === "restore" && !restoreRequiresConfirmation(session);
  const mountConfirmation = (m: ModalHandle) => {
    openModal(m, true, invoker);
  };
  const onConfirm = () => {
    const tok = token;
    // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
    if (tok === null || !modal) {
      return;
    }
    const latest = store.get().sessions.find(s => s.id === target.id);
    if (action === "kill" && !latest) {
      modal.setError("This session is no longer available to delete.");
      return;
    }
    if (action === "restore" && pendingRestores.has(target.id)) return;
    const m = modal;
    const requestGeneration = action === "restore" ? connectionGeneration : 0;
    const mutation = action === "restore" ? null : optimisticSessions.begin(action, latest ?? session);
    const captureArchiveSuccess = action === "archive"
      ? pendingRestores.captureArchiveSuccess(target.id) : null;
    if (action !== "restore" && !mutation) return;
    m.setBusy(true);
    if (mutation) {
      closeModal();
      applySessions(optimisticSessions.project());
    }
    const run =
      action === "kill"
        ? killSession(target.id, target.title, tok)
        : action === "archive"
          ? archiveSession(target.id, target.title, tok)
          : pendingRestores.run(target.id, daemonBootId => restoreSession(
            target.id, target.title, tok, daemonBootId ?? undefined,
          ),
            isActionableSession(session) && session.lifecycle_action === "restore");
    if (!run) return;
    void run.then(() => {
      if (action === "restore" && (requestGeneration !== connectionGeneration || token !== tok)) {
        // PendingRestores owns the reconnect-aware confirming Snapshot. Suppress
        // only the old connection's modal work here.
        return;
      }
      if (mutation) {
        captureArchiveSuccess?.();
        if (!optimisticSessions.succeed(mutation)) return;
        applySessions(optimisticSessions.project());
        requestResync();
      } else {
        if (modal === m) closeModal();
        // PendingRestores starts and awaits the confirming Snapshot before it
        // schedules another reconciliation attempt.
      }
    }).catch((e) => {
      if (action === "restore" && (requestGeneration !== connectionGeneration || token !== tok)) {
        // The request survived reconnect; refresh the current connection without
        // publishing the old connection's modal or error into it.
        if (token !== null && store.get().phase === "app") requestResync();
        else pendingRestoreResync = true;
        return;
      }
      if (mutation) {
        const committed = isMutationCommittedError(e);
        const outcome = committed
          ? (optimisticSessions.succeed(mutation) ? "confirmed" : "stale")
          : optimisticSessions.reject(mutation, isMutationOutcomeUncertain(e));
        if (committed || outcome === "confirmed") captureArchiveSuccess?.();
        if (outcome === "stale") return;
        applySessions(optimisticSessions.project());
        requestResync();
        if (outcome !== "reverted") {
          surfaceMutationError(outcome === "uncertain"
            ? new Error(`The ${action === "kill" ? "Delete session" : action} outcome could not be confirmed. ${errorText(e)}`)
            : e, outcome);
          return;
        }
        m.setBusy(false);
        m.setError(errorText(e));
        // If another overlay has taken the slot, the outcome notice is the path —
        // mountConfirmation → openModal → mountOverlay would reap a live
        // assistant/login overlay (the confirm modal closes itself before awaiting
        // the RPC, so the slot may be reoccupied by the time a definitive refusal
        // arrives).
        if (!modal && !configAssistant && !accountLogin) mountConfirmation(m);
        else surfaceMutationError(e);
        return;
      }
      if (isMutationCommittedError(e)) {
        if (modal === m) closeModal();
        requestResync();
        surfaceMutationError(e, "confirmed");
        return;
      }
      if (isMutationOutcomeUncertain(e)) {
        if (modal === m) closeModal();
        requestResync();
        surfaceMutationError(new Error(`The ${action === "kill" ? "Delete session" : action} outcome could not be confirmed. ${errorText(e)}`), "uncertain");
        return;
      }
      const showRefusal = () => {
        m.setBusy(false);
        m.setError(errorText(e));
        // A dismissed confirm dialog (Escape or backdrop click while the restore
        // RPC runs) detaches this handle — the refusal must reach a persistent
        // surface instead of vanishing into the detached element. Parity with
        // the rebind flow's `if (modal !== m) surfaceTabError(e)` guard.
        if (modal !== m) surfaceMutationError(e);
      };
      // A definitive guarded refusal may come from a replacement daemon. Keep
      // every restore entry point fenced until an accepted Snapshot refreshes
      // the boot id used by the request. Failed probes retry through the ledger's
      // reconciliation backoff. The UI still belongs to the same connection only
      // if both ownership guards survive that wait.
      if (action === "restore") {
        void pendingRestores.waitForRefusalResync(target.id).then(() => {
          if (requestGeneration !== connectionGeneration || token !== tok) return;
          showRefusal();
        });
      } else showRefusal();
    });
  };
  const mountWith = (keptBranch?: KeptBranch): void => {
  mountConfirmation(
    confirmModal({
      keptBranch,
      action,
      sessionTitle: target.title,
      immediateRestore,
      archived: isArchived(session),
      offBox: isOffBoxWorkspace(session),
      externalWorktree: session.worktree?.external_worktree === true,
      branchCreatedByUs: session.worktree?.branch_created_by_us === true,
      onConfirm,
      onCancel: closeModal,
    }),
  );
  if (immediateRestore) onConfirm();
  };
  // The delete copy names a branch the delete leaves in the repo, so read the
  // worktree's HEAD now, before the user is asked (#6233).
  if (action === "kill" && !isOffBoxWorkspace(session) && session.worktree?.external_worktree !== true) {
    // The read can outlive the gesture: it mounts only while this is still the
    // newest dialog request and no navigation has happened (#6205's ticket).
    const ticket = createSelectionIntent.snapshot();
    const generation = connectionGeneration;
    void fetchKeptBranch(target.id, target.title, token ?? "").then((kept) => {
      if (modalGeneration !== dialogGeneration || !createSelectionIntent.isCurrent(ticket) || connectionGeneration !== generation) return;
      mountWith(kept);
    });
  } else {
    mountWith();
  }
}

/** Opens the delete-project confirm for a project row (#1735). On confirm it
 *  archives the repo's regular live sessions, tears down in-place ones, and
 *  removes any durable project registration via DeleteProject; the lifecycle
 *  events + projects.changed resync the rail and drop the project from the view.
 *
 *  The dialog's counts are the terms of that consent, so it states only counts
 *  the projection observed (#7201): while the projection is stale or incomplete
 *  it reads "Could not check live sessions" and Delete project is disabled. It
 *  watches the projection while it waits for an answer and restates itself
 *  whenever what it would say changes — counts that move, or a check that lands
 *  or lapses — and the confirm re-reads the statement before acting, so a
 *  delete never goes out on a statement the dialog no longer makes. The watch
 *  pauses while a confirmed delete is in flight and resumes if it is refused;
 *  `refusal` carries that refusal into a restated dialog, so the user still sees
 *  why the last attempt failed. */
function openDeleteProject(root: string, label: string, invoker?: ModalInvoker, refusal?: string): void {
  const statementNow = () => deleteProjectStatement(store.get(), sessionsSettled, root);
  const stated = statementNow();
  if (invoker === undefined) {
    invoker = captureModalInvoker();
    // A user's open asks for the re-read an unsettled statement waits on: the
    // one the stream's last open requested may have failed, and nothing else
    // would ask again. Restatements below do not, or each would supersede the
    // re-read it is waiting for.
    if (!stated.checked && store.get().live === "open" && !sessionsSettled) requestResync();
  }
  const restate = (carry?: string) => openDeleteProject(root, label, invoker, carry);
  const watchStatement = (carry?: string) => {
    stopModalProjectionWatch?.();
    const reconcile = () => {
      if (!sameDeleteProjectStatement(statementNow(), stated)) restate(carry);
    };
    stopModalProjectionWatch = store.subscribe(reconcile);
    reconcile();
  };
  openModal(
    confirmDeleteProjectModal({
      projectLabel: label,
      statement: stated,
      onConfirm: () => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        if (!sameDeleteProjectStatement(statementNow(), stated)) {
          restate();
          return;
        }
        if (!stated.checked) return;
        // Answered: the counts this delete acts on are the ones just confirmed,
        // so the dialog stops restating itself — its own archive events would
        // otherwise redraw it mid-flight.
        stopModalProjectionWatch?.();
        stopModalProjectionWatch = null;
        const m = modal;
        m.setBusy(true);
        const connection = connectionGeneration;
        void projectColorWriter.cancel(root).then(async () => {
          if (!isCurrentConnection(connection, tok)) return;
          // A registration whose outcome never reached us can still commit
          // daemon-side: a delete sent now would run first as a no-op and the
          // registration would land after it. Re-drive the idempotent call so
          // the registration is determinate before the delete.
          const learned = projectColorRegistrations.get(root);
          if (learned && "uncertain" in learned) {
            try {
              await registerProject(root, tok);
            } catch (e) {
              if (!isMutationCommittedError(e) && isMutationOutcomeUncertain(e)) {
                if (modal === m) closeModal();
                requestResync();
                refreshRegisteredProjects();
                surfaceTabError(new Error(`The project registration outcome could not be confirmed. ${errorText(e)}`));
                return;
              }
              // Committed or determinately refused: either way the record's
              // fate is settled, so the delete is safe to send.
            }
            projectColorRegistrations.delete(root);
          }
          // The registration recovery await may outlive the credential it ran
          // under: re-fence so a disconnect or re-login cannot let the delete
          // land with the old token.
          if (!isCurrentConnection(connection, tok)) return;
          return deleteProject(root, tok)
            .then(() => {
              projectColorRegistrations.delete(root);
              if (modal === m) closeModal();
            })
            .catch((e) => {
              if (isMutationCommittedError(e)) {
                projectColorRegistrations.delete(root);
                if (modal === m) closeModal();
                requestResync();
                refreshRegisteredProjects();
                surfaceTabError(e);
                return;
              }
              m.setBusy(false);
              m.setError(errorText(e));
              // Interactive again: the dialog goes back to stating the current
              // projection, at once if it moved while the request was out.
              if (modal === m) watchStatement(errorText(e));
            });
        });
      },
      onCancel: closeModal,
    }),
    false,
    invoker,
  );
  if (refusal !== undefined) modal?.setError(refusal);
  // openModal's close of the previous dialog dropped any earlier watch, so this
  // is the only one live.
  watchStatement(refusal);
}

/** Opens the add-project modal (#2456): the user names a path to a git checkout
 *  on the daemon host — typed, or picked in the #2788 directory browser above the
 *  field — and RegisterProject resolves+validates it. A rejection (not a git repo,
 *  unreadable) is shown inline (the daemon's own message, via errorText — NOT the
 *  login-framed describeError) and the modal stays open to correct; on success the
 *  modal closes.
 *
 *  A GIT URL instead takes the RegisterProject url half (W9.10, mirrors
 *  `af projects add <url>` and the TUI's add prompt): the daemon clones it on
 *  its own host inside the request, which can run for minutes, so the modal
 *  closes and the outcome is reported the way a session create's is — a
 *  definite refusal remounts the form with the daemon's message and the typed
 *  URL intact, an outcome that never arrived is reported unknown, and a
 *  success is already visible through the echoed projects.changed.
 *
 *  The registered repo appears in the switcher and is selectable in the New session
 *  picker IMMEDIATELY — no session required (the #2456 union: projectSummaries /
 *  pickerProjects ∪ the daemon's registry, listProjects). The write closes the modal;
 *  the daemon's echoed projects.changed event drives refreshRegisteredProjects, which
 *  refetches the registry and surfaces the new project — so the add is observable
 *  without a reload. */
function openAddProject(): void {
  const invoker = captureModalInvoker();
  openModal(
    addProjectModal({
      // #2788: the picker's daemon read. The token is resolved PER CALL, not
      // captured when the modal opens, so a re-login mid-browse keeps working.
      loadDirectory: (path: string) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null) {
          return Promise.reject(new Error("not connected"));
        }
        return listDirectory(path, tok);
      },
      // The daemon's own message ("cannot read /x: permission denied"), never the
      // login-framed describeError — a refused directory is not an auth failure.
      errorText,
      onSubmit: (value: string) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        if (looksLikeGitURL(value)) {
          // A URL is cloned by the daemon on ITS host (W9.10), inside the
          // request — a large repo can run for minutes, far past anything a
          // held-busy modal should wait on. Latch the detached form, close the
          // modal, and report like a create: the picker said "the project
          // appears when the registration lands", and projects.changed keeps
          // that promise without any row pretending to know the clone's state.
          m.setBusy(true);
          closeModal();
          showTransientNotice(`Cloning ${value} on the daemon host — the project appears in the switcher when it lands.`);
          void registerProjectURL(value, tok)
            .then(() => {
              refreshRegisteredProjects();
            })
            .catch((e) => {
              if (isMutationOutcomeUncertain(e)) {
                // A clone may still have landed (or still be running): re-read
                // the registry rather than assume either way, and say so.
                refreshRegisteredProjects();
                surfaceMutationError(
                  new Error(`The registration of ${value} could not be confirmed. ${errorText(e)}`),
                  "uncertain",
                );
                return;
              }
              // A definite daemon refusal (the URL failed validation, or the
              // clone itself failed): remount the form with its message inline
              // and the typed URL still there to correct — the shape the create
              // modal's reverted row returns to. If another overlay has taken
              // the slot or the credential moved on, the outcome notice is the
              // path — openModal would reap a live assistant/login overlay.
              m.setBusy(false);
              m.setError(errorText(e));
              if (!modal && !configAssistant && !accountLogin && token === tok) {
                openModal(m, true, invoker);
                m.el.querySelector<HTMLElement>(".af-modal-card input")?.focus({ preventScroll: true });
              } else {
                surfaceMutationError(e);
              }
            });
          return;
        }
        m.setBusy(true);
        void registerProject(value, tok)
          .then(() => { if (modal === m) closeModal(); })
          .catch((e) => {
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      onCancel: closeModal,
    }),
  );
}

/** The label of the rebind the daemon is deciding right now, or null. It lives
 *  outside the modal on purpose: Escape disposes the modal while the RPC runs, so a
 *  guard kept on the modal would let a reopened Rebind submit a second, racing
 *  registry mutation. */
let rebindInFlight: string | null = null;

/** The connection generation rebindInFlight was set under. A guard left by a
 *  previous connection must not block this one: its attempt's completions are
 *  fenced off (see openRebindProject), so nothing would ever clear it. */
let rebindInFlightGeneration = 0;

/** How long a rebind may go unanswered before the UI stops waiting on it. The
 *  mutation is not aborted — the daemon may still commit it — so hitting this
 *  releases the in-flight guard, reports the outcome as unknown, and re-reads the
 *  registry rather than claiming success or failure. */
const REBIND_ANSWER_MS = 30_000;

/** How long the registry re-read that re-arms a conflicted rebind may run.
 *  fetch carries no timeout, so without a bound a never-settling read would
 *  leave an open modal busy forever — and a dismissed modal's definitive
 *  refusal would never surface (#4888 review). On the bound the read's late
 *  answer is dropped and the UI converges to the same end state a failed read
 *  reaches: the fenced refetch still re-reads the registry, and the original
 *  refusal is reported. */
const REBIND_REFRESH_MS = 10_000;

/** The one notice for a rebind whose outcome is not known — unanswered within
 *  REBIND_ANSWER_MS, or failed in transport. The selection is left alone; the
 *  refreshed project list is where the user sees what actually happened. */
function rebindOutcomeUnknown(label: string): Error {
  return new Error(`Rebind of ${label} · outcome unknown · check the project list`);
}

/** Follows a CONFIRMED rebind to where the registry binds the project now: one
 *  registry read issued after the daemon answered — never the RPC's echo, which a
 *  newer rebind or delete from another client may already have superseded. The
 *  read is fenced by the connection and credential it was issued under, a record
 *  that is gone is not followed, and a fenced refetch afterwards settles anything
 *  that raced this read. */
function followConfirmedRebind(projectId: string, tok: string, connection: number): void {
  void listProjects(tok)
    .then((projects) => {
      if (connection !== connectionGeneration || token !== tok) return;
      const root = projects.find((p) => p.id === projectId)?.root;
      if (root !== undefined) {
        store.set({ registeredProjects: projects });
        switchProject(root);
      }
      refreshRegisteredProjects();
    })
    .catch(() => {
      if (connection === connectionGeneration && token === tok) refreshRegisteredProjects();
    });
}

/** Opens the rebind-project modal (`af projects rebind`, made reachable from the
 *  switcher): the repair when the checkout a registration names was moved or
 *  recloned — the stable project id survives, only where it points changes. Same
 *  host-path field + directory browser as add-project; the daemon's rejection
 *  (unknown id, not a git repo, a root another project owns) is shown inline and
 *  the modal stays open to correct.
 *
 *  Outcomes:
 *  - a confirmed, in-time success follows the project to where the registry now
 *    binds it (followConfirmedRebind), provided the user is still in this rebind:
 *    the modal that submitted is still open, or the selection is still the old root;
 *  - an outcome that is not known — unanswered within REBIND_ANSWER_MS, failed in
 *    transport — never follows: the registry is re-read, the selection is left
 *    alone, and one notice says so. A reply that arrives after the wait only
 *    re-reads the registry;
 *  - a definitive refusal is shown inline and re-arms the form. The request
 *    carries the root this modal was opened on, so a rebind that another client
 *    beat to the registry is refused rather than silently overwriting it (#4822);
 *    that refusal re-reads the registry first and re-arms against the root the
 *    project is bound to now. */
function openRebindProject(projectId: string, label: string): void {
  if (rebindInFlight !== null && rebindInFlightGeneration === connectionGeneration) {
    // Escape dismissed the modal while the daemon was still deciding. A second
    // submission now would race the first registry mutation, and whichever
    // landed last would win regardless of which modal appeared to finish.
    showTransientNotice(`Rebind of ${rebindInFlight} is still running — try again when it finishes.`);
    return;
  }
  // The root the registration points at NOW: a selection still on it is the user
  // still in this rebind, which a confirmed success may follow.
  const shown = store.get().registeredProjects.find((r) => r.id === projectId);
  const oldRoot = shown?.root ?? null;
  // The (root, checkout id) pair the next submission tells the daemon it
  // expects (#4822 spec): it starts as the pair the switcher showed, and moves
  // only when a "rebound elsewhere" refusal re-reads the registry and reports
  // the pair it records now — a same-path reclone changes the checkout half
  // while leaving the root spelling alone.
  let expectedRoot = oldRoot;
  let expectedCheckoutID = shown?.checkout_id ?? null;
  openModal(
    rebindProjectModal({
      projectLabel: label,
      // Same per-call token + daemon read as add-project's browser.
      loadDirectory: (path: string) => {
        const tok = token;
        if (tok === null) {
          return Promise.reject(new Error("not connected"));
        }
        return listDirectory(path, tok);
      },
      errorText,
      onSubmit: (path: string) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal || (rebindInFlight !== null && rebindInFlightGeneration === connectionGeneration)) {
          return;
        }
        const m = modal;
        m.setBusy(true);
        rebindInFlight = label;
        const connection = connectionGeneration;
        rebindInFlightGeneration = connection;
        // Every completion below is fenced by the connection that submitted it:
        // after a disconnect or reconnect, this attempt's timer and reply must
        // not show notices or refetch with the new token.
        const current = (): boolean => connection === connectionGeneration;
        // Every outcome goes through settle() exactly once: the reply, or the
        // bounded wait below, whichever comes first. The guard lives only as long
        // as this attempt is undecided; a reply after the wait gave up only
        // re-reads the registry — the notice already said the outcome is unknown.
        let settled = false;
        const settle = (): boolean => {
          if (settled) {
            return false;
          }
          settled = true;
          window.clearTimeout(unanswered);
          if (rebindInFlightGeneration === connection) {
            rebindInFlight = null;
          }
          return true;
        };
        // The user is still in this rebind: its modal is open, or the selection
        // has not left the old root. Decided at reply time — nothing is carried
        // forward to a later read.
        const stillHere = (): boolean => modal === m || (oldRoot !== null && store.get().selectedProject === oldRoot);
        // Another rebind moved the project after this modal read it: nothing was
        // written. Re-read the registry, then re-arm the form against the root it
        // reports now, so the user decides again knowing where the project is.
        // The read that re-arms the form is ALSO the registry refresh — it is
        // committed through commitRegisteredProjects, the same reconciliation a
        // fenced refetch lands in — because a snapshot used only to re-arm and
        // never stored leaves the switcher (and the next attempt's expected
        // root) on the pre-rebind registry whenever the refresh loses.
        const reArmAfterRebound = (e: unknown): void => {
          // The end state a bound or failed read converges to: the fenced
          // refetch still re-reads the registry so the switcher cannot keep
          // showing the refused root, and the original refusal is reported —
          // inline when the modal is still up, else as the tab error it was
          // promised.
          const missed = (): void => {
            if (!current()) return;
            refreshRegisteredProjects();
            if (modal !== m) {
              surfaceTabError(e);
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          };
          // The read runs through projectsRefetcher so its commit joins the
          // same latest-request fence as every other registry refresh — a
          // late conflict answer can no longer overwrite a newer refresh
          // that committed while it was in flight (#4888 review). The
          // re-arm then reads the committed store state; REBIND_REFRESH_MS
          // still bounds how long the modal waits on it before missed().
          let readSettled = false;
          const bound = window.setTimeout(() => {
            if (readSettled) return;
            readSettled = true;
            missed();
          }, REBIND_REFRESH_MS);
          void projectsRefetcher.refresh()
            .then(() => {
              if (readSettled) return;
              readSettled = true;
              window.clearTimeout(bound);
              if (!current()) return;
              // A read under a credential this page no longer holds says nothing
              // it may act on; the form still re-arms, on the daemon's message.
              const own = token === tok;
              if (own && store.get().projectsError) {
                // The fenced read failed — same end state as the bound.
                missed();
                return;
              }
              const now = own ? store.get().registeredProjects.find((p) => p.id === projectId) : undefined;
              if (own) {
                if (now !== undefined) {
                  expectedRoot = now.root;
                  expectedCheckoutID = now.checkout_id;
                }
                // Settle anything that raced this read — the same trailing
                // fenced refetch followConfirmedRebind uses.
                refreshRegisteredProjects();
              }
              if (modal !== m) {
                surfaceTabError(e);
                return;
              }
              m.setBusy(false);
              m.setError(now !== undefined ? `Rebound elsewhere, to ${now.root} · submit again to move it from there` : errorText(e));
            });
        };
        const unknownOutcome = (): void => {
          if (modal === m) closeModal();
          refreshRegisteredProjects();
          surfaceMutationError(rebindOutcomeUnknown(label), "uncertain");
        };
        // No client-side timeout on the mutation itself: aborting it cannot undo
        // a rebind the daemon already committed. Instead the UI stops waiting and
        // reports the outcome as unknown.
        const unanswered = window.setTimeout(() => {
          if (!current() || !settle()) return;
          unknownOutcome();
        }, REBIND_ANSWER_MS);
        void rebindProject(projectId, path, tok, expectedRoot, expectedCheckoutID)
          .then(() => {
            if (!current()) return;
            if (!settle()) {
              refreshRegisteredProjects();
              return;
            }
            const follow = stillHere();
            if (modal === m) closeModal();
            if (follow) {
              followConfirmedRebind(projectId, tok, connection);
            } else {
              refreshRegisteredProjects();
            }
          })
          .catch((e) => {
            if (!current()) return;
            if (!settle()) {
              refreshRegisteredProjects();
              return;
            }
            if (isMutationCommittedError(e)) {
              // The daemon committed the rebind and then a follow-up step failed:
              // the move is confirmed, so it is followed like a success, and the
              // follow-up failure is reported.
              const follow = stillHere();
              if (modal === m) closeModal();
              if (follow) {
                followConfirmedRebind(projectId, tok, connection);
              } else {
                refreshRegisteredProjects();
              }
              surfaceMutationError(e, "confirmed");
              return;
            }
            if (isMutationOutcomeUncertain(e)) {
              // The rebind may have landed (a lost reply, an unverified error from
              // an intermediary). Re-arming the form would invite a second move of
              // the durable identity. Only a definitive daemon refusal re-arms.
              unknownOutcome();
              return;
            }
            if (isProjectReboundError(e)) {
              reArmAfterRebound(e);
              return;
            }
            if (modal !== m) {
              // The modal was dismissed mid-flight, so its inline error has
              // nowhere to show — and must not land in whatever modal is open now.
              surfaceTabError(e);
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      onCancel: closeModal,
    }),
  );
}

// --- tab management (#1592 Phase 5 PR7) ------------------------------------

/** The full projection of the selected session, or null — the source of its tab
 *  list and backend type, which the id/title-only selectedSession() omits. */
function selectedSessionData(): SessionData | null {
  const { sessions, selectedId } = store.get();
  return sessions.find((s) => s.id === selectedId) ?? null;
}

/** Points the FOCUSED pane at `index` WITHOUT attaching (the 1-9 keys). The split
 *  view rebuilds that pane's terminal and mirrors the new focused tab back into the
 *  store (onLayout → activeTab); the keyboard stays in rail mode, mirroring how j/k
 *  select a row without attaching. */
function switchTab(index: number): void {
  splitView.setFocusedTab(index);
  store.set({ focus: "rail" });
}

/** Points the focused pane at a tab AND attaches it (a tab-bar click). The split view
 *  rebuilds that pane's terminal synchronously, so focusTerminal then focuses the
 *  fresh instance — the same pattern as openFromRail. */
function openTab(index: number): void {
  splitView.setFocusedTab(index);
  focusTerminal();
}

// Issue order among awaited tab rebinds — see rebindTargetAfterAwait. The layout
// generation alone cannot order overlapping awaited gestures: their applies land
// through setFocusedTabAwaited, which moves no generation because a gesture's own
// landing write is not newer user intent (#5061). tabRebindSeq is taken when the
// RPC is issued; newestAppliedRebindBySession records the newest gesture whose
// rebind actually landed PER SESSION, so a completion arriving after a newer
// same-session gesture's apply refuses to clobber it while an older gesture's
// landing vetoes nothing newer. The per-session keying is load-bearing: an apply
// writes the focused pane of the session it targeted and each session's layout
// tree is kept apart, so a newer gesture's landing on ANOTHER session neither
// vetoes this one nor may overwrite this session's record (#5061 Codex).
let tabRebindSeq = 0;
const newestAppliedRebindBySession = new Map<string, number>();

/** Runs a tab mutation whose post-await step re-points the FOCUSED pane, applying the
 *  two guards every such rebind needs so a new async gesture can't forget them
 *  (#2000). Both create and close await a round trip and then point the focused pane
 *  at a tab resolved against the roster they mutated — but splitView.trees is
 *  per-session and setFocusedTab carries no session of its own, so re-pointing from an
 *  intent formed BEFORE the await would yank the pane once the user has since selected
 *  another session or focused another pane (the #1815 hazard closeSessionTab first
 *  named, which createSessionTab shipped without).
 *
 *  `run` issues the RPC and resolves to the refreshed roster; `resolve` names the tab
 *  the pane should end on in that post-await roster BY IDENTITY, returning -1 when it's
 *  gone (never an ordinal snapshotted before the await, which names a tab only relative
 *  to one roster). The roster is committed unconditionally so the grown/shrunk tab list
 *  always lands; only the pane rebind is gated, by sessions.rebindTargetAfterAwait —
 *  the one place the guard lives, so both call sites (and the next) stay in step.
 *  `verb` is the gesture: a create attaches the focused terminal after (mirroring the
 *  TUI's `t`), a close leaves the keyboard where it is, and both name themselves in
 *  the notice a refusal now carries. Errors (e.g. a remote session, or the tab cap)
 *  surface on the pane header's status line. */
function guardedTabRebind(
  selId: string,
  run: () => Promise<AcceptedSessionSnapshot | null>,
  resolve: (sessions: SessionData[]) => number,
  verb: TabRebindVerb,
): void {
  // Pinned BEFORE the RPC is issued, exactly where closeSessionTab captured `gen`.
  const gen = splitView.layoutGeneration();
  const seq = ++tabRebindSeq;
  void run()
    .then(async (snapshot) => {
      if (snapshot === null) return;
      // A selftest seam: parks this gesture's whole post-await step until released,
      // so web-driver.spec.ts can force the order two overlapping gestures land in
      // rather than racing RPC round trips (#5061). Unset in production; a non-
      // promise return means "no hold".
      const hold = (globalThis as {
        __afTabRebindHold?: (verb: TabRebindVerb) => Promise<void> | void;
      }).__afTabRebindHold?.(verb);
      if (hold) {
        await hold;
      }
      const {
        sessions, authoritative, generation,
        operationLockTimeoutMs, operationClockMs, daemonBootId, skippedRepos, archived,
      } = snapshot;
      const targetIdx = resolve(sessions);
      // Read the generation BEFORE committing the roster. The guard asks whether the
      // USER formed a newer intent during the await, and this commit's own rerender is
      // not one. It does not move the generation today — syncSplit calls only
      // setSession, which reaches neither of layoutGen's two writers, commit() and
      // focusPane() — but reading first means a future setSession that DID bump could
      // never turn this commit into a refusal of itself (#3663).
      const currentGen = splitView.layoutGeneration();
      // Commit the roster (rerender → syncSplit re-validates the tree against the new
      // tabCount), then re-point the focused pane only if the pinned intent still
      // holds. selectedId is read AFTER the set so it reflects any session switch the
      // user made during the await (pickSelection keeps their newer choice) — the one
      // input that deliberately does read the committed state.
      applySessions(sessions, {
        kind: "snapshot", generation, operationLockTimeoutMs, operationClockMs, daemonBootId, skippedRepos, archived,
      }, authoritative);
      // Whether the session this gesture was aimed at survived the round trip. A
      // session killed by another client mid-flight ALSO moves the selection
      // (pickSelection lands elsewhere) and ALSO takes the target with it, so without
      // this the guard would report the user's own doing for something done to them
      // (#3668 Codex). An EMPTY pinned id is not evidence of a death: a record with no
      // id never matches the store's selection either, and the selection guard is the
      // one that refuses it.
      const pinnedSessionAlive = selId === "" || sessions.some((s) => s.id === selId);
      const outcome = rebindTargetAfterAwait({
        pinnedGen: gen,
        pinnedSelId: selId,
        currentGen,
        currentSelId: store.get().selectedId,
        pinnedSessionAlive,
        targetIdx,
        rebindSeq: seq,
        newestAppliedSeqs: newestAppliedRebindBySession,
      });
      if (outcome.kind === "rebind") {
        // Recorded before the apply: this gesture's landing is the newest intent on
        // record, and awaited applies land without counting as layout intent — the
        // ordering above is what keeps a stale completion from clobbering it.
        newestAppliedRebindBySession.set(selId, seq);
        splitView.setFocusedTabAwaited(outcome.idx);
        if (verb === "create") {
          focusTerminal();
        }
        return;
      }
      // The refusal itself is #2000's and stands: the user's newer intent wins, and a
      // tab that is gone cannot be focused. What changes is that it no longer LOOKS
      // like a hang. The roster is committed either way, so the tab bar grew or shrank
      // while the pane stayed put and the keyboard kept going to the tab the user
      // thought they had left — with nothing said anywhere, which is the #3663
      // signature. Recovering instead would re-point the pane against a roster that
      // newer intent has already moved past, which is exactly what #2000 forbids.
      surfaceNotice(tabRebindRefusalNotice(outcome.reason, verb));
    })
    .catch((e) => surfaceTabError(e));
}

/** Session+kind creates in flight. The daemon names each CreateTab uniquely, so a
 *  double-click would otherwise start two shells or VS Code servers. */
const pendingTabCreates = new Set<string>();
const tabShortcutRepeat = shortcutRepeatGuard();

/** Creates the tab kind chosen in the New tab menu on the selected session, then
 *  resyncs to pull the grown tab list, selects the new tab, and attaches it —
 *  mirroring the TUI's `t`, which opens the fresh tab as a pane. The resync is
 *  kept for THIS window's own mutation because it must select+attach the new tab
 *  synchronously, which needs the tab in hand rather than an event later; a tab
 *  changed by any OTHER actor now arrives on its own, since CreateTab/CloseTab
 *  publish session.updated with the refreshed roster (#1812). */
function createSessionTab(kind: NewTabKind = "shell"): void {
  const sel = selectedSessionData();
  const tok = token;
  // `tok === null` not `!tok`: "" is the authorized-tokenless credential (#1696),
  // so a loopback client can still create tabs.
  // Per KIND, not one bool: the daemon answers separately for each, so a session
  // that may open a web tab but not a shell must be offered exactly that (#3060).
  if (!sel || tok === null || !offeredNewTabKinds(sel).includes(kind)) {
    return;
  }
  const selId = sel.id ?? "";
  const pendingKey = tabCreateKey(connectionGeneration, selId, kind);
  if (pendingTabCreates.has(pendingKey)) {
    return;
  }
  clearTabError();
  const create = kind === "vscode" ? createVSCodeTab : createTab;
  // createTab returns the daemon's resolved, collision-suffixed name; hold it so the
  // rebind lands on the tab THIS create made.
  let createdName = "";
  guardedTabRebind(
    selId,
    () => {
      pendingTabCreates.add(pendingKey);
      return create(selId, sel.title, tok)
        .then((name) => {
          createdName = name;
          return fetchProjectedSnapshot(tok);
        })
        .finally(() => pendingTabCreates.delete(pendingKey));
    },
    // Focus the created tab BY its resolved name, never `length - 1`: the last slot is
    // an ordinal, and a concurrent create from another client landing inside this
    // round trip would make it THEIR tab. Resolving the name to its current ordinal in
    // the post-await roster is the create-side twin of closeSessionTab's keepId, and a
    // -1 (name gone, or session vanished) bails rather than guessing (#2000).
    (sessions) => {
      const grown = sessions.find((s) => s.id === selId);
      return grown ? sessionTabs(grown).findIndex((t) => t.name === createdName) : -1;
    },
    "create",
  );
}

/** Closes the tab at `index` of the selected session (the `w` key / × button),
 *  then resyncs the shrunk tab list and re-points the active tab. The agent tab
 *  (index 0) is unclosable. */
function closeSessionTab(index: number): void {
  const sel = selectedSessionData();
  const tok = token;
  // `tok === null` not `!tok`: "" is the authorized-tokenless credential (#1696).
  // CloseTab has no backend gate — it refuses only the agent tab — so an existing
  // tab is closable even on a session that can create nothing (#3060).
  if (!sel || tok === null || index <= 0 || !canCloseTabs(sel)) {
    return;
  }
  const tabs = sessionTabs(sel);
  const target = tabs[index];
  if (!target) {
    return;
  }
  const resolveTarget = captureTabDeleteTarget(target);
  const sessionId = sel.id;
  openModal(confirmDeleteTabModal({
    sessionTitle: sel.title,
    tabName: tabDisplayLabel(target),
    kind: target.kind,
    onCancel: closeModal,
    onConfirm: () => {
      const current = store.get().sessions.find(session => session.id === sessionId);
      const at = current ? resolveTarget(sessionTabs(current)) : -1;
      if (!current || at <= 0 || !canCloseTabs(current)) {
        modal?.setError("This tab is no longer available to delete.");
        return;
      }
      closeModal();
      deleteConfirmedSessionTab(current, at, tok);
    },
  }));
}

/** Apply the existing mutation to the confirmed identity's current slot. */
function deleteConfirmedSessionTab(sel: SessionData, index: number, tok: string): void {
  const tabs = sessionTabs(sel);
  const target = tabs[index];
  clearTabError();
  const selId = sel.id ?? "";
  // Decide WHICH TAB the pane should end on by IDENTITY, not by arithmetic on an
  // index. Closing tab N shifts every higher tab down by one, and the tempting fix is
  // to subtract that shift — but an ordinal only names a tab relative to one roster,
  // and this close spans two. Both directions of that arithmetic are wrong:
  //
  //  - Reading activeTab AFTER the awaits double-subtracts. The daemon's tab event
  //    (#1812) can land mid-flight, rerendering with the shrunk roster, remapping each
  //    pane to follow its own tab (#1779) and writing the ALREADY-shifted index back —
  //    so subtracting again lands a tab too far left.
  //  - Subtracting from a PRE-await snapshot instead goes stale the other way: another
  //    client closing a LOWER tab in the same window shifts the roster underneath, and
  //    the pre-computed ordinal then names a neighbour. (Roster events deliberately
  //    bump no generation, so the guard below can't catch that one.)
  //
  // Naming the tab itself sidesteps both: whatever the roster does meanwhile, the pane
  // follows the tab the user was actually looking at — the same principle #1779 put in
  // the layout tree, applied to the store's index. See sessions.tabToKeepOnClose, which
  // holds the decision as a pure function so both directions above are unit-tested.
  const keepId = tabToKeepOnClose(tabs.map(tabIdentity), index, store.get().activeTab);
  // tabRealId, NOT tabIdentity: this crosses the wire, so it must be an id the DAEMON
  // can resolve — never the synthesized kind:name tabIdentity falls back to for a
  // pre-#1738 record (see renameSessionTab). The keepId above is the opposite case,
  // local bookkeeping, which is why the two helpers appear within a few lines of each
  // other here and are not interchangeable.
  //
  // The post-await rebind — and its layoutGeneration + selectedId guard, once
  // spelled out here and the source of the #1815 finding — now lives in
  // guardedTabRebind, which createSessionTab shares so neither can forget it (#2000).
  // A close only re-points the focused pane; it does not attach (verb "close").
  guardedTabRebind(
    selId,
    () => closeTab(selId, sel.title, target.name, tabRealId(target), tok).then(() => fetchProjectedSnapshot(tok)),
    // Resolve the kept tab's CURRENT ordinal in the post-close roster; -1 (a concurrent
    // close took it too) leaves the pane where syncSplit's identity remap already
    // settled it rather than guessing again.
    (sessions) => {
      const shrunk = sessions.find((s) => s.id === selId);
      return shrunk ? sessionTabs(shrunk).map(tabIdentity).indexOf(keepId) : -1;
    },
    "close",
  );
}

/**
 * Renames the tab with the stable IDENTITY `id` on the selected session (#1813) — the
 * commit of the tab bar's inline edit.
 *
 * Resolved by IDENTITY, not by the ordinal the edit began at, for the reason
 * closeSessionTab spells out at length: an ordinal names a tab only relative to one
 * roster, and this op spans two. The window is not a narrow race but the ORDINARY
 * path — another window reordering or closing a lower tab publishes session.updated,
 * whose repaint is itself what ends the edit and fires this commit — so an ordinal
 * would reliably name whichever tab had shifted into the slot, and rename THAT.
 * An identity survives the shift; if it resolves to nothing the tab was closed while
 * being edited, and renaming nothing is the right answer (falling back to the ordinal
 * would be precisely the bug).
 *
 * The tab is handed to the DAEMON by its stable id, with its current name alongside as
 * the fallback (#1929). The id is what closes the residual this comment used to
 * describe: when the RPC was name-only, another client could free the name between the
 * read here and the daemon's handling, and the request would land on whatever tab had
 * taken it. Now an id that no longer resolves is refused outright — a tab that went
 * away reads as an error, never as a silent wrong-tab rename.
 *
 * Nothing is applied optimistically: the daemon decides the final name (it sanitizes
 * and dup-suffixes exactly as a create does, `dup` → `dup-2`), so the authoritative
 * Snapshot is what repaints the bar and the pane headers, never the string that was
 * typed. Other windows learn of it from the session.updated the daemon publishes
 * (#1812); the resync here is only so THIS window doesn't depend on its own event
 * round trip.
 */
function renameSessionTab(id: string, name: string, editedSessionId: string): void {
  const sel = selectedSessionData();
  const tok = token;
  // `tok === null` not `!tok`: "" is the authorized-tokenless credential (#1696).
  // Roster mutation is its own verdict — tabMutationTarget gates on
  // Capabilities.TabManagement, not on what may be created or closed (#3060).
  if (!sel || tok === null || !canMutateTabRoster(sel)) {
    return;
  }
  // The edit spanned a session switch: the input opened on `editedSessionId` and the
  // render that reparented the bar to a DIFFERENT session blurred it, firing this commit
  // against the now-selected one. The user navigated away — abandon the half-typed rename
  // silently. Reporting a miss here would be the lie this whole surface exists to prevent:
  // the edited tab is not gone, it is still in the session they left. Only a miss WITHIN
  // the same session is a genuine vanish worth surfacing.
  if ((sel.id ?? "") !== editedSessionId) {
    return;
  }
  // tabIdentity, not tabRealId: this is LOCAL bookkeeping (re-find the edited tab in
  // the CURRENT roster), never an id handed to the daemon — so the synthesized
  // kind:name of a pre-#1738 record is a usable key here, and still names the tab
  // across a reorder that an ordinal would not survive. Its documented residual (a
  // close+recreate of the same name) is the same one #1738 closes everywhere else.
  const target = sessionTabs(sel).find((t) => tabIdentity(t) === id);
  if (!target) {
    // The tab the edit was OPENED on is no longer in the roster — closed by another
    // client (and possibly replaced by a same-named tab, which is invisible to the bar's
    // render signature) while the input was open, WITHIN the same session (the switch
    // case returned above). Reported rather than resolved to whatever now holds that
    // slot: landing the rename on a tab the user never edited is the failure the
    // id-keying exists to prevent, and dropping it in silence is one the user would
    // answer by retyping into the same void. There is no third option worth having —
    // an ordinal fallback is the first failure with a friendlier face.
    surfaceTabError(new Error("That tab is gone — nothing was renamed."));
    return;
  }
  // Re-checked here and not merely at the affordance: an agent/shell tab renders a
  // fixed label and ignores its name, so the daemon refuses the rename — firing one
  // anyway could only produce a guaranteed-to-fail call (see isRenameableTab).
  if (!isRenameableTab(target.kind)) {
    return;
  }
  clearTabError();
  const selId = sel.id ?? "";
  // tabRealId, NOT tabIdentity: this one crosses the wire, so it must be an id the
  // DAEMON can resolve — never the synthesized kind:name tabIdentity falls back to for
  // a pre-#1738 record. An empty id sends no tab_id and the daemon resolves by name,
  // which is the documented fallback for a roster that has no ids to key on (#1929).
  void renameTab(selId, sel.title, target.name, name, tabRealId(target), tok)
    .then(() => fetchProjectedSnapshot(tok))
    .then((snapshot) => {
      if (snapshot === null) return;
      applySessions(snapshot.sessions, {
        kind: "snapshot", generation: snapshot.generation,
        operationLockTimeoutMs: snapshot.operationLockTimeoutMs,
        operationClockMs: snapshot.operationClockMs,
        daemonBootId: snapshot.daemonBootId,
        skippedRepos: snapshot.skippedRepos,
        archived: snapshot.archived,
      }, snapshot.authoritative);
    })
    .catch((e) => surfaceTabError(e));
}

/**
 * Moves the tab at `from` to the 0-based `to` (#1813) — the commit of a drag within
 * the tab bar.
 *
 * Neither index may be 0: Go's Tabs[0] is a load-bearing invariant (archive and the
 * agent's own conversation/tmux all index it), so the agent tab can neither move nor
 * be displaced, and the daemon refuses both. The bar already declines to offer such a
 * drop; this is the backstop, on the same principle as closeSessionTab's `index <= 0`.
 *
 * No pane is re-pointed afterwards, and that is the assertion rather than an
 * omission: panes are bound to tab IDENTITIES, so the resync alone re-points each one
 * at wherever its OWN tab now sits (split.ts remapByIdentity) and a pane whose tab
 * merely moved is followed, not rebuilt — its stream and scrollback survive. Anything
 * this function did with an ordinal here could only fight that.
 */
function reorderSessionTab(from: number, to: number): void {
  const sel = selectedSessionData();
  const tok = token;
  // Roster mutation, like rename above — not the create or close verdict (#3060).
  if (!sel || tok === null || !canMutateTabRoster(sel)) {
    return;
  }
  const tabs = sessionTabs(sel);
  const target = tabs[from];
  if (!target || from <= 0 || to <= 0 || to >= tabs.length || from === to) {
    return;
  }
  clearTabError();
  const selId = sel.id ?? "";
  // The id names WHICH tab moves; `to` is only WHERE it lands. A reorder is the verb
  // most likely to be racing another client's, so resolving the mover by id rather
  // than by a name/ordinal read from a roster that may already have shifted is the
  // whole point (#1929). See renameSessionTab for why tabRealId and not tabIdentity.
  void reorderTab(selId, sel.title, target.name, to, tabRealId(target), tok)
    .then(() => fetchProjectedSnapshot(tok))
    .then((snapshot) => {
      if (snapshot === null) return;
      applySessions(snapshot.sessions, {
        kind: "snapshot", generation: snapshot.generation,
        operationLockTimeoutMs: snapshot.operationLockTimeoutMs,
        operationClockMs: snapshot.operationClockMs,
        daemonBootId: snapshot.daemonBootId,
        skippedRepos: snapshot.skippedRepos,
        archived: snapshot.archived,
      }, snapshot.authoritative);
    })
    .catch((e) => surfaceTabError(e));
}

/** Keep every overlapping mutation outcome readable until explicitly dismissed. */
function surfaceMutationError(error: unknown, kind: MutationOutcomeNotice["kind"] = "failed"): void {
  store.set({ mutationError: appendMutationOutcome(store.get().mutationError, { kind, detail: errorText(error) }) });
}

/** Surfaces a failed asynchronous operation as a transient toast. Tab mutations
 *  have no modal, and session creation closes its modal before awaiting the daemon;
 *  the message is therefore the visible failure path for both. It auto-clears after
 *  a few seconds, and a fresh failure resets the timer. */
function surfaceTabError(e: unknown): void {
  // The raw error message — NOT describeError, whose "Login failed…/Couldn't reach
  // the daemon…" framing is for the login probe. Operations carry the daemon's own
  // message (e.g. create failure or tab cap) or a fail-closed refusal verbatim.
  const msg = errorText(e);
  console.error("af-web: operation failed:", msg);
  showTransientNotice(msg, false);
}

/** Shows `msg` in the transient toast and arms its auto-dismiss, resetting the timer
 *  on a fresh message. Shared by the failed-operation path above and by UI notices
 *  (ui.ts `notice`), so there is ONE toast lifecycle rather than two that drift. */
function showTransientNotice(msg: string, notice = true): void {
  if (tabErrorTimer !== null) {
    window.clearTimeout(tabErrorTimer);
  }
  store.set({ tabError: msg, tabNotice: notice });
  if (!notice) return;
  tabErrorTimer = window.setTimeout(() => {
    tabErrorTimer = null;
    store.set({ tabError: null });
  }, TAB_ERROR_MS);
}

/** A UI condition the user needs told about that is NOT a daemon error — a gesture
 *  this device cannot perform. Deliberately no console.error: nothing failed. */
function surfaceNotice(message: string): void {
  showTransientNotice(message);
}

/** Clears the tab-error toast and cancels its auto-dismiss timer (on a selection
 *  change or a fresh successful op). */
function clearTabError(): void {
  if (tabErrorTimer !== null) {
    window.clearTimeout(tabErrorTimer);
    tabErrorTimer = null;
  }
  if (store.get().tabError !== null) {
    store.set({ tabError: null });
  }
}

// --- task actions (#1592 Phase 5 PR8) --------------------------------------

/** Counts config reads that committed through the fence — the landing witness
 *  for the connect-time read's background reconcile below: only a response
 *  that passed the generation AND token checks moves it, so a request disowned
 *  mid-flight still lets the retry continue (the newer read owns that outcome)
 *  while a transport failure leaves it free to try again. */
let configReadCommits = 0;

/** Re-reads the config manifest and the user's live values.
 *
 *  Always from the daemon, never from a cached copy: config.toml is hand-editable
 *  by design, so it may have changed under us (a hand-edit, `af config set`, the
 *  config agent). A form rendered from a stale copy would show the user a value the
 *  file does not hold.
 *
 *  A failure leaves the last-known list up and is surfaced in the tab-error line
 *  rather than swallowed — an empty config screen would read as "you have no
 *  settings".
 *
 *  Fenced (#3659) because two triggers overlap by design: entering the view fetches,
 *  and setting a value refetches. Set a key soon after arriving and the view-entry
 *  response can land afterwards, redisplaying the value the write just replaced as
 *  though it had not taken. */
const configRefetcher = createFencedRefetcher({
  readToken: () => token,
  // The selected project's effective values (#7009). The project is captured
  // with the request so the committed scope names what THIS read asked for, not
  // whatever is selected by the time it lands.
  fetch: (tok: string) => {
    const requested = store.get().selectedProject ?? "";
    return getConfig(tok, requested).then((resp) => ({ ...resp, requested }));
  },
  commit: (resp) => {
    configReadCommits++;
    // Every config read is also the font sizes' update path (#5500): a value
    // stepped from another client lands here on the next read, and our own
    // save's echo refetch is a no-op through the set() change guard.
    setTerminalFontSizes(terminalFontSizesFromConfig(resp.entries));
    store.set({
      config: resp.entries,
      configPath: resp.path,
      configScope: { requested: resp.requested, root: resp.project_root ?? "", error: resp.project_error ?? "" },
    });
  },
  // Surfaced, not swallowed: an empty config screen would read as "you have no
  // settings" rather than "the read failed". Under the fence like the commit — an
  // older request's transport blip must not paint an error over the fresher answer
  // already on screen, which is the same "the older one commits nothing" rule.
  onError: (err: unknown) => {
    surfaceTabError(err);
  },
});

function refreshConfig(): Promise<void> {
  return configRefetcher.refresh();
}

// An open Config view follows the selected project (#7009): rows read for the
// previous project would show its overrides under the new one's name. Watching
// the store rather than switchProject also covers a reconcile that moves the
// selection because the project disappeared.
let configProjectSeen: string | null = null;
store.subscribe((state) => {
  if (state.selectedProject === configProjectSeen) {
    return;
  }
  configProjectSeen = state.selectedProject;
  if (state.view === "config") {
    void refreshConfig();
  }
});

/** Backoff for the background reconcile behind a failed connect-time config
 *  read: enough attempts to absorb a brief unavailability window without
 *  turning a dead daemon into an endless poller. */
const CONNECT_CONFIG_RETRY_DELAYS_MS = [1_000, 2_000, 4_000, 8_000, 16_000] as const;

/** Retries the config read after the connect-time fetch fell back to
 *  defaults (#5500). The commit counter is the landing witness — only a read
 *  that passed the fence counts, so a refresh disowned by a newer one does
 *  not end the loop (that newer read owns the outcome) and a transport
 *  failure retries. The connect attempt's freshness is re-checked before
 *  every request: a disconnect or a newer connect ends the loop rather than
 *  fetching for a session that is gone.
 *
 *  The loop is SILENT: a per-retry toast would keep reporting a failure the
 *  loop recovered from — or is about to — so the in-flight reads suppress
 *  the fenced onError. Only a fully spent budget surfaces, and then through
 *  one ordinary loud read whose onError carries the daemon's real message
 *  (and which still lands the sizes if that last request happens to
 *  succeed). */
async function reconcileConfigRead(candidate: string, attempt: LatestRequest): Promise<void> {
  const landed = await retryWithBackoff(
    async () => {
      const before = configReadCommits;
      await configRefetcher.refresh({ silent: true });
      return configReadCommits > before;
    },
    () => connectionAttemptMayCommit(attempt, token, candidate),
    CONNECT_CONFIG_RETRY_DELAYS_MS,
    ms => new Promise<void>(resolve => window.setTimeout(resolve, ms)),
  );
  if (!landed && connectionAttemptMayCommit(attempt, token, candidate)) {
    await refreshConfig();
  }
}

/** The accounts read (#3385), fenced like the config read and for the same
 *  reason: entering the view fetches, and every account action refetches, so an
 *  older response can otherwise land after a newer one and redisplay the state a
 *  login just changed (#3659).
 *
 *  A failure becomes the SECTION's own message rather than a tab error: the config
 *  view is still useful when the accounts cannot be read, and an empty section
 *  would read as "you have no accounts" — a different thing, needing a different
 *  action, from "af could not look". */
const accountsRefetcher = createFencedRefetcher({
  readToken: () => token,
  // The refetch reads every agent's defaults, never a single repo's — wrap
  // rather than pass listAccounts directly, whose second parameter is
  // repoPath, so an AbortSignal the refetcher hands out could never land in it.
  fetch: (tok) => listAccounts(tok),
  commit: (resp) => {
    store.set({
      accounts: { ...store.get().accounts, entries: resp.entries, agents: resp.agents, error: "", loaded: true },
    });
  },
  onError: (err: unknown) => {
    store.set({ accounts: { ...store.get().accounts, error: errorText(err) } });
  },
});

function refreshAccounts(): void {
  accountsRefetcher.refresh();
}

/** The usage/quota read (#2983), fenced like the accounts read and for the same
 *  reason: entering the view fetches, and an older response must not land after
 *  a newer one and redisplay a parked session that has since resumed.
 *
 *  A failure becomes the SECTION's own message rather than a tab error, matching
 *  accounts: an empty section would read as "no usage to report", which is the
 *  fabricated-answer shape this report exists to refuse. */
const quotaRefetcher = createFencedRefetcher({
  readToken: () => token,
  fetch: quotaReport,
  commit: (resp) => {
    store.set({
      quota: { agents: resp.agents, warnings: resp.warnings ?? [], accounts: resp.accounts ?? [], mover: resp.mover ?? "", error: "", loaded: true },
    });
  },
  onError: (err: unknown) => {
    store.set({ quota: { ...store.get().quota, error: errorText(err) } });
  },
});

function refreshQuota(): void {
  quotaRefetcher.refresh();
}

/** The daemon's hosts-edit capability bit (#5571 W10.5), fenced like the other
 *  config-view reads. The Hosts section REFUSES the add/remove send when the
 *  bit is absent or unreadable — a daemon that predates
 *  SetConfigValueRequest.hosts_edit tolerates the unknown field and would
 *  write an empty `hosts` table in its place — so this read must land before
 *  the section's mutating controls arm. daemonHealth resolves null on any
 *  failure rather than throwing: an unreadable answer IS the refusal case,
 *  so there is nothing for onError to add. */
const hostsCapabilityRefetcher = createFencedRefetcher({
  readToken: () => token,
  fetch: daemonHealth,
  commit: (resp) => {
    store.set({
      hosts: {
        ...store.get().hosts,
        editable: resp === null ? null : resp.config_hosts_edit === true,
      },
    });
  },
});

function refreshHostsCapability(): void {
  hostsCapabilityRefetcher.refresh();
}

/** Records the outcome of a host action on the row that produced it; `name` ""
 *  belongs to the add form, mirroring the accounts register convention. */
function setHostStatus(name: string, message: string, error: boolean, check = false): void {
  store.set({ hosts: { ...store.get().hosts, status: { name, message, error, check } } });
}

/** Marks one host mid-request so its row's buttons rest until it settles. */
function setHostBusy(name: string, on: boolean): void {
  const hosts = store.get().hosts;
  const busy = on ? [...new Set([...hosts.busy, name])] : hosts.busy.filter((n) => n !== name);
  store.set({ hosts: { ...hosts, busy } });
}

/** `af hosts check` — probes a host (or every saved one, `name` "") for git,
 *  tmux and gh and lands each result on its row. The daemon's envelope error
 *  (a refused or unreachable probe request, not a host verdict) lands on the
 *  row as the status; a check-all with no saved hosts answers like the CLI's
 *  empty list does. */
function doHostCheck(name: string): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  const requestGeneration = connectionGeneration;
  // The table and posture the probe is being asked under, captured now: a
  // verdict belongs to the entry it measured and the effective host-key mode
  // it ran with, not to the name it sits under, so the row shows it only
  // while both still equal this snapshot. An edit between request and answer
  // — or one the next refresh picks up — retires it rather than leaving an
  // old verdict beside a new destination, and a saved global
  // `ssh.host_key_verification` retires a verdict the old posture earned
  // (#6632).
  const config = store.get().config;
  const probed: Record<string, { entry: HostEntry; posture: string }> = {};
  for (const row of hostRows(config).rows) {
    probed[row.name] = { entry: row.entry, posture: effectiveHostKeyPosture(row.entry, config) };
  }
  setHostBusy(name, true);
  void checkHost(name, tok)
    .then((resp) => {
      if (requestGeneration !== connectionGeneration || token !== tok) {
        return;
      }
      const hosts = store.get().hosts;
      const checks = { ...hosts.checks };
      for (const r of resp.hosts ?? []) {
        checks[r.name] = { entry: probed[r.name]?.entry, posture: probed[r.name]?.posture ?? "", result: r };
      }
      if ((resp.hosts ?? []).length === 0) {
        store.set({
          hosts: {
            ...hosts,
            checks,
            status: { name, message: "no hosts saved; add one below", error: false, check: true },
          },
        });
        return;
      }
      store.set({
        hosts: {
          ...hosts,
          checks,
          // A retry that answered retires the error the failed try left — this
          // host's, or any check error when every host was just reprobed. An
          // add or remove refusal is not a check outcome; it stays.
          status:
            hosts.status?.check === true &&
            hosts.status.error &&
            (name === "" || hosts.status.name === name)
              ? null
              : hosts.status,
        },
      });
    })
    .catch((err: unknown) => {
      if (requestGeneration !== connectionGeneration || token !== tok) {
        return;
      }
      setHostStatus(name, errorText(err), true, true);
    })
    .finally(() => {
      if (requestGeneration === connectionGeneration) {
        setHostBusy(name, false);
      }
    });
}

/** The running daemon's health, read FRESH at send time — the same
 *  Ping-before-send the daemon's own client does (daemon/config_save_client.go
 *  EditGlobalHosts): an older daemon drops hosts_edit and writes an EMPTY
 *  `hosts` value in its place, so the bit cached at view entry is only a UI
 *  hint, never good enough to send on. A refusal also writes `editable: false`
 *  back, so the section disarms itself rather than staying armed on a lie.
 *  Returns the response for the refusal message's version substitution, null
 *  when the read itself failed — refused either way. */
async function hostsHealthNow(tok: string): Promise<DaemonHealth | null> {
  const requestGeneration = connectionGeneration;
  const resp = await daemonHealth(tok);
  if (
    requestGeneration === connectionGeneration &&
    token === tok &&
    resp?.config_hosts_edit !== true
  ) {
    store.set({ hosts: { ...store.get().hosts, editable: false } });
  }
  return resp;
}

/** `af hosts add` — one atomic hosts_edit through the daemon's config writer,
 *  then the `default_host` write and the probe the CLI runs, in that order.
 *
 *  The send is refused unless a FRESH health read advertises config_hosts_edit
 *  (hostsHealthNow — the cached bit only arms the form). The port is the one
 *  field checked locally, and only because a non-number cannot cross the wire
 *  as `port` at all — sending nothing for it would silently drop what was
 *  typed. */
function doHostAdd(draft: HostAddDraft): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  let port: number | undefined;
  if (draft.port !== "") {
    const n = Number(draft.port);
    if (!Number.isInteger(n) || n < 1 || n > 65535) {
      setHostStatus("", "the port must be a number from 1 to 65535", true);
      return;
    }
    port = n;
  }
  const requestGeneration = connectionGeneration;
  const live = () => requestGeneration === connectionGeneration && token === tok;
  // No busy mark: there is no row to disarm yet, and the check the save tails
  // owns its own mark — clearing one here would lift the row's buttons while
  // that probe is still running.
  void (async () => {
    try {
      const health = await hostsHealthNow(tok);
      if (!live()) {
        return;
      }
      if (health?.config_hosts_edit !== true) {
        setHostStatus("", hostsEditRefusal(health?.version), true);
        return;
      }
      await editHosts(
        {
          op: "add",
          name: draft.name,
          host: {
            host: draft.host,
            user: draft.user === "" ? undefined : draft.user,
            port,
            identity_file: draft.identityFile === "" ? undefined : draft.identityFile,
            workspace_root: draft.workspaceRoot === "" ? undefined : draft.workspaceRoot,
            host_key_verification: draft.hostKeyVerification === "" ? undefined : draft.hostKeyVerification,
            use_ssh_config: draft.useSSHConfig ? true : undefined,
          },
        },
        tok,
      );
      if (!live()) {
        // Stale connection: the write committed, so reconcile the current
        // session's view like applyConfigValueNow does.
        await refreshConfig();
        return;
      }
      let madeDefault = false;
      let defaultErr = "";
      if (draft.makeDefault) {
        try {
          await setConfigValue("default_host", draft.name, tok);
          madeDefault = true;
        } catch (err) {
          defaultErr = errorText(err);
        }
        if (!live()) {
          await refreshConfig();
          return;
        }
      }
      const desc = [draft.user === "" ? "" : `${draft.user}@`, draft.host, port ? `:${port}` : ""].join("");
      if (defaultErr !== "") {
        setHostStatus("", `saved host ${draft.name} (${desc}), but could not make it the default: ${defaultErr}`, true);
      } else {
        setHostStatus("", `saved host ${draft.name} (${desc})${madeDefault ? " as the default" : ""}`, false);
      }
      // The probe rides AFTER the save status, exactly like the CLI: the entry
      // is kept whatever the check says, and its verdict lands on the new row.
      // Refetch first — doHostCheck snapshots the table it probes against, and
      // the just-written entry must be in it or the verdict can never show.
      await refreshConfig();
      if (!live()) {
        // A disconnect parked here makes this the dead connection's add: its
        // probe must not launch under the new connection's token.
        return;
      }
      doHostCheck(draft.name);
    } catch (err) {
      if (live()) {
        setHostStatus("", errorText(err), true);
      }
    }
  })();
}

/** `af hosts remove` — one atomic hosts_edit under the same fresh Ping gate
 *  `af hosts remove` itself uses (hostsHealthNow). `clearDefault` is only ever
 *  sent for the host that IS the default (the remove button names that case),
 *  the same decision the CLI's --clear-default flag encodes. */
function doHostRemove(name: string, clearDefault: boolean): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  const requestGeneration = connectionGeneration;
  setHostBusy(name, true);
  void (async () => {
    try {
      const health = await hostsHealthNow(tok);
      if (requestGeneration !== connectionGeneration || token !== tok) {
        return;
      }
      if (health?.config_hosts_edit !== true) {
        setHostStatus(name, hostsEditRefusal(health?.version), true);
        return;
      }
      await editHosts({ op: "remove", name, clear_default: clearDefault }, tok);
      if (requestGeneration !== connectionGeneration || token !== tok) {
        await refreshConfig();
        return;
      }
      const checks = { ...store.get().hosts.checks };
      delete checks[name];
      store.set({
        hosts: {
          ...store.get().hosts,
          checks,
          status: { name, message: `removed host ${name}${clearDefault ? " (the default was cleared)" : ""}`, error: false },
        },
      });
      await refreshConfig();
    } catch (err) {
      if (requestGeneration !== connectionGeneration || token !== tok) {
        return;
      }
      setHostStatus(name, errorText(err), true);
    } finally {
      if (requestGeneration === connectionGeneration) {
        setHostBusy(name, false);
      }
    }
  })();
}

/** Records the outcome of an account action on the row that produced it. */
function setAccountStatus(agent: string, name: string, message: string, error: boolean): void {
  store.set({ accounts: { ...store.get().accounts, status: { agent, name, message, error } } });
}

/** Creates an account's credential directory (#3385).
 *
 *  The name goes to the daemon unvalidated BY DESIGN, exactly as a config value
 *  does: agentaccount.ValidateName, the case-collision rule and the agent roster
 *  all live where the directory is created, so a refusal comes back in the
 *  daemon's own words and is shown verbatim. A second copy of those rules in the
 *  browser is how a UI comes to accept a name the writer rejects.
 *
 *  A register failure is recorded against an EMPTY account name, which is what the
 *  register form matches on: the name it was for is already gone from the input. */
function doRegisterAccount(agent: string, name: string): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  const requestGeneration = connectionGeneration;
  void registerAccountRPC(agent, name, tok)
    .then((resp) => {
      if (requestGeneration !== connectionGeneration || token !== tok) {
        // Stale connection: suppress the row status, but still reconcile the
        // current session's account view — the registration succeeded and the
        // daemon's account list changed; an open config view would otherwise
        // show the pre-registration state until the user leaves and re-enters.
        refreshAccounts();
        return;
      }
      const notices = resp.notices?.length ? ` · ${resp.notices.join(" · ")}` : "";
      setAccountStatus(agent, "", `Registered ${agent} account "${resp.entry.name}"${notices}`, false);
      refreshAccounts();
    })
    .catch((err: unknown) => {
      if (requestGeneration !== connectionGeneration || token !== tok) return;
      setAccountStatus(agent, "", errorText(err), true);
    });
}

/** Runs the agent's own login flow for an account on the daemon host and opens its
 *  pane here (#3384/#3385).
 *
 *  The spawn happens BEFORE the overlay, so a refusal the operator must see — an
 *  agent with no verified login flow, the codex keyring collapse, a missing binary
 *  — lands on the account's own row rather than behind an overlay that opens onto
 *  an error. A flow that finished without needing a terminal likewise reports on
 *  the row: there is no pane to watch, and that is a real outcome rather than a
 *  failure.
 *
 *  On close the accounts are re-read: the login's whole point is a state change
 *  the section has to reflect, and it is read from the AGENT's own credential
 *  file rather than from what the browser believes happened. */
function doOpenAccountLogin(agent: string, name: string): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  const requestGeneration = connectionGeneration;
  setAccountStatus(agent, name, `Starting the ${agent} login…`, false);
  void startAccountLogin(agent, name, tok)
    .then((login) => {
      // A disconnect during AccountLogin's RPC leaves accountLogin null for the
      // reaper; a stale response would mount an orphan overlay bound to tok into
      // the detached modalHost (reused by the next AppShell), which reappears on
      // reconnect. Commit only while the same connection generation and credential
      // are still installed — the same gate openConfirm's restore branch uses.
      if (requestGeneration !== connectionGeneration || token !== tok) return;
      if (login.finished || login.session_name === "") {
        const copy = loginWithoutPaneCopy(login);
        setAccountStatus(agent, name, `${copy.status} · ${copy.detail}`, !login.logged_in);
        refreshAccounts();
        return;
      }
      const notices = login.notices?.length ? ` · ${login.notices.join(" · ")}` : "";
      setAccountStatus(agent, name, `Running ${login.program}${notices}`, false);
      accountLogin = mountOverlay((mountHost) => openAccountLogin({
        token: tok,
        mountHost,
        login,
        onClosed: () => {
          accountLogin = null;
          refreshAccounts();
        },
      }));
    })
    .catch((err: unknown) => {
      // The complementary await-exit takes the same gate: a rejection that
      // lands across a disconnect must not write the dead connection's error
      // onto the row.
      if (requestGeneration !== connectionGeneration || token !== tok) return;
      setAccountStatus(agent, name, errorText(err), true);
    });
}

/** Writes one config key and reports the outcome.
 *
 *  The value goes to the daemon unvalidated BY DESIGN: it hands it to the same
 *  validator and the same file-locked atomic writer `af config set` uses, so the
 *  rules live in exactly one place. A refusal comes back as the validator's own
 *  message and is shown verbatim under the field.
 *
 *  On success the manifest is re-read rather than patched locally, so the form
 *  shows what the FILE holds (the canonical value the writer chose), not what the
 *  browser sent. The daemon's restart notice rides along with the echo: config.toml
 *  is read at startup, and an editor that changed a value the running daemon then
 *  ignored — without saying so — would be lying by omission. */
/** Serializes saves per config key — see createKeyedQueue for why the client is
 *  the only side that can keep the user's order. */
const queueConfigSave = createKeyedQueue();

/** Returns the queue item's settle promise — the write AND the refetch it
 *  triggers — so the font controls' stale-read guard can cover the whole round
 *  trip rather than lapsing when the POST alone lands. */
function applyConfigValue(key: string, value: string): Promise<void> {
  const tok = token;
  if (tok === null) {
    return Promise.resolve();
  }
  return queueConfigSave(key, () => applyConfigValueNow(key, value, tok));
}

/** ExplainConfig (#4803): the config view's Explain affordance. Returns the
 *  daemon's own ResolvedValue — which on-disk layer won, which were shadowed,
 *  absent, or disallowed — for the pane to FORMAT, never compute. A refusal
 *  (unknown key, a daemon too old for the route) settles as `{ok:false}` with
 *  the daemon's message already rendered, so the view never interprets errors. */
function explainConfigValue(key: string): Promise<ExplainOutcome> {
  const tok = token;
  if (tok === null) {
    return Promise.resolve({ ok: false, error: "not connected to the daemon" });
  }
  // The HONORED root, not the selection: a read that fell back to global rows
  // explains globally, so the trace always matches the rows beside it.
  return explainConfig(key, tok, store.get().configScope.root || undefined).then(
    (resp) => ({ ok: true, resp }) as ExplainOutcome,
    (err: unknown) => ({ ok: false, error: errorText(err) }),
  );
}

function applyConfigValueNow(key: string, value: string, tok: string): Promise<void> {
  const requestGeneration = connectionGeneration;
  return setConfigValue(key, value, tok)
    .then((resp) => {
      if (requestGeneration !== connectionGeneration || token !== tok) {
        // Stale connection: suppress the status write, but still reconcile the
        // current session's config view — the write committed and the daemon
        // holds the new value; an open config view would otherwise display the
        // pre-write state until the user leaves and re-enters.
        return refreshConfig();
      }
      store.set({
        configStatus: {
          key: resp.result.key,
          // Echo the CANONICAL value the writer reported, not the one sent.
          value: resp.result.value,
          notice: saveNotice(resp),
          error: "",
        },
      });
      // Awaited, not fired: the queue item — and with it the font module's
      // pending-save guard — is not done until the post-write read has landed.
      return refreshConfig();
    })
    .catch((err: unknown) => {
      if (requestGeneration !== connectionGeneration || token !== tok) return;
      store.set({ configStatus: { key, value: "", notice: "", error: errorText(err) } });
      // A font-size save has no manifest row to hang this error on — the pane
      // renders only the `web` table row — so it must reach the shared toast or
      // the stepped size would keep displaying as though it had saved.
      if (terminalFontClassForKey(key) !== null) {
        surfaceTabError(new Error(`the terminal text size was not saved: ${errorText(err)}`));
      }
    });
}

// The font-size controls' saves ride the same path (#5500): the per-key queue
// serializes a phone-size write against a desktop-size write, the returned
// promise carries the write's whole round trip back to the font module's
// stale-read guard, and a failed write leaves the applied size on screen while
// the error surfaces on the toast — the size is display state first.
bindTerminalFontPersist(applyConfigValue);

// How often an OPEN tasks view refetches, for the verdicts that change with the
// clock rather than with an event (#3626).
//
// overdue / missed_occurrences / next_run_at are derived from now at read time, so
// a task crosses into overdue with nothing to announce it: the daemon publishes
// task.* on a MUTATION, and going quiet is the absence of one. Without this the
// list showed whatever was true when the view was opened, and a row could sit
// there reading healthy for as long as someone left the page up — which is
// precisely the wall-mounted, nobody-opens-the-TUI box this feature is for.
//
// A minute is well inside the smallest window a verdict can flip in (the slack is
// at least five minutes) and is one small RPC, which is what the view already
// issues on arrival and on every task event.
const TASK_HEALTH_POLL_MS = 60_000;

// The GUARD is in the tick, not in switchView, deliberately: the view is also set
// directly in places that never route through the switch (creating a session
// jumps to "sessions"), so a start/stop pair hung off the switch would leak a
// timer down one path and miss starting it down another. Asking the store each
// tick cannot get out of step with it.
window.setInterval(() => {
  const state = store.get();
  if (state.phase === "app" && state.view === "tasks") {
    refreshTasks();
  }
}, TASK_HEALTH_POLL_MS);


/** Refetches the authoritative task list and commits it to the store. Failures are
 *  swallowed: the events plane / a later action retries, exactly like the Snapshot
 *  resync.
 *
 *  Fenced (#3654) because this is called from a mutation, a debounced event resync,
 *  a view switch, and the poll above: a request issued just before an edit can
 *  resolve just after the edit's own refetch, restoring the pre-mutation list — an
 *  old health verdict, or a row that was removed — until something else happens to
 *  refresh. The poll is what made these genuinely concurrent rather than merely
 *  capable of it (#3626 review). */
const tasksRefetcher = createFencedRefetcher({
  readToken: () => token,
  fetch: listTasks,
  commit: (tasks) => {
    // Reconcile the project scope against the new task set (redesign PR2): a
    // task-only project appears once its tasks load, and drops when its last task
    // is removed (if it also has no live sessions). This is what makes a task-only
    // repo reachable in the switcher and its tasks scoped to it.
    const sessions = store.get().sessions;
    // An active deep-link visit to an ARCHIVED session must survive a background
    // task reconciliation: passing the visited repo as visitedRoot (parallel to
    // applySessions) keeps the scope on it, so an unrelated task.* event in another
    // repo does not demote a held visit before the next session commit can recover
    // it. Without this, reconcileProject would switch the scope off /visit-repo and
    // applySessions' scope-drop would clear the visited selection and its URL.
    const visited = visitId && store.get().selectedId === visitId
      ? sessions.find((s) => s.id === visitId && isArchived(s))
      : null;
    const selectedProject = reconcileProject(
      sessions,
      tasks,
      loadProjectChoice(),
      store.get().selectedProject,
      projectRoots(store.get().registeredProjects),
      visited?.worktree?.repo_path ?? null,
    );
    store.set({ tasks, selectedProject, tasksError: "" });
  },
  onError: (e: unknown) => store.set({ tasksError: errorText(e) }),
});

function refreshTasks(): void {
  tasksRefetcher.refresh();
}

/** Debounced task refetch for a burst of task.* events, mirroring requestResync. */
function requestTaskResync(): void {
  if (taskResyncTimer !== null) {
    return;
  }
  taskResyncTimer = window.setTimeout(() => {
    taskResyncTimer = null;
    refreshTasks();
  }, 150);
}

/** Refetches the daemon's registered projects and commits them (#2456 union),
 *  reconciling the scope so a just-registered project is a valid selection. This is
 *  what makes the "+ Add project" affordance observable: openAddProject writes via
 *  RegisterProject and closes the modal, and the resulting projects.changed event
 *  lands here to surface the new project in the switcher — no reload, no session
 *  required. Mirrors refreshTasks; a transport failure leaves the last-known list up.
 *
 *  Fenced (#3659) because registering a project fires BOTH triggers by design: the
 *  modal calls this directly, and the projects.changed it causes schedules the
 *  debounced resync. Both are in flight at once, so an unfenced direct response
 *  resolving last commits the PRE-registration list — the just-registered project
 *  drops back out of the switcher, and selectedProject is recomputed from that stale
 *  list. That is the one interaction the affordance exists for.
 *
 *  fetch is listProjects, NOT fetchRegisteredProjects (which degrades to [] for the
 *  initial connect): on a resync a transport blip must LEAVE the last-known list up,
 *  exactly as refreshTasks does — blanking it to [] would drop a registered project
 *  out of the switcher on a transient failure. */
/** Bounds one registry read. fetch carries no deadline, so a daemon that
 *  accepts and never answers would keep the request — and its per-origin
 *  connection-pool slot — pending forever, and every conflict timer or settle
 *  refetch that calls refreshRegisteredProjects would pile up one more (#4888
 *  review). 30s is far past anything a local registry read should take. */
const REGISTRY_READ_MS = 30_000;

const projectsRefetcher = createFencedRefetcher({
  readToken: () => token,
  fetch: listProjects,
  timeoutMs: REGISTRY_READ_MS,
  commit: commitRegisteredProjects,
  onError: (e: unknown) => store.set({ projectsError: errorText(e) }),
});

/** Commits a fenced registry read, reconciling the selected project against it. */
function commitRegisteredProjects(projects: RegisteredProject[]): void {
  // The authoritative list settles what a learned registration became: a settled
  // id the registry no longer holds was deleted or rebound away, so a later write
  // must re-register instead of failing on the stale id; an uncertain outcome the
  // registry now names is determinate and takes the recorded id.
  const byRoot = new Map(projects.map((p) => [p.root, p.id]));
  for (const [root, learned] of projectColorRegistrations) {
    if ("uncertain" in learned) {
      const id = byRoot.get(root);
      if (id !== undefined) projectColorRegistrations.set(root, { id });
    } else if (byRoot.get(root) !== learned.id) {
      // The registry must still map THIS root to the learned id: an id that
      // survives only under another root means this one was rebound away, and
      // the stale mapping would write the next color onto the rebound project.
      projectColorRegistrations.delete(root);
    }
  }
  const sessions = store.get().sessions;
  // An active deep-link visit's repo must stay scoped across a registry read too
  // (parallel to applySessions' visitedRoot): without this, registering a nearby
  // project would demote a held archived-only visit before the next session commit
  // recovers it.
  const visited = visitId && store.get().selectedId === visitId
    ? sessions.find((s) => s.id === visitId && isArchived(s))
    : null;
  const selectedProject = reconcileProject(
    sessions,
    store.get().tasks,
    loadProjectChoice(),
    store.get().selectedProject,
    projectRoots(projects),
    visited?.worktree?.repo_path ?? null,
  );
  store.set({ registeredProjects: projects, selectedProject, projectsError: "" });
}

function refreshRegisteredProjects(): void {
  projectsRefetcher.refresh();
}

/** What the writer learned about a root's durable registration. A settled id
 *  feeds later queued writes — a choice captured before the first write
 *  registered the project must not call registerProject again, or a rebind in
 *  between would register the old root as a second project. An uncertain one
 *  gates a following delete until registerProject makes it determinate. */
const projectColorRegistrations = new Map<string, { id: string } | { uncertain: true }>();

/** Sets a project's color. A project known only from its sessions has no registry
 *  record to hold a color, so it is registered first (idempotent on the daemon).
 *  Each choice is fenced to the connection and credential it was made under, and
 *  keeps the project id it was made for, so a rebind cannot turn it into a new
 *  registration of the old root. Deleting the project cancels it (openDeleteProject). */
const projectColorWriter = createLatestWriter<{ color: string; tok: string; connection: number; projectId: string | null }>(
  async (root, { color, tok, connection, projectId: known }) => {
    const current = (): boolean => isCurrentConnection(connection, tok);
    if (!current()) return;
    const learned = projectColorRegistrations.get(root);
    const projectId = known ?? (learned && "id" in learned ? learned.id : null) ?? await (async () => {
      try {
        const project = await registerProject(root, tok);
        projectColorRegistrations.set(root, { id: project.id });
        return project.id;
      } catch (e) {
        if (isMutationOutcomeUncertain(e)) projectColorRegistrations.set(root, { uncertain: true });
        throw e;
      }
    })();
    if (!current()) return;
    await setProjectColor(projectId, color, tok);
    if (current()) refreshRegisteredProjects();
  },
  (e: unknown, _root, { tok, connection }) => {
    if (isCurrentConnection(connection, tok)) surfaceMutationError(e);
  },
);

function isCurrentConnection(connection: number, tok: string): boolean {
  return connection === connectionGeneration && token === tok;
}

function doSetProjectColor(root: string, color: string): void {
  const tok = token;
  if (tok === null) return;
  const projectId = store.get().registeredProjects.find((r) => r.root === root)?.id ?? null;
  void projectColorWriter.set(root, { color, tok, connection: connectionGeneration, projectId });
}

/** Debounced registry refetch for a burst of projects.changed events, mirroring
 *  requestTaskResync. */
function requestProjectsResync(): void {
  if (projectsResyncTimer !== null) {
    return;
  }
  projectsResyncTimer = window.setTimeout(() => {
    projectsResyncTimer = null;
    refreshRegisteredProjects();
  }, 150);
}

const loadTaskForm = taskFormLoader();

/** Runs `open` with the task form (task_form_slot.ts): once loaded, unless a
 *  modal opened or the connection went meanwhile; a failed load says so. */
function withTaskForm(open: (m: TaskFormModule) => void): void {
  const tok = token;
  const generation = modalGeneration;
  loadTaskForm(open, () => token === tok && modalGeneration === generation && !modal, () => showTransientNotice(TASK_FORM_FAILED, false));
}

/** Opens the add-task modal, its project picker seeded from the live projects. On
 *  submit it builds a task.Task (a fresh id, exactly one trigger) and POSTs AddTask;
 *  the created task also arrives via a task.created event, and a refetch reconciles.
 *  Errors (a bad cron expression, a duplicate) surface in the modal for a retry. */
function openAddTask(): void {
  // The picker's projects come from sessions AND tasks (redesign PR2, Greptile
  // follow-on Fix 1), so a TASK-ONLY project is selectable and the default lands on
  // the currently-scoped project — adding a task targets ITS repo, and is never
  // blocked by the absence of a session.
  withTaskForm((form) => openModal(
    form.addTaskModal(pickerProjects(store.get().sessions, store.get().tasks, projectRoots(store.get().registeredProjects)), store.get().selectedProject, {
      loadPrograms,
      loadOnComplete: () => listOnComplete(token ?? ""),
      loadHosts,
      onSubmit: (input: AddTaskInput) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        m.setBusy(true);
        void addTask(buildTask(input), tok)
          .then(() => {
            // An RPC that resolves across a reconnect must not close whatever
            // modal the NEW connection has open — only ours.
            if (modal === m) closeModal();
            refreshTasks();
          })
          .catch((e) => {
            if (isMutationCommittedError(e)) {
              if (modal === m) closeModal();
              refreshTasks();
              surfaceTabError(e);
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      onCancel: closeModal,
    }),
  ));
}

/** Opens the edit-task modal seeded from the task, then submits the collected fields
 *  as a field-level UpdateTask patch (#1935) keyed by the task's stable id; the
 *  task.updated event + a refetch reconcile. Errors surface in the modal for a retry.
 *
 *  `enabled` is intentionally NOT in the patch — the toggle owns that bit, and
 *  omitting it preserves a disabled task's state across an edit (the field-level
 *  merge leaves an unsent field as-stored, #1700). Every other field the form
 *  collects IS sent, as an INLINE literal: the surface-parity field audit derives the
 *  web's reach from the values passed here (not the TS type), so each editable field
 *  must appear at this exact call site. The unused trigger is cleared to "" — safe on
 *  the HTTP/JSON path, which (unlike the CLI's gob socket) never elides "" to nil. */
function openEditTask(task: TaskData): void {
  withTaskForm((form) => openModal(
    form.editTaskModal(pickerProjects(store.get().sessions, store.get().tasks, projectRoots(store.get().registeredProjects)), task, {
      loadPrograms,
      loadOnComplete: () => listOnComplete(token ?? ""),
      loadHosts,
      onSubmit: (input: AddTaskInput) => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        m.setBusy(true);
        const value = buildTask(input);
        // `cron_expr` and `watch_cmd` are patched only when CHANGED
        // (semantically, not bytewise — see patchedCronExpr/patchedWatchCmd):
        // an untouched re-save must not rewrite a non-canonical-but-equivalent
        // stored cron spelling (leading zeros, dow 7, unsorted day list) or trim
        // a stored watch command's surrounding whitespace, which the picker /
        // submit canonicalizes/trim while parseCron and the store are lenient
        // (#8242/#2057). The unused trigger clears to "" only when the task
        // actually carried it (otherwise undefined drops out of the JSON, same
        // no-op as `host` below). Both keys stay present so the surface-parity
        // field audit (parity/honesty_test.go) still derives their reach here.
        // `target_session` follows the SAME changed-gate: the form seeds the
        // field verbatim but submit trims, and the daemon stores it RAW and
        // compares byte-wise for retarget (CanonicalTargetSession preserves
        // non-blank values verbatim), so an untouched re-save on a padded
        // stored target would otherwise rewrite the bytes — silently
        // redirecting the next fire to the trimmed title AND resetting
        // TargetLostRefusals on a no-op (#8150). `patchedTargetSession` compares
        // the field's RAW form value (targetSessionRaw) to the stored bytes, so a
        // padded stored value round-trips intact on an untouched save while an
        // explicit whitespace-only retarget (stripping padding off
        // " mysession " → "mysession" — a distinct target under
        // CanonicalTargetSession, which a trimmed-only comparison would drop)
        // still rides the patch with the submit-trimmed value.
        // `host` is patched only when CHANGED (undefined drops out of the JSON): an
        // unrelated edit must not re-validate, and fail on, a host removed from the
        // list since the task was written. `deliver` follows the same rule.
        void updateTask(
          task,
          {
            name: input.name,
            prompt: input.prompt,
            cron_expr: patchedCronExpr(input.trigger, input.cron, task.cron_expr ?? ""),
            watch_cmd: patchedWatchCmd(input.trigger, input.watchCmd, task.watch_cmd ?? ""),
            target_session: patchedTargetSession(input.targetSessionRaw ?? input.targetSession, task.target_session ?? ""),
            on_complete: value.on_complete ?? "",
            deliver: (value.deliver ?? "") !== (task.deliver ?? "") ? value.deliver ?? "" : undefined,
            max_concurrent_runs: value.max_concurrent_runs ?? 0,
            host: (input.host ?? "") !== (task.host ?? "") ? input.host ?? "" : undefined,
            project_path: input.projectPath,
            program: input.program,
          },
          tok,
        )
          .then(() => {
            if (modal === m) closeModal();
            refreshTasks();
          })
          .catch((e) => {
            if (isMutationCommittedError(e)) {
              if (modal === m) closeModal();
              refreshTasks();
              surfaceTabError(e);
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      onCancel: closeModal,
    }),
  ));
}

/** Enables/disables a task (UpdateTask with `enabled` flipped), then refetches. A
 *  failure surfaces as the shared transient toast (task ops have no modal). Keys off
 *  the task's stable id — requireTaskID in the api layer refuses a missing one. */
async function toggleTask(task: TaskData): Promise<boolean> {
  const tok = token;
  if (tok === null) {
    return false;
  }
  // Ship ONLY the flipped bit as a field-level patch (#1700): the toggle must
  // not carry the rest of this (possibly-stale) cached task, or it could revert a
  // concurrent edit another client made to the prompt/trigger/target.
  try {
    await updateTask(task, { enabled: !task.enabled }, tok);
  } catch (e) {
    const committed = isMutationCommittedError(e);
    if (committed) {
      refreshTasks();
    }
    surfaceTabError(e);
    return committed;
  }
  refreshTasks();
  return true;
}

/** Fires a task now (TriggerTask), then refetches to pick up the new last-run. The
 *  tasks pane only offers this for enabled cron tasks (the daemon refuses disabled +
 *  watch tasks); a failure still surfaces as a toast. */
function doTriggerTask(task: TaskData): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  void triggerTask(task, tok)
    .then(refreshTasks)
    .catch((e) => {
      // A committed run (auto-created session, start unconfirmed) still moved
      // last-run: refetch, and show the warning rather than a plain success.
      if (isMutationCommittedError(e)) {
        refreshTasks();
      }
      surfaceTabError(e);
    });
}

/** Dismisses the selected session's attention request — the × on the header chip.
 *  The clear names the request the chip showed, so an agent that raised a newer
 *  one meanwhile keeps it. */
function doClearAttention(): void {
  const sel = selectedSessionData();
  const tok = token;
  const setAt = sel?.attention?.set_at;
  if (!sel || tok === null || !setAt) {
    return;
  }
  void clearAttention(sel.id ?? "", setAt, tok).catch(surfaceTabError);
}

/**
 * Resumes the selected session from its usage-limit wall (#1934) — the web's
 * analogue of the TUI's `c`.
 *
 * No confirm, matching the TUI: it is not destructive, and it re-delivers the
 * prompt the session was already going to run.
 *
 * No optimistic clear, DEPARTING from the TUI — deliberately. The TUI clears the
 * row's limit state locally for instant feedback; the web is a read-only
 * projection of the daemon's state (#960 single writer), so it lets the resulting
 * session.updated event drop the ◆ badge. Faking the cleared state here would put
 * the projection ahead of the daemon and show a resumed session that, if the
 * resume failed downstream, is still parked.
 *
 * The same endpoint explicitly retries an inspected, delivery-unconfirmed
 * account or agent handoff. The daemon still refuses a row with neither recovery
 * obligation, so a click that races settlement surfaces an error rather than an
 * unwanted prompt.
 */
function doRetryLimit(): void {
  const sel = selectedSession();
  const tok = token;
  // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
  if (!sel || tok === null) {
    return;
  }
  void resumeFromLimit(sel.id, sel.title, tok).then((note) => {
    if (note) {
      surfaceNotice(note);
    }
  }).catch((e) => {
    if (isMutationCommittedError(e)) {
      surfaceMutationError(e, "confirmed");
      return;
    }
    surfaceTabError(e);
  });
}

/**
 * Retires the selected session's pending handoff mission WITHOUT resending it
 * (#4429) — the web's "Mark delivered", the no-resend half of the TUI's `c`
 * resolve picker.
 *
 * Unlike Retry this DOES confirm: the attestation is the operator's — "the pane
 * already shows the incoming agent acting on its mission" — and it retires a
 * durable obligation on that word, so the click must be deliberate. The daemon
 * probes the runtime, settles the leftover fence, and persists; the resulting
 * session.updated event drops the row's pending-delivery state. No optimistic
 * clear, same as doRetryLimit: the web is the daemon's projection.
 *
 * Uses the FULL projection (selectedSessionData, not the id/title-only
 * selectedSession): the re-check on the freshest snapshot keeps a stale button
 * from attesting against a row whose verdict already settled.
 */
function doMarkDelivered(): void {
  const sel = selectedSessionData();
  if (!sel || !sel.id) {
    return;
  }
  const target = { id: sel.id, title: sel.title };
  openModal(
    markDeliveredModal(
      target.title,
      () => {
        const tok = token;
        // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        m.setBusy(true);
        void confirmHandoffDelivery(target.id, target.title, tok)
          .then(closeModal)
          .catch((e) => {
            if (isMutationCommittedError(e)) {
              if (modal === m) closeModal();
              requestResync();
              surfaceMutationError(e, "confirmed");
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      closeModal,
    ),
  );
}

/**
 * Hands the selected session off to a different agent (#2013) — the web's analogue
 * of the TUI's `F`. Opens the agent picker (excluding the running agent); on confirm
 * it swaps the agent in place via HandoffSession, keeping the worktree and branch,
 * and the resulting session.updated event repaints the rail.
 *
 * Gated on the daemon-projected `can_handoff` — the button that calls this only
 * appears for a handoff-capable selection — and re-checked here, so a stale click
 * still surfaces the daemon's error rather than acting. Unlike Retry this DOES
 * confirm: the picker modal is the confirmation, matching the TUI, because a handoff
 * stops a working agent and starts another. Uses the FULL projection (id + current
 * agent), which the id/title-only selectedSession() omits. */
const loadSessionDialogs = sessionDialogsLoader();

function doHandoff(): void {
  const sel = selectedSessionData();
  if (!sel || !sel.id) {
    return;
  }
  const target = { id: sel.id, title: sel.title };
  // The Handoff action is the invoker of whichever dialog follows, so focus
  // returns to it even when the move dialog replaces the handoff modal.
  const invoker = captureModalInvoker();
  if (!canHandoff(sel)) {
    // A hook session cannot swap its agent, but the daemon may offer the move
    // back (#8656): the action then opens the move directly.
    if (sel.move_to === "local") openMoveModal(target, "local", "local", invoker);
    return;
  }
  const repoPath = sel.worktree?.repo_path ?? "";
  // The picker is in the session dialogs' lazy chunk: needed only after a click.
  const tok0 = token;
  const generation = modalGeneration;
  loadSessionDialogs(
    ({ handoffModal }) => openModal(
      handoffModal(sel.title, sel.current_agent ?? "", sel.program ?? "", {
        // The agent enum is global (#1970), so the picker asks with no repo scope.
        loadPrograms: () => loadPrograms(""),
        loadAccounts: () => loadCreateAccounts(sel.worktree?.repo_path ?? ""),
        currentAccount: sel.account,
        // A local session may move to a hook sandbox: the catalog the new-session
        // form loads says so (#8656).
        loadMoveTarget: () => (token === null || repoPath === ""
          ? Promise.resolve(null)
          : listBackends(repoPath, token).then((catalog) => moveTargetOption(catalog.backends ?? []))),
        onMove: (dest) => openMoveModal(target, dest.name, dest.label, invoker),
        onSubmit: (to: string, account?: string) => {
          const tok = token;
          // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
          if (tok === null || !modal) {
            return;
          }
          const m = modal;
          m.setBusy(true);
          void handoffSession(target.id, target.title, to, tok, account)
            .then(() => {
              if (modal === m) closeModal();
            })
            .catch((e) => {
              if (isMutationCommittedError(e)) {
                if (modal === m) closeModal();
                requestResync();
                surfaceMutationError(e, "confirmed");
                return;
              }
              m.setBusy(false);
              m.setError(errorText(e));
            });
        },
        onCancel: closeModal,
      }),
      false,
      invoker,
    ),
    () => token === tok0 && modalGeneration === generation,
    () => showTransientNotice(SESSION_DIALOG_FAILED, false),
  );
}

const loadMoveModal = moveModalLoader();

/** Opens the move dialog for `target` (#8656): it checks with the daemon, then
 *  moves on confirm. The move takes minutes; the dialog stays busy meanwhile, and
 *  the session's updates repaint the rail as it goes. */
function openMoveModal(target: { id: string; title: string }, backend: string, destination: string, invoker: ModalInvoker): void {
  // The dialog is a lazy chunk (move_modal_slot.ts). The hand-off modal may be
  // the one open when Move is pressed, so "still wanted" is: the same modal and
  // connection as at the click.
  const tok = token;
  const generation = modalGeneration;
  const was = modal;
  loadMoveModal(
    (m) => openMoveModalNow(m, target, backend, destination, invoker),
    () => token === tok && modalGeneration === generation && modal === was,
    () => showTransientNotice(MOVE_DIALOG_FAILED, false),
  );
}

/** openMoveModal once the dialog's chunk is loaded. */
function openMoveModalNow(
  { moveModal, checkSessionMove, moveSession, runMove }: MoveModalModule,
  target: { id: string; title: string }, backend: string, destination: string, invoker: ModalInvoker,
): void {
  openModal(
    moveModal(target.title, backend, destination, {
      check: () => (token === null ? Promise.reject(new Error("not authorized")) : checkSessionMove(target.id, target.title, backend, token)),
      onSubmit: (discard: string[]) => {
        const tok = token;
        if (tok === null || !modal) {
          return;
        }
        const m = modal;
        void runMove({
          move: () => moveSession(target.id, target.title, backend, discard, tok),
          dialogOpen: () => modal === m,
          closeDialog: closeModal,
          setBusy: (busy) => m.setBusy(busy),
          setError: (message) => m.setError(message),
          resync: requestResync,
          outcome: (e, kind) => surfaceMutationError(e, kind),
          done: (res) => {
            const why = res.conversation?.carry_failure;
            surfaceNotice(`${target.title} now runs ${backend === "local" ? "locally" : `in ${destination}`}${why ? ` · its conversation did not resume: ${why}` : ""}`);
          },
        });
      },
      onCancel: closeModal,
    }),
    false,
    invoker,
  );
}

/** Opens "Move under…" for `target` (#8899): the project's live sessions other
 *  than it and those below it, plus the top layer. A refusal keeps the dialog
 *  open with the daemon's words; a move repaints through session.updated. */
function openReparentModal(target: ManagedSession): void {
  const tok = token;
  const generation = modalGeneration;
  const invoker = captureModalInvoker();
  loadSessionDialogs(
    (m) => openReparentModalNow(m, target, invoker),
    () => token === tok && modalGeneration === generation,
    () => showTransientNotice(SESSION_DIALOG_FAILED, false),
  );
}

function openReparentModalNow({ reparentModal, reparentSession }: SessionDialogsModule, target: ManagedSession, invoker: ModalInvoker): void {
  const { sessions, selectedProject } = store.get();
  const live = sessions.find((s) => s.id === target.id) ?? target;
  const targets = moveTargets(orderedSessions(scopeToProject(sessions, selectedProject)), target.id);
  openModal(
    reparentModal(live as SessionData & { id: string }, targets, {
      onSubmit: (parentId) => {
        const tok = token;
        if (tok === null || !modal) return;
        const m = modal;
        m.setBusy(true);
        void reparentSession(target, parentId, tok)
          .then(() => {
            if (modal === m) closeModal();
            requestResync();
          })
          .catch((e) => {
            if (isMutationCommittedError(e)) {
              if (modal === m) closeModal();
              requestResync();
              surfaceMutationError(e, "confirmed");
              return;
            }
            m.setBusy(false);
            m.setError(errorText(e));
          });
      },
      onCancel: closeModal,
    }),
    false,
    invoker,
  );
}

/**
 * The web's entry to `af proposal start|attach|detach` (#6753, the
 * proposal.agent-workflow parity gap): opens the proposal modal, which lists the
 * session's attachments and the project's proposals and submits the three verbs
 * over the same daemon routes the CLI calls (daemon/proposals.go). Start and
 * attach make the daemon open a Docs tab for the session; the roster event that
 * publishes it flows through the normal snapshot path and the auto-split places
 * it beside the agent — nothing client-side manufactures a tab.
 *
 * Gated on canProposal — the button only appears for a live session whose
 * workspace is on this daemon (start/attach refuse off-box workspaces, where
 * the agent cannot open the daemon-host proposal docs) — and re-checked here
 * so a stale click does nothing rather than acting. The session's Docs tabs
 * seed the modal's attachment line optimistically; the loaded catalog's
 * attached_sessions reconciles it against the store.
 */
function doProposal(): void {
  const sel = selectedSessionData();
  if (!sel || !sel.id || !canProposal(sel)) {
    return;
  }
  const sessionId = sel.id;
  // Optimistic seed only — a closed or never-opened Docs tab lies about the
  // attachment, and an unattached session's Docs tab lies the other way. The
  // modal reconciles against the store's attached_sessions once it loads.
  const attached = sessionTabs(sel)
    .filter((t) => t.kind === TabKind.Docs && typeof t.proposal === "string" && t.proposal !== "")
    .map((t) => t.proposal as string);

  // The modal, its verbs and the submit path are in the session dialogs' lazy
  // chunk (proposal_flow.ts): needed only after a click.
  const tok = token;
  const generation = modalGeneration;
  loadSessionDialogs(
    ({ openProposal }) => openProposal({
      sessionTitle: sel.title,
      sessionId,
      attached,
      token: () => token,
      modal: () => modal,
      openModal: (m) => openModal(m),
      closeModal,
      requestResync,
      surfaceNotice,
      committed: isMutationCommittedError,
      surfaceCommitted: (e) => surfaceMutationError(e, "confirmed"),
    }),
    () => token === tok && modalGeneration === generation,
    () => showTransientNotice(SESSION_DIALOG_FAILED, false),
  );
}

/** Removes a task (RemoveTask), then refetches. Keys off the stable id. */
function doRemoveTask(task: TaskData): void {
  const tok = token;
  if (tok === null) {
    return;
  }
  openModal(removeTaskModal(task.name || task.id, () => {
    if (!modal || token !== tok) return;
    const handle = modal;
    handle.setBusy(true);
    void removeTask(task, tok).then(() => { if (modal === handle) closeModal(); return refreshTasks(); })
      .catch((error) => {
        if (isMutationCommittedError(error)) {
          if (modal === handle) closeModal();
          refreshTasks();
          surfaceTabError(error);
          return;
        }
        handle.setBusy(false);
        handle.setError(errorText(error));
      });
  }, closeModal));
}

// A stop while the question is open (a switch, a hidden page) closes it too.
setVoicePrivacyPrompt((message, signal) => new Promise<boolean>((resolve) => {
  const notice = voicePrivacyModal(message, () => { closeModal(); resolve(true); }, () => { closeModal(); resolve(false); });
  openModal(notice);
  signal.addEventListener("abort", () => { if (modal === notice) closeModal(); resolve(false); }, { once: true });
}));

/** The action callbacks the shell + login view invoke. */
// --- theme (redesign PR1) --------------------------------------------------

/** Applies a theme choice: persist it, stamp data-theme on <html> (the CSS resolves
 *  the right token layer synchronously), reflect it in the store so the appbar toggle
 *  highlights it, and re-theme the live terminals (xterm can't read CSS vars, so it's
 *  repainted from theme.ts's derived palette). */
function setTheme(choice: ThemeChoice): void {
  if (store.get().themeChoice === choice) {
    return;
  }
  persistThemeChoice(choice);
  stampTheme(choice);
  store.set({ themeChoice: choice });
  splitView.applyTheme();
}

/** While the choice is System, follow the OS: a prefers-color-scheme flip re-themes the
 *  terminals to match (the CSS chrome already reacts via the media query). An explicit
 *  Light/Dark choice ignores the OS. */
function watchSystemTheme(): void {
  let mql: MediaQueryList;
  try {
    mql = window.matchMedia("(prefers-color-scheme: dark)");
  } catch {
    return; // no matchMedia (very old / headless): nothing to follow
  }
  const onChange = (): void => {
    if (store.get().themeChoice === "system") {
      refreshThemeMode();
      splitView.applyTheme();
    }
  };
  if (typeof mql.addEventListener === "function") {
    mql.addEventListener("change", onChange);
  } else if (typeof mql.addListener === "function") {
    // Safari < 14 fallback.
    mql.addListener(onChange);
  }
}

const actions = {
  connect,
  disconnect,
  open: openFromRail,
  copyLink: () => {
    const id = store.get().selectedId;
    if (!id) return;
    void copyText(sessionURL(id)).then((ok) =>
      showTransientNotice(ok ? "Link copied" : "Copy failed · copy the address bar link"),
    );
  },
  newSession,
  kill: (session: KillableSession) => openConfirm("kill", session),
  archive: (session: ActionableSession) => openConfirm("archive", session),
  restore: (session: ActionableSession) => openConfirm("restore", session),
  retryLimit: doRetryLimit,
  clearAttention: doClearAttention,
  answerQuestion: (entry: QuestionEntry, input: AnswerInput) => questionsSync.answer(entry, input),
  readToken: () => token,
  markDelivered: doMarkDelivered,
  handoff: doHandoff,
  proposal: doProposal,
  switchTab,
  layoutChanged: () => splitView.refit(),
  closePane: () => splitView.closeFocusedPane(),
  openTab,
  newTab: createSessionTab,
  closeTab: closeSessionTab,
  renameTab: renameSessionTab,
  reorderTab: reorderSessionTab,
  dismissNotice: () => {
    if (store.get().mutationError) store.set({ mutationError: undefined });
    else clearTabError();
  },
  retryConnection: () => { void bootstrap(); },
  retryTasks: refreshTasks,
  notice: surfaceNotice,
  paneDropHintAt: (x: number, y: number) => splitView.showTabDropHintAt(x, y),
  clearPaneDropHint: () => splitView.clearTabDropHint(),
  dropTabOnPaneAt: (x: number, y: number, drag: DragPayload) => splitView.dropTabAt(x, y, drag),
  switchView,
  setConfigValue: applyConfigValue,
  stepTerminalFontSize: (delta: number) => stepTerminalFontSize(delta),
  voiceTarget: () => splitView.focusedVoiceTarget(),
  photoTarget: () => splitView.focusedPhotoTarget(),
  find: () => splitView.findInFocused(),
  openConfigAssistant: doOpenConfigAssistant,
  openKeys: openKeysOverlay,
  explainConfig: explainConfigValue,
  registerAccount: doRegisterAccount,
  openAccountLogin: doOpenAccountLogin,
  hostCheck: doHostCheck,
  hostAdd: doHostAdd,
  hostRemove: doHostRemove,
  switchProject,
  setStatusFilter,
  resetStatusFilter,
  setFold,
  reparent: openReparentModal,
  loadMoreArchived,
  addTask: openAddTask,
  editTask: openEditTask,
  toggleTask,
  triggerTask: doTriggerTask,
  removeTask: doRemoveTask,
  deleteProject: openDeleteProject,
  addProject: openAddProject,
  rebindProject: openRebindProject,
  setProjectColor: doSetProjectColor,
  setTheme,
};

// --- attach terminal wiring ------------------------------------------------

/** Syncs the split view to the current selection: shows the selected session's layout
 *  (its retained tree, or a fresh single leaf), reconciling live terminals. Called on
 *  every store change, it is cheap on a no-op — the split view only rebuilds terminals
 *  when the session changes or the tab list shrinks/grows, so a live rail event never
 *  disturbs an open, focused pane. */
function syncSplit(state: AppState): void {
  const selId = state.selectedId;
  const tok = token;
  // The initial tab for a session shown for the first time: the store's activeTab
  // (reset to 0 on a fresh selection), clamped to the session's real tab list so a
  // stale index can never bind a pane to a tab that doesn't exist.
  const initialTab = clampActiveTab(state.sessions, selId, state.activeTab);
  const selected = selId ? state.sessions.find((s) => s.id === selId) : null;
  // Selection is presentation state; it is not proof that a runtime may be
  // entered. Startup-unknown rows remain selectable as durable cleanup records,
  // so bind SplitView only when the daemon also projected a lifecycle capability.
  // This is the stream-side choke point complement to focusTerminal's keyboard
  // fence: neither merely selecting nor attaching can reuse an uncertain binding.
  const runtimeSelected = selected && isOpenableSession(selected) ? selected : null;
  const runtimeSessionId = runtimeSelected ? selId : null;
  // The ordered tab identities, so the split view can (a) know the live tab count and
  // (b) reject a drop whose drag-time snapshot no longer matches (a mid-drag reorder).
  const tabIds = runtimeSelected ? sessionTabs(runtimeSelected).map(tabIdentity) : ["0:"];
  // The REAL daemon ids ("" where a tab has none), parallel to tabIds. The split view
  // needs BOTH: tabIds is its local identity/change-detection key (always non-empty,
  // synthesized when needed), while these are the only values it may send as a
  // ?tab_id= or trust as collision-proof (#1779).
  const tabRealIds = runtimeSelected ? sessionTabs(runtimeSelected).map(tabRealId) : [""];
  // The per-tab iframe target for web tabs (undefined for terminal tabs), parallel
  // to tabIds, so the split view can iframe a web leaf.
  // A Docs tab has no URL; its target is the proposal slug it edits.
  const tabTargets = runtimeSelected
    ? sessionTabs(runtimeSelected).map((t) => (t.kind === TabKind.Docs ? t.proposal : t.url))
    : [];
  // The kind of each tab, parallel to tabIds — the split view reads it to tell a web
  // tab from a terminal one now that the identity is the opaque stable id (#1738).
  const tabKinds = runtimeSelected ? sessionTabs(runtimeSelected).map((t) => t.kind) : [];
  // Each tab's NAME, parallel to tabIds — what the pane headers render, with the kind,
  // through the same tablabel.ts derivation the tab bar uses (#1813). Before this the
  // panes had no name to render and drew a positional "Tab N" instead.
  const tabNames = runtimeSelected ? sessionTabs(runtimeSelected).map((t) => t.name) : [];
  // Whether the shown session is archived (#1809 follow-up): an archived session's
  // preserved web tabs render an inert placeholder rather than a live frame, and the
  // flip re-renders them on archive/restore even when the tab list is unchanged.
  const archived = runtimeSelected ? isArchived(runtimeSelected) : false;
  // `tok !== null` not `tok`: "" is the authorized-tokenless credential (#1696), so a
  // loopback client still attaches its live panes.
  splitView.setSession(
    tok !== null ? runtimeSessionId : null,
    tok,
    tabIds,
    initialTab,
    tabTargets,
    tabKinds,
    tabRealIds,
    archived,
    tabNames,
    runtimeSelected ? sessionTabs(runtimeSelected).map((t) => t.web_proxied) : [],
  );
}

function disposeSplit(): void {
  splitView.dispose();
  termHost.replaceChildren(); // clear any leftover pane DOM
}

// --- events plane wiring ---------------------------------------------------

function startStream(tok: string): void {
  stopStream();
  stream = new EventStream(tok, {
    onEvent,
    onResync: () => {
      sessionsSettled = false;
      markArchiveDirty();
      requestResync();
      // Missed events are not replayed, so open Docs tabs refresh themselves.
      publishProposalResync();
    },
    onStatus: (s: EventStreamStatus, retryAt?: number) => {
      if (s !== "open") markArchiveDirty();
      // Cleared on EVERY status, "open" included, and before the store hears of
      // it: an open is followed by onResync's re-read, and until that commits the
      // rows are the pre-drop ones — so the watcher this store.set wakes must
      // already read them as unsettled (#7201 review).
      sessionsSettled = false;
      store.set({ live: s, liveRetryAt: retryAt ?? null });
    },
    // The WS upgrade keeps closing before open (see events.ts). Probe with an
    // authenticated resync: its 401 trips shouldForgetToken → disconnect().
    // Not /v1/auth-info, which says whether a token is required, not whether
    // this one is valid. `=== null`: "" is the tokenless credential (#1696).
    onAuthFailure: () => {
      if (token === null) {
        return;
      }
      requestResync();
    },
  });
  stream.start();
}

function stopStream(): void {
  // Invalidate a Snapshot that is already in flight. Clearing the timer alone only
  // prevents a request that has not started; a response from the previous stream
  // must not land in a newly-connected (possibly differently-authorized) app.
  resyncRequestGeneration += 1;
  // And every fenced projection, for the same reason and through one door the
  // generation+token fence cannot close by itself: reconnecting with the SAME
  // credential moves neither of them, and the tokenless loopback (#1696) makes
  // "the same credential" the ordinary path rather than an edge case. connect()
  // loads tasks and projects directly rather than through their refetchers, so
  // without this a request still in flight from the previous stream outlives the
  // disconnect and overwrites the freshly-connected list, restoring rows that were
  // removed while it was away (#3626 review). Config joins them in #3659: its view
  // is reachable straight after a reconnect, and the file the stale answer describes
  // may be a different daemon's.
  tasksRefetcher.invalidate();
  projectsRefetcher.invalidate();
  configRefetcher.invalidate();
  accountsRefetcher.invalidate();
  quotaRefetcher.invalidate();
  hostsCapabilityRefetcher.invalidate();
  root?.removeAttribute("data-af-resync-settled");
  sessionsSettled = false;
  if (resyncTimer !== null) {
    window.clearTimeout(resyncTimer);
    resyncTimer = null;
  }
  rejectResyncCompletions(new Error("Snapshot resync superseded by disconnect"));
  if (taskResyncTimer !== null) {
    window.clearTimeout(taskResyncTimer);
    taskResyncTimer = null;
  }
  if (projectsResyncTimer !== null) {
    window.clearTimeout(projectsResyncTimer);
    projectsResyncTimer = null;
  }
  if (stream) {
    stream.stop();
    stream = null;
  }
}

/**
 * Applies one events-plane delta to the store via the pure reducer (sessions.ts):
 * created/updated upsert in place, killed removes the row, and archived/restored
 * request a debounced re-Snapshot. The selection is re-validated (by id) against
 * the new list so a killed selected row clears — which syncTerminal then tears the
 * terminal down for.
 */
function onEvent(ev: WireEvent): void {
  // A web tab's page had a request of its own refused on the mirror (#8816);
  // its pane says why. Not a session delta.
  if (ev.type === "webtab.blocked") {
    const d = ev.data as unknown as { session_id?: string; tab_id?: string; pool?: string } | undefined;
    splitView.webTabBlocked(d?.session_id ?? "", d?.tab_id ?? "", d?.pool ?? "");
    return;
  }
  if (ev.type === "proposal.changed") {
    const change = parseProposalChange(ev);
    if (change) publishProposalChange(change);
    return;
  }
  // Task deltas (#1592 Phase 5 PR8) don't touch the session list; the daemon owns
  // tasks.json, so a task.created/updated/removed event just triggers a debounced
  // ListTasks refetch (the authoritative task projection). The session reducer
  // no-ops these, so run both: the reducer for session.* and the task refetch for
  // task.*.
  if (ev.type === "task.created" || ev.type === "task.updated" || ev.type === "task.removed") {
    requestTaskResync();
    return;
  }
  // A projects.changed delta (#2456 union) — a project registered or deleted, here or
  // by another client / the CLI / the TUI — refetches the registry so the switcher's
  // union reflects it. This is the mechanism that makes THIS client's own "+ Add
  // project" observable (openAddProject writes and closes; the echoed event surfaces
  // it). It then FALLS THROUGH to the session reducer, whose projects.changed case
  // (sessions.ts) requests a Snapshot resync so the derived-from-sessions half of the
  // project view also settles against authoritative state after a delete — without
  // the fall-through that branch is dead.
  if (ev.type === "projects.changed") {
    requestProjectsResync();
  }
  sessionEventGeneration += 1;
  const needsResync = optimisticSessions.event(ev);
  const evidence: RestoreEvidence | undefined = ev.data?.id
    ? { kind: ev.type === "session.restored" ? "restored" : "updated", id: ev.data.id } : undefined;
  applySessions(optimisticSessions.project(), evidence);
  if (needsResync || ev.type === "session.restored") {
    requestResync();
  }
}

/** Commits an externally-derived session list (an event delta or a resync) to the
 *  store, re-validating the selection AND the active tab against it. If the
 *  selection survives, the active tab is clamped to the (possibly changed) tab list
 *  so a tab closed/created out-of-band by another client can't leave the visible
 *  tab or the streamed tab pointing past the end; if the selection changed (e.g.
 *  the selected session was killed), the active tab resets to the agent tab. */
function applySessions(rows: SessionData[], evidence?: RestoreEvidence,
  authoritative: ReadonlyArray<SessionData> = optimisticSessions.authoritativeRows()): void {
  // Open `af ask` questions mark their sessions (#8448), so the rail and every
  // "needs you" surface read them like an attention request.
  const { sessions, questions } = questionsSync.decorate(rows);
  const prevSel = store.get().selectedId;
  let selectedId = pickSelection(sessions, prevSel);
  // A deep-link visit to an ARCHIVED session holds that session's repo scoped for the
  // visit. The target is archived, so its repo is not a root validRoots admits — an
  // archived-only repo (no live session, no task, no registration) drops out (#1735).
  // Without holding it, the next projection commit's reconcileProject demotes the
  // scope and the drop below clears the selection the visit just built. The visit
  // holds only while the visited archived session is the current selection; a rail
  // click, a kill, or a restore to live moves the selection off it and the visit ends
  // (visitedRoot null ⇒ visitId clears, restoring the #1735 demotion for a dead root).
  const visited = visitId && selectedId === visitId
    ? sessions.find((s) => s.id === visitId && isArchived(s))
    : null;
  const visitedRoot = visited?.worktree?.repo_path ?? null;
  // Reconcile the project scope against the new session set (redesign PR2): a project
  // that vanished (its last session gone) falls back gracefully to the persisted/
  // default one, so the rail is never pinned to a dead root.
  const selectedProject = reconcileProject(
    sessions,
    store.get().tasks,
    loadProjectChoice(),
    store.get().selectedProject,
    projectRoots(store.get().registeredProjects),
    visitedRoot,
  );
  // Drop a selection that no longer belongs to the scoped project, so the terminal
  // never stays attached to a session hidden from the (now re-scoped) rail.
  if (selectedId) {
    const sel = sessions.find((s) => s.id === selectedId);
    if (sel && sel.worktree?.repo_path !== selectedProject) {
      selectedId = null;
    }
  }
  if (!visitedRoot) visitId = null;
  // The split layout owns which TAB is focused; resolve its retained identity against
  // this roster before store.set synchronously rerenders AppShell. Keeping the old
  // ordinal for an unchanged selection is wrong when another client reordered tabs:
  // until syncSplit remaps the layout, that ordinal names a neighbour. A changed
  // selection uses the same retained-layout rule (#1855, as moveSelection).
  const settled = selectedId
    ? splitView.settledTab(selectedId, tabIdsOf(sessions, selectedId), tabSynthOf(sessions, selectedId))
    : 0;
  const activeTab = clampActiveTab(sessions, selectedId, settled);
  // Stamp the daemon's startup-skipped repo set onto the store when the snapshot
  // evidence carries it (#4742): the rail renders a persistent incompleteness
  // notice from this state instead of presenting the truncated rows as complete.
  // Event deltas (no snapshot evidence) leave skippedRepos untouched — the skip
  // set changes only on a snapshot refresh, so a session.* event never clears it.
  store.set({ sessions, questions, selectedProject, selectedId, activeTab,
    ...(evidence?.kind === "snapshot" ? {
      skippedRepos: evidence.skippedRepos ?? [],
      archive: archiveFromSnapshot(store.get().archive, evidence.archived),
    } : {}),
  });
  questionsSync.noteSessions(sessions);
  // Evidence distinguishes causal completion from delayed updates/cache repaints.
  if (evidence) pendingRestores.observe(authoritative.map(s => ({
    id: s.id, restoreEligible: isActionableSession(s) && s.lifecycle_action === "restore",
    restoreSettled: isActionableSession(s) && s.lifecycle_action === "archive",
  })), evidence);
}

/** The snapshot with the archive window folded back in (#6178). The startup and
 *  resync reads are live-only, so the archived rows the user has already paged in
 *  are not in them; rebuilding the list from the response alone would drop those
 *  rows on every resync and the archive would empty itself. They are re-read by id
 *  rather than kept as they were: a session deleted while this client missed the
 *  event must not linger, and one restored since is already in the live rows. */
// Set whenever the stream was not live (or asked for a resync): rows may have been
// archived or deleted unseen. A reconcile clears it only when its snapshot is applied
// (clearArchiveDirty), so a response discarded by a fence retries the discovery.
let archiveDirtyEpoch = 1;
let archiveCleanEpoch = 0;
function markArchiveDirty(): void { archiveDirtyEpoch++; }
function clearArchiveDirty(epoch: number): void { if (epoch > archiveCleanEpoch) archiveCleanEpoch = epoch; }

async function fetchSnapshotWithArchiveWindow(tok: string): Promise<SessionSnapshot & { archiveEpoch: number }> {
  const epoch = archiveDirtyEpoch;
  const snapshot = await fetchSessionSnapshot(tok);
  if (!snapshot.archived) return { ...snapshot, archiveEpoch: epoch };
  const live = new Set(snapshot.sessions.map((s) => s.id));
  const archive = store.get().archive;
  // Reads nothing while the stream stayed live and the counts did not move: a
  // deletion elsewhere then arrived as an event (adopt fence + event path).
  const { rows: kept, complete } = await reconcileWindow({
    held: optimisticSessions.authoritativeRows().filter((s) => isArchived(s) && !live.has(s.id)),
    live, archive, summary: snapshot.archived, dirty: epoch > archiveCleanEpoch, isArchived,
    fetchById: (ids) => fetchSessionsById(tok, ids),
    fetchPage: (project, before, limit) => fetchArchivedPage(tok, { project, before, limit }),
  });
  // A discovery that ran out of pages did not reconcile the window: leave the
  // dirty mark so the next resync tries again instead of calling it clean.
  return { ...snapshot, sessions: [...snapshot.sessions, ...kept], archiveEpoch: complete ? epoch : archiveCleanEpoch };
}

/** Reads the next page of the selected project's archive, newest first, into the
 *  rail (#6178). Runs when the archived group is shown and its first page is
 *  missing (maybeLoadArchive), and from the rail's "Show older" / "Retry" control. */
async function loadArchivedPage(): Promise<void> {
  const tok = token;
  if (tok === null) return;
  const project = store.get().selectedProject;
  const key = archiveKey(project);
  const start = store.get().archive;
  if (!start.lazy || start.loading || start.cursors[key] === null) return;
  const generation = connectionGeneration;
  const before = start.cursors[key] ?? null;
  store.set({ archive: { ...start, loading: true, error: undefined } });
  try {
    // A row an event removed or restored while the read was in flight is refused by
    // the adopt fence, so no re-read is needed (#6209).
    const fence = optimisticSessions.snapshotFence();
    const page = await fetchArchivedPage(tok, { project, before });
    if (token !== tok || connectionGeneration !== generation) return;
    optimisticSessions.adopt(page.sessions, fence);
    applySessions(optimisticSessions.project());
    const archive = store.get().archive;
    store.set({ archive: { ...archive, loading: false, cursors: { ...archive.cursors, [key]: page.next } } });
  } catch (e) {
    if (token !== tok || connectionGeneration !== generation) return;
    if (shouldForgetToken(e)) {
      disconnect(describeError(e), true);
      return;
    }
    store.set({ archive: { ...store.get().archive, loading: false, error: errorText(e) } });
  }
}

/** The rail's archive control: the next page, or the retry of a failed read. */
function loadMoreArchived(): void {
  void loadArchivedPage();
}

/** Loads the first archived page once the archived group is on screen. */
function maybeLoadArchive(state: AppState): void {
  if (state.phase !== "app" || !state.statusFilter.archived) return;
  if (archiveNeedsFirstPage(state.archive, state.selectedProject)) queueMicrotask(() => void loadArchivedPage());
}

/** Tab mutations also fetch full snapshots. Fold those through the same ledger
 * so their next event cannot restore the pre-tab roster or erase local feedback. */
interface AcceptedSessionSnapshot {
  sessions: SessionData[];
  authoritative: SessionData[];
  generation: number;
  operationLockTimeoutMs?: number;
  operationClockMs?: number;
  daemonBootId?: string;
  skippedRepos?: SkippedRepo[];
  archived?: ArchivedSummary;
}
async function fetchProjectedSnapshot(tok: string): Promise<AcceptedSessionSnapshot | null> {
  if (token !== tok) return null;
  try {
    let generation = 0;
    let authoritative: SessionData[] = [];
    let operationLockTimeoutMs: number | undefined;
    let operationClockMs: number | undefined;
    let daemonBootId: string | undefined;
    let skippedRepos: SkippedRepo[] | undefined;
    let archived: ArchivedSummary | undefined;
    let archiveEpoch = 0;
    const sessions = await optimisticSessions.refresh(async () => {
      // refresh may retry after an intervening event. Carry the issuance stamp
      // and raw rows from the accepted attempt together to the commit site.
      generation = pendingRestores.beginSnapshot();
      const snapshot = await fetchSnapshotWithArchiveWindow(tok);
      authoritative = snapshot.sessions;
      operationLockTimeoutMs = snapshot.operationLockTimeoutMs;
      operationClockMs = snapshot.operationClockMs;
      daemonBootId = snapshot.daemonBootId;
      skippedRepos = snapshot.skippedRepos;
      archived = snapshot.archived;
      archiveEpoch = snapshot.archiveEpoch;
      return authoritative;
    }, () => archived !== undefined);
    if (sessions !== null) clearArchiveDirty(archiveEpoch);
    return sessions === null ? null : {
      sessions, authoritative, generation, operationLockTimeoutMs, operationClockMs, daemonBootId, skippedRepos, archived,
    };
  } catch (error) {
    // The gesture cannot safely rebind without its post-mutation roster. Keep
    // ordinary background reconciliation alive after its bounded retries fail.
    requestResync();
    throw error;
  }
}

/** Re-fetches the authoritative Snapshot (debounced) and replaces the rail — the
 *  resync path for reconnects and partial archived/restored events. Failures are
 *  swallowed: the stream keeps running and a later event/reconnect retries. */
function requestResync(): void {
  if (resyncTimer !== null) {
    return;
  }
  // Allocate the generation when the request is scheduled, not after the debounce:
  // a newer scheduled resync must invalidate an older request that is already in
  // flight even before the newer request reaches fetchSnapshot.
  const requestGeneration = ++resyncRequestGeneration;
  resyncTimer = window.setTimeout(() => {
    resyncTimer = null;
    const tok = token;
    // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
    if (tok === null) {
      rejectResyncCompletions(new Error("Snapshot resync lost its connection"));
      return;
    }
    const eventGeneration = sessionEventGeneration;
    const mutationFence = optimisticSessions.snapshotFence();
    const restoreSnapshot = pendingRestores.beginSnapshot();
    void fetchSnapshotWithArchiveWindow(tok)
      .then((snapshot) => {
        const sessions = snapshot.sessions;
        // A stop/reconnect or a newer resync owns the result now.
        if (requestGeneration !== resyncRequestGeneration || token !== tok) {
          return;
        }
        // An event that crossed this request may be newer than the response. Do not
        // guess which reached the daemon first: preserve the event and ask for one
        // fresh authoritative projection. If the event itself already scheduled a
        // newer resync, the request-generation check above leaves that one alone.
        if (eventGeneration !== sessionEventGeneration) {
          requestResync();
          return;
        }
        if (!optimisticSessions.snapshot(sessions, mutationFence, snapshot.archived !== undefined)) {
          requestResync();
          return;
        }
        // Set before the commit, so a watcher woken by it (the delete-project
        // confirmation, #7201) already reads the projection as observed — and
        // only while the stream is open: a re-read that lands during a drop is
        // stale again by the time the stream reopens.
        sessionsSettled = store.get().live === "open";
        applySessions(optimisticSessions.project(), {
          kind: "snapshot", generation: restoreSnapshot,
          operationLockTimeoutMs: snapshot.operationLockTimeoutMs,
          operationClockMs: snapshot.operationClockMs,
          daemonBootId: snapshot.daemonBootId,
          skippedRepos: snapshot.skippedRepos,
          archived: snapshot.archived,
        }, sessions);
        clearArchiveDirty(snapshot.archiveEpoch);
        // A successful HTTP response is not necessarily authoritative: either fence
        // above can discard it and schedule a replacement. Stamp the stable app root
        // only after the winning response reaches the store, giving black-box clients
        // an application-level settlement signal instead of a network-timing guess
        // (#3081). stopStream clears it before a new stream owns the connection.
        root?.setAttribute("data-af-resync-settled", "");
        resolveResyncCompletions();
      })
      .catch((error) => {
        if (requestGeneration !== resyncRequestGeneration || token !== tok) return;
        if (shouldForgetToken(error)) disconnect(describeError(error), true);
        // Transport failures retain state; the events stream owns reconnection.
        rejectResyncCompletions(error);
      });
  }, 150);
}

function resolveResyncCompletions(): void {
  const completions = resyncCompletions;
  resyncCompletions = [];
  for (const completion of completions) completion.resolve();
}

function rejectResyncCompletions(error: unknown): void {
  const completions = resyncCompletions;
  resyncCompletions = [];
  for (const completion of completions) completion.reject(error);
}

function requestPendingRestoreResync(): Promise<void> {
  if (token === null || store.get().phase !== "app") {
    pendingRestoreResync = true;
    return Promise.resolve();
  }
  const completion = new Promise<void>((resolve, reject) => { resyncCompletions.push({ resolve, reject }); });
  requestResync();
  return completion;
}

// --- keyboard navigation ---------------------------------------------------

/** Whether an element is a native control that should keep its own keys (a button,
 *  link, or form field) — as opposed to the rail/body or the terminal, which the
 *  nav state machine drives. Used to avoid hijacking Enter on a focused + New /
 *  Disconnect / pane-action button, or typing into a modal input. */
function isNativeControl(el: HTMLElement | null): boolean {
  if (!el) {
    return false;
  }
  return (
    el.isContentEditable ||
    el.tagName === "BUTTON" ||
    el.tagName === "INPUT" ||
    el.tagName === "TEXTAREA" ||
    el.tagName === "SELECT" ||
    el.tagName === "A"
  );
}

function onKeydown(e: KeyboardEvent): void {
  if (tabShortcutRepeat.swallow(e)) {
    e.preventDefault();
    e.stopPropagation();
    return;
  }
  const state = store.get();
  if (state.phase !== "app") {
    return;
  }
  // Let native controls handle their own keys, EXCEPT the terminal (whose xterm helper
  // textarea lives in termHost and is driven by the nav state machine) and Escape (which
  // must still close a modal even from a focused field). Without this a focused + New /
  // Disconnect / pane-action button would have its Enter hijacked as an attach, and
  // modal typing would move the rail. The split view's per-pane close <button> is also a
  // native control inside termHost; only the xterm <textarea> must stay on the nav state
  // machine, so the gate keys on the textarea tag rather than on "anything in termHost".
  const target = e.target as HTMLElement | null;
  // A web tab's "Tell the agent" box (#8952) is a text field over the page, not
  // the terminal's textarea: every key it gets, Escape included, is its own.
  if (target?.closest?.(".af-tell")) {
    return;
  }
  // The Docs editor is contenteditable inside termHost, but it types text rather
  // than driving a PTY, so it keeps its keys like any other field.
  const inTerminal = target ? termHost.contains(target) && !target.isContentEditable : false;
  const isTerminalTextarea = inTerminal && target?.tagName === "TEXTAREA";
  if (!isTerminalTextarea && e.key !== "Escape" && isNativeControl(target)) {
    return;
  }
  // The mode is "terminal" only when a session is selected (so a pane exists to own
  // the keyboard) AND the sessions view is showing it; a killed selection or a switch
  // to the projects/tasks view (which hides the panes) must not leave the stored focus
  // stale, so we never honor terminal mode without a live, visible pane. The pure state
  // machine (nav.ts) decides the rest; index.ts only performs the effect.
  const selected = selectedSessionData();
  const actionableSelected = selected && isOpenableSession(selected) ? selected : null;
  const focus: KeyboardFocus =
    state.selectedId && actionableSelected && state.view === "sessions" ? state.focus : "rail";
  // The selected session's tab shape drives the nav-mode tab keys (1-9 / t / w).
  const action = decideKey(
    e.key,
    {
      focus,
      modalOpen: modal !== null,
      view: state.view,
      // j/k navigate only the VISIBLE rail: the ids in the order the rail shows them,
      // restricted to the selected project (redesign PR2) AND to the states the status
      // filter shows. Both restrictions are required — j/k must walk exactly the rows
      // on screen, or the selection lands on a row the user cannot see (the archive is
      // the whole point: hundreds of hidden rows would otherwise still be in the j/k
      // path, and holding j would appear to hang on nothing).
      // The tree's drawn rows (#8899): a row folded away is skipped too.
      orderedIds: railTree(state).map((t) => t.session)
        // Keyboard selection is a runtime-entry path: walk only rows carrying the
        // daemon's lifecycle capability, exactly like pointer-open. A kill-only
        // startup-unknown row remains visible/removable but cannot become a pane
        // target through j/k.
        .filter(isOpenableSession)
        .map((s) => s.id),
      selectedId: actionableSelected ? state.selectedId : null,
      tabCount: actionableSelected ? sessionTabs(actionableSelected).length : 1,
      activeTab: state.activeTab,
      newTabKinds: actionableSelected
        ? offeredNewTabKinds(actionableSelected)
        : [],
      // Closing is gated on the session being live, NOT on it being able to create
      // tabs: the daemon's CloseTab refuses only the agent tab. An archived session
      // is still excluded — the daemon does refuse that one (#1809).
      tabClosable: actionableSelected ? canCloseTabs(actionableSelected) : false,
    },
    { alt: e.altKey, ctrl: e.ctrlKey, altGraph: e.getModifierState("AltGraph"), shift: e.shiftKey, meta: e.metaKey },
  );
  if (action.kind === "none") {
    // Not ours — including Escape while a terminal is focused, which now FORWARDS to
    // the agent as its interrupt (#2517). Returning without preventDefault lets the
    // capture-phase event continue to xterm's textarea, so the ESC goes down the PTY
    // like every other key. (An open menu's own capture listener still stops Escape
    // and closes itself before xterm sees it — see ui.ts.)
    return;
  }
  // A handled key is ours: preventDefault AND stopPropagation so it never also
  // reaches xterm's textarea (capture phase). This is what keeps the ctrl+] detach
  // chord from leaking into the PTY; a plain "]" is not handled here, so it still
  // reaches the agent.
  e.preventDefault();
  e.stopPropagation();
  switch (action.kind) {
    case "closeModal":
      closeModal();
      break;
    case "openKeys":
      openKeysOverlay();
      break;
    case "select":
      moveSelection(action.id);
      break;
    case "attach":
      focusTerminal();
      break;
    case "toRail":
      focusRail();
      break;
    case "switchTab":
      if (shell) shell.switchTab(action.index);
      else switchTab(action.index);
      break;
    case "newTab":
      if (!e.repeat) {
        tabShortcutRepeat.arm(e.code);
        createSessionTab(action.tabKind);
      }
      break;
    case "closeTab":
      if (shell) shell.closeTab(store.get().activeTab);
      else closeSessionTab(store.get().activeTab);
      break;
    case "switchView":
      if (shell) shell.switchView(action.view);
      else switchView(action.view);
      break;
    case "cyclePane":
      splitView.cyclePane(action.delta);
      break;
    case "closePane":
      splitView.closeFocusedPane();
      break;
    case "fold": {
      const row = railTree(state).find((t) => t.session.id === state.selectedId);
      if (row && row.below > 0 && row.open !== action.open) setFold(row.session.id ?? "", action.open);
      break;
    }
  }
}

/** Turns a LOGIN-PROBE failure into a message that tells the operator what to fix —
 *  its "That token was rejected…/Couldn't reach the daemon…/Login failed:…" framing
 *  is specific to authenticating, so it has exactly one caller (the login view). A
 *  modal OPERATION that fails (create, delete, add-project, task edit, handoff) is
 *  not a login and must NOT wear that prefix — those handlers render errorText(e),
 *  the daemon's own message, exactly as surfaceTabError does. All branches here route
 *  the underlying value through errorText(), so a thrown non-Error (or an envelope
 *  error object) still renders as readable text rather than "[object Object]". */
function describeError(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.status === 401) {
      return "That token was rejected. Check `af token show` on the host and try again.";
    }
    if (e.status === 0) {
      return `Couldn't reach the daemon. Confirm the listener address, then retry. (${errorText(e)})`;
    }
    return `Login failed: ${errorText(e)}`;
  }
  return `Login failed: ${errorText(e)}`;
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", mount, { once: true });
} else {
  mount();
}
