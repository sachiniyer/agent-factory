// The REST layer of the web client (#1592 Phase 5). It is the browser analogue of
// the Go apiclient: one af<T>() helper that POSTs /v1/<Method>, attaches the
// bearer token, and unwraps the shared {data,error} envelope (apiproto/envelope.go)
// so every call site gets uniform error handling. The daemon API is the contract;
// this file must not fork it.
//
// Token handling is deliberately minimal and lives here so there is ONE place that
// knows the credential: it is kept in localStorage and attached as
// `Authorization: Bearer` on every request. The WS `?access_token=` fallback
// (browsers cannot set WS headers) is used by the /v1/events subscriber (events.ts)
// and the PTY stream.
//
// localStorage, not sessionStorage: the original design §1.2 posture was "don't
// persist a full-access credential to disk", which cost a paste of `af token show`
// on every new tab and every browser restart — the token survived only a reload of
// the same tab. For a self-hosted tool that is a login wall in front of your own
// machine, so the credential now persists like the other durable choices (theme,
// filter, project). The tradeoff is honest and bounded: a bearer in localStorage is
// readable by same-origin JS, so an XSS in the SPA can exfiltrate it. Nothing else
// weakens — the token still rides the Authorization header, never a cookie the
// browser would attach automatically (no CSRF surface), and the webtab frame still
// cannot read it (api.ts §probeWebTab, the opaque-origin sandbox).
//
// Forgetting it is a first-class path: Disconnect clears it, and so does a 401 from
// a stored token (see shouldForgetToken) — a rotated token re-prompts once instead
// of wedging the app.

import { type BackendCatalog, hostFromChoiceValue } from "./backends.js";
import type { ProgramCatalog } from "./programs.js";
import type {
  OnCompleteOption,
  AccountLoginResponse,
  AccountsResponse,
  CheckHostResponse,
  ConfigResponse,
  ConfigSetResponse,
  DaemonHealth,
  ExplainConfigResponse,
  HostsEdit,
  QuotaReportResponse,
  RegisterAccountResponse,
  ProjectExpectation,
  SessionData,
  SkippedRepo,
  SnapshotResponse,
  SnapshotCursor,
  TaskData,
  TaskMutationRef,
  TasksResponse,
  TaskUpdate,
} from "./types.js";

const TOKEN_KEY = "af.token";

/** Reads the stored bearer token, or null if none is stored. Never throws: blocked
 *  storage (private mode / a hardened profile) reads as "nothing stored", which
 *  lands on the paste-token login rather than a broken boot. */
export function loadToken(): string | null {
  try {
    const raw = localStorage.getItem(TOKEN_KEY);
    return raw === null || raw === "" ? null : raw;
  } catch {
    return null;
  }
}

/** Persists the bearer token so the next visit — new tab, reload, browser restart —
 *  resumes it without a paste. Best-effort: a blocked store still leaves the running
 *  app connected, it just cannot resume later. The empty-token sentinel (a client the
 *  daemon needs no credential from, #1696) is never stored — see connect(). */
export function storeToken(token: string): void {
  if (token === "") {
    return;
  }
  try {
    localStorage.setItem(TOKEN_KEY, token);
  } catch {
    // no-op: persistence is best-effort
  }
}

/** Forgets the stored token (Disconnect, or a stored token the daemon rejected).
 *  Clears the legacy sessionStorage copy too, so a token written by a pre-persistence
 *  build cannot outlive an explicit logout in the tab that stored it. */
export function clearToken(): void {
  try {
    localStorage.removeItem(TOKEN_KEY);
  } catch {
    // no-op
  }
  try {
    sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // no-op
  }
}

/**
 * Whether a failed connect attempt means the credential itself is bad, and so the
 * stored copy must be forgotten. ONLY an auth rejection counts: 401 (a missing or
 * invalid bearer) and 403 (a bearer the daemon refuses).
 *
 * The distinction is what makes persistence usable. A transport failure (status 0 —
 * daemon down, wrong host, laptop asleep) says nothing about the token, and clearing
 * on it would delete a good credential every time the daemon restarted while a tab
 * was open — re-creating the exact re-paste-every-time complaint this persistence
 * exists to fix. Same for a 5xx. Those surface an error and keep the token, so the
 * next load resumes silently once the daemon is back.
 */
export function shouldForgetToken(e: unknown): boolean {
  return e instanceof ApiError && (e.status === 401 || e.status === 403);
}

/**
 * The `error` member of the shared envelope. It is an OBJECT, not a string:
 * apiproto.Failure() marshals `EnvelopeError{Message, Code}`, so the wire shape
 * is `{"error":{"message":"...","code":"..."}}` when a machine-readable
 * outcome exists. Getting this wrong is what rendered
 * "[object Object]" at every error site — a bare `${env.error}` stringifies the
 * object. Mirrors apiclient/client.go, which reads env.Error.Message.
 */
interface EnvelopeError {
  daemon_rejected?: boolean;
  message: string;
  code?: string;
}

/** The shared REST envelope every /v1/ route returns (apiproto/envelope.go). */
interface Envelope<T> {
  data: T | null;
  error: EnvelopeError | null;
}

/**
 * Extracts a human-readable string from ANY thrown value — the single funnel every
 * error path uses, so no site can reintroduce the "[object Object]" class of bug by
 * interpolating a non-string into text.
 *
 * The cases, in order: a real Error (the common path, incl. ApiError) yields its
 * message; a bare string is itself; an envelope-shaped `{message}` — or anything
 * else carrying a string `message` — yields that; everything else falls back to a
 * JSON rendering, and only then to String(). Never returns "[object Object]" or
 * "undefined" for a value that carries a message.
 */
export function errorText(e: unknown, fallback = "unknown error"): string {
  if (e instanceof Error) {
    // Handled entirely here: an Error with an empty message must reach the
    // fallback, never String(err) — that renders the bare class name ("Error"),
    // which tells the operator no more than "[object Object]" did.
    return e.message !== "" ? e.message : fallback;
  }
  if (typeof e === "string") {
    return e !== "" ? e : fallback;
  }
  if (e !== null && typeof e === "object") {
    const msg = (e as { message?: unknown }).message;
    if (typeof msg === "string" && msg !== "") {
      return msg;
    }
    // A non-Error object with no usable message: JSON beats "[object Object]",
    // which tells the operator nothing at all.
    try {
      const json = JSON.stringify(e);
      if (json !== undefined && json !== "{}") {
        return json;
      }
    } catch {
      // Circular or otherwise unserializable — fall through to the fallback.
    }
  }
  if (e === null || e === undefined) {
    return fallback;
  }
  const s = String(e);
  return s !== "" && s !== "[object Object]" ? s : fallback;
}

/**
 * Renders an envelope's error member as a string, falling back to the bare status
 * line when the daemon sent no usable message.
 *
 * Deliberately liberal: the declared type is the daemon's real contract, but a JSON
 * body is untyped at runtime and could come from an older daemon or a proxy's error
 * page, so this routes through errorText() and accepts a bare string too. Being
 * strict here would buy nothing and would re-introduce an unreadable error surface
 * the moment the wire drifted.
 */
function envelopeErrorText(err: EnvelopeError | null | undefined, statusLine: string): string {
  if (err === null || err === undefined) {
    return statusLine;
  }
  return errorText(err, statusLine);
}

function envelopeErrorCode(err: unknown): string {
  if (err === null || typeof err !== "object") {
    return "";
  }
  const code = (err as { code?: unknown }).code;
  return typeof code === "string" ? code : "";
}

function isDaemonRejection(err: EnvelopeError | null | undefined, status: number): boolean {
  return err?.daemon_rejected === true && status !== 502 && status !== 504 &&
    envelopeErrorCode(err) !== MUTATION_COMMITTED_ERROR_CODE;
}

export const MUTATION_COMMITTED_ERROR_CODE = "mutation_committed";

/** apiproto.ErrorCodeProjectRebound: a rebind carrying expected_root was refused
 *  because another rebind moved the project first (#4822). Nothing was written. */
export const PROJECT_REBOUND_ERROR_CODE = "project_rebound";

/**
 * A failed API call. `status` is the HTTP status (0 for a network/transport
 * failure), while `code` preserves an optional machine-readable daemon outcome.
 */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  /** A positively marked daemon refusal, excluding committed outcomes. */
  readonly daemonRejected: boolean;
  constructor(status: number, message: string, code = "", daemonRejected = false) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.daemonRejected = daemonRejected;
  }
}

export function isMutationCommittedError(e: unknown): e is ApiError {
  return e instanceof ApiError && e.code === MUTATION_COMMITTED_ERROR_CODE &&
    e.status !== 502 && e.status !== 504;
}

/** The daemon refused a rebind because the project is no longer bound to the
 *  root the caller expected — a definitive refusal, never an unknown outcome. */
export function isProjectReboundError(e: unknown): e is ApiError {
  return e instanceof ApiError && e.daemonRejected && e.code === PROJECT_REBOUND_ERROR_CODE;
}

/** Only a definitive daemon refusal permits an immediate mutation retry. */
export function isMutationOutcomeUncertain(e: unknown): boolean {
  return isMutationCommittedError(e) || !(e instanceof ApiError) || !e.daemonRejected;
}

/**
 * Marks every request as coming from an af client, which switches the daemon to its
 * tolerant request decoder (agentproto.ClientVersionHeader). The daemon reads only the
 * header's PRESENCE, so the value is a constant: a per-build hash here was one
 * committed line that every pair of open web PRs conflicted on (#4116).
 */
const CLIENT_VERSION_HEADER = "X-AF-Client-Version";
const CLIENT_VERSION = "web";

/**
 * POSTs /v1/<method> with the given JSON body and bearer token, then unwraps the
 * {data,error} envelope. Throws ApiError on a non-2xx status, on an envelope with
 * a non-null error, or on a transport failure — mirroring apiclient.call so the
 * whole client shares one error path.
 *
 * Identifies every request as machine-generated by an af client via
 * {@link CLIENT_VERSION_HEADER}, the SAME discriminator apiclient.call sets
 * (apiclient/client.go). The daemon decodes a header-less body with
 * DisallowUnknownFields (daemon/httpserver.go decodeHTTPRequest), so without this
 * header the browser lands in the strict path reserved for hand-authored curl — and a
 * field a newer SPA sends that an older daemon's request struct does not declare
 * (e.g. `lazy_archive`, `statuses`, `ids` on Snapshot) is a hard
 * `unknown field "<name>"` 400, not an ignored additive extra. Sending the header is
 * what opts the browser into the #1029 additive-envelope graceful-degradation contract
 * the rest of this file's comments already presuppose.
 */
export async function af<T>(method: string, body: unknown, token: string, signal?: AbortSignal): Promise<T> {
  // An empty token is the "this client needs none" sentinel (loopback, or
  // require_token=false, #1696): send no Authorization header at all rather than a
  // bogus "Bearer " — the daemon exempts the peer, so the header is simply absent.
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    [CLIENT_VERSION_HEADER]: CLIENT_VERSION,
  };
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  let resp: Response;
  try {
    resp = await fetch(`/v1/${method}`, {
      method: "POST",
      headers,
      body: JSON.stringify(body ?? {}),
      signal: signal ?? null,
    });
  } catch (e) {
    // A TypeError from fetch is a transport failure (daemon down, wrong host).
    // Surface it as status 0 with an actionable message.
    throw new ApiError(0, `cannot reach the daemon: ${errorText(e)}`);
  }

  // Parse the envelope regardless of status so a structured error message wins
  // over the bare status line when the daemon sent one.
  let env: Envelope<T> | null = null;
  try {
    env = (await resp.json()) as Envelope<T>;
  } catch {
    // Non-JSON body (unlikely from /v1/): fall through to the status-based error.
  }

  const statusLine = `${resp.status} ${resp.statusText}`.trim();
  if (!resp.ok) {
    // A proxy can return its own JSON error after forwarding the mutation.
    // Require the daemon's explicit refusal marker, not merely an error shape.
    const daemonRejected = isDaemonRejection(env?.error, resp.status);
    throw new ApiError(resp.status, envelopeErrorText(env?.error, statusLine), envelopeErrorCode(env?.error), daemonRejected);
  }
  if (env && env.error != null) {
    throw new ApiError(resp.status, envelopeErrorText(env.error, statusLine), envelopeErrorCode(env.error), isDaemonRejection(env.error, resp.status));
  }
  return env?.data as T;
}

/**
 * Fetches the authoritative session projection for all repos (design §2.1). This
 * is the read side of the single-writer model (#960): the daemon owns the state
 * and the web mirrors this Snapshot exactly like the TUI does, seeding the rail on
 * login and re-seeding it after an events-stream reconnect. Returns the instances
 * (never null — an empty daemon yields []) and the daemon's startup-skipped repo
 * set (omitted/empty when nothing was dropped); throws ApiError on transport/auth
 * failure so callers share one error path.
 *
 * `skippedRepos` is the incompleteness channel the daemon fills when it dropped a
 * repo's instances.json at startup (#4742). The rail surfaces it as a persistent
 * notice rather than presenting the truncated `instances` as complete — the same
 * contract the CLI's list/get/whoami honor by refusing or caveating. Empty in the
 * healthy steady state, so a clean daemon renders no notice.
 */
export interface SessionSnapshot {
  sessions: SessionData[];
  /** The archived sessions the response leaves out (#6178). Absent when the daemon
   *  predates the lazy-archive request shape: `sessions` is then the whole list,
   *  archived rows included, exactly as before. That fallback relies on the daemon's
   *  tolerant decoder — af() sends X-AF-Client-Version, so an older daemon ignores the
   *  additive `lazy_archive` field rather than 400ing on it. */
  archived?: ArchivedSummary;
  operationLockTimeoutMs?: number;
  operationClockMs?: number;
  daemonBootId?: string;
  /** Repos the daemon dropped at startup (daemon SnapshotResponse.skipped_repos),
   *  so the rail can name them rather than silently hiding their sessions. Empty
   *  when no repo was skipped. */
  skippedRepos?: SkippedRepo[];
}

/** How many archived sessions the daemon holds, in total and per project root. */
export interface ArchivedSummary {
  total: number;
  byProject: Record<string, number>;
}

/** Page size for the archived view. */
export const ARCHIVED_PAGE_SIZE = 50;

export async function fetchSessionSnapshot(token: string): Promise<SessionSnapshot> {
  // The first screen needs the live rows; the archive is most of a long-lived
  // daemon's rows and loads on demand (fetchArchivedPage). `lazy_archive` is an
  // additive field, so a daemon that predates it ignores it and answers with every
  // row and no archived_total — but ONLY because af() sends X-AF-Client-Version,
  // which routes the body through the daemon's tolerant decoder. A header-less
  // (strict) daemon would instead reject the request with
  // `unknown field "lazy_archive"` (#1273), so the additive contract this relies on
  // is exactly the contract the header buys.
  const resp = await af<SnapshotResponse>("Snapshot", { repo_id: "", lazy_archive: true }, token);
  return {
    sessions: resp.instances ?? [],
    archived: resp.archived_total === undefined ? undefined
      : { total: resp.archived_total, byProject: resp.archived_by_project ?? {} },
    operationLockTimeoutMs: resp.operation_lock_timeout_ms,
    operationClockMs: resp.operation_clock_ms,
    daemonBootId: resp.boot_id,
    skippedRepos: resp.skipped_repos,
  };
}

/** One page of a project's archived sessions, newest first. `next` is the cursor of
 *  the following page, or null when this was the last. */
export interface ArchivedPage {
  sessions: SessionData[];
  next: SnapshotCursor | null;
}

export async function fetchArchivedPage(
  token: string,
  opts: { project: string | null; before: SnapshotCursor | null; limit?: number },
): Promise<ArchivedPage> {
  const resp = await af<SnapshotResponse>("Snapshot", {
    repo_id: "",
    statuses: ["archived"],
    newest_first: true,
    limit: opts.limit ?? ARCHIVED_PAGE_SIZE,
    ...(opts.project ? { project_path: opts.project } : {}),
    ...(opts.before ? { before: opts.before } : {}),
  }, token);
  return { sessions: resp.instances ?? [], next: resp.next_before ?? null };
}

/** The rows with these stable ids, whatever their state: how a deep link to an
 *  archived session, and the refresh of the already-loaded archive window, read
 *  rows the live-only startup snapshot left out. */
export async function fetchSessionsById(token: string, ids: string[]): Promise<SessionData[]> {
  if (ids.length === 0) return [];
  const resp = await af<SnapshotResponse>("Snapshot", { repo_id: "", ids }, token);
  return resp.instances ?? [];
}

export async function fetchSnapshot(token: string): Promise<SessionData[]> {
  return (await fetchSessionSnapshot(token)).sessions;
}

/**
 * Validates a token by probing an authed endpoint with it. Snapshot is the auth
 * check (design §1.2): a 200 means the token is accepted; a 401 means it is not.
 * Returns the snapshot's instances on success so the caller can seed the rail in
 * the same round-trip as the login probe; throws ApiError otherwise.
 */
export function probeToken(token: string): Promise<SessionData[]> {
  return fetchSnapshot(token);
}

/**
 * Asks the daemon whether THIS client must present a bearer token, via the
 * unauthenticated `/v1/auth-info` probe (#1696). The daemon answers from the
 * transport peer address and its policy: false when it exempts this client —
 * a loopback browser, or a network client under require_token=false — so the SPA
 * can skip the paste-token login and connect with no credential; true otherwise.
 *
 * Fails SAFE: a body missing the flag is treated as "token required", so a probe
 * the daemon didn't answer as expected never silently drops the login. Throws
 * ApiError on a transport failure so the caller can fall back to the token form.
 */
export async function probeAuthRequired(): Promise<boolean> {
  let resp: Response;
  try {
    resp = await fetch("/v1/auth-info", { method: "GET" });
  } catch (e) {
    throw new ApiError(0, `cannot reach the daemon: ${errorText(e)}`);
  }
  let env: Envelope<{ auth_required?: boolean }> | null = null;
  try {
    env = (await resp.json()) as Envelope<{ auth_required?: boolean }>;
  } catch {
    // Non-JSON body: fall through to the status check / safe default below.
  }
  if (!resp.ok) {
    throw new ApiError(resp.status, envelopeErrorText(env?.error, `${resp.status} ${resp.statusText}`.trim()));
  }
  return env?.data?.auth_required !== false;
}

// --- lifecycle mutations (#1592 Phase 5 PR5) ------------------------------
//
// The write side of the web client: the create/send-prompt/kill/archive verbs the
// modals drive, each a thin POST to the daemon RPC the TUI/CLI already speak. They
// send title-scoped requests with an EMPTY repo_id — the all-repo lookup the CLI
// uses (`af sessions kill <title>`) — because the web is an all-repos client (like
// the daemon Snapshot) and the InstanceData projection carries no repo id. The
// daemon is the single writer; the resulting create/kill/archive event flows back
// over /v1/events and updates the rail live, so these calls never touch local
// state themselves.

/** The new-session form's inputs (a subset of daemon.CreateSessionRequest). */
export interface CreateSessionInput {
  /** The desired title; sent as `title_base` so the daemon auto-suffixes a
   *  collision (the TUI's friendly behavior) and returns the resolved title. */
  title: string;
  /** The picked project's repo root (InstanceData.worktree.repo_path). */
  repoPath: string;
  /** The agent program (claude/codex/…); empty resolves the repo default. */
  program: string;
  /** An optional initial prompt fed to the new agent. */
  prompt: string;
  /** The runtime to create the session on (#1933) — a name from ListBackends,
   *  mirroring `af sessions create --backend`. Empty means the user did not
   *  choose, and createSession then sends NO backend so the repo's own config
   *  decides. */
  backend?: string;
  /** The credential account the session's agent runs as (#3844) — a name from
   *  ListAccounts, mirroring `af sessions create --account`. Empty means the user
   *  did not choose, and createSession then sends NO account so the session runs
   *  on the ambient identity. It is a directory name, never credential material. */
  account?: string;
  /** Create the session in the project's own checkout, at its current branch,
   *  instead of a new worktree and branch (#8449) — `af sessions create --here`.
   *  Absent or false is a new worktree, so createSession sends `in_place` only
   *  when it is true. */
  inPlace?: boolean;
}

/** Lists the runtimes a session in this repo can be created on, whether the repo's
 *  config supports each, and the backend an unspecified create defaults to
 *  (#1933). The daemon owns the enum; the web renders whatever it returns and
 *  hard-codes no backend names of its own. */
export async function listBackends(repoPath: string, token: string): Promise<BackendCatalog> {
  return af<BackendCatalog>("ListBackends", { repo_path: repoPath }, token);
}

/** Lists the agent programs a session may be created with, and the program an
 *  unspecified create defaults to for this repo (#1970). The daemon owns the enum;
 *  the web renders whatever it returns and hard-codes no agent names of its own.
 *
 *  `repoPath` may be empty, unlike listBackends: the agent enum is global, so a
 *  caller with no project picked yet still gets the list — only the default needs
 *  a repo. */
export async function listPrograms(repoPath: string, token: string): Promise<ProgramCatalog> {
  return af<ProgramCatalog>("ListPrograms", { repo_path: repoPath }, token);
}

/** Asks the daemon for a random, readable "adjective-noun" session name not used
 *  by any live session (#2470), for the create form's autocreate placeholder. The
 *  wordlist is Go-only (the #1970 "serve the list, don't duplicate it" ruling), so
 *  the web never generates names itself — it shows this and, on an empty submit,
 *  sends it back as the title. Returns "" if the daemon has no suggestion. */
export async function suggestSessionName(token: string): Promise<string> {
  const resp = await af<{ name: string }>("SuggestSessionName", {}, token);
  return resp?.name ?? "";
}

/** Creates a session and returns the daemon's authoritative projection of it (the
 *  resolved title + stable id). The created row also arrives via /v1/events. */
export async function createSession(input: CreateSessionInput, token: string): Promise<SessionData> {
  // validate_first: the daemon runs the create's host checks before anything is
  // created, as it does for a remote af sessions create. An agent that is not
  // installed is refused with the reason, and the form reopens to pick another
  // (#6404).
  const body: Record<string, unknown> = {
    title_base: input.title,
    repo_path: input.repoPath,
    program: input.program,
    prompt: input.prompt,
    validate_first: true,
  };
  // `backend` is sent ONLY when the user picked one. Sending "local" for an
  // unspecified choice would look equivalent and is not: an explicit backend wins
  // over the repo's `backend` config key, so it would silently override the repo
  // default that `af sessions create` (with no --backend) honours. Absent is the
  // only way to mean "let the repo decide" (#1933).
  const backend = (input.backend ?? "").trim();
  const host = hostFromChoiceValue(backend);
  if (host !== "") {
    // A listed-host row of the same <select> (#5571 W6.3): the pick is `host`, and
    // NO backend is sent — a host IS the ssh placement, and the daemon refuses a
    // host paired with any other backend.
    body.host = host;
  } else if (backend !== "") {
    body.backend = backend;
  }
  // `account` is sent ONLY when the user picked one, for the same reason: absent is
  // the only way to mean "the ambient identity", and an account name sent on every
  // create would pin every session to whichever identity the form happened to
  // resolve (#3844).
  const account = (input.account ?? "").trim();
  if (account !== "") {
    body.account = account;
  }
  // `in_place` only when asked for (#8449), so an untouched form's body is
  // byte-identical to every create before the option existed. The daemon owns
  // its refusals (an off-box backend, a branch another live session holds) and
  // their words reach the user verbatim through the create's error path.
  if (input.inPlace === true) {
    body.in_place = true;
  }
  const resp = await af<{ instance: SessionData; warning?: string }>("CreateSession", body, token);
  if (resp.warning) {
    // A committed-but-failed create: the daemon retained and durably recorded
    // the session/workspace (#3233). Surface it through the shared
    // mutation-committed path — the caller resyncs (rendering the retained
    // row) and shows the daemon's unmodified explanation — instead of
    // selecting the retained tombstone as though it were a fresh session.
    throw new ApiError(200, resp.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
  return resp.instance;
}

// The lifecycle mutations send the session's stable `id` as the primary lookup
// key alongside the (display) title, with an empty repo_id. The daemon resolves
// the target by id FIRST, so a duplicate title across repos can never make the
// web kill/archive the wrong session — the write-path analogue of the
// id-keyed read/stream paths (#1592 Phase 5 PR5). The title is still sent so the
// daemon's lifecycle event and any title-only fallback stay correct.

/** Takes the daemon's status-poll pause lease for a session, and renews it by
 *  being called again — the same lease an attached TUI holds
 *  (app/home_attach.go runStatusPollPauseHeartbeat).
 *
 *  The web takes it while the user has a partially typed line (#3024), because
 *  `deferWhileAttached` (daemon/delivery.go) holds automated deliveries for
 *  exactly the sessions whose lease is held. Sharing the lease is what shares the
 *  rule: the hold policy, the "not dropped, re-queued" handling and the bound all
 *  stay in the daemon, with no second copy here to drift from it.
 *
 *  There is deliberately no duration parameter — the daemon applies its own fixed
 *  statusPollLease so a misbehaving client cannot silence a session indefinitely.
 *
 *  Addressed by id alone: the lease is keyed by stable identity so a same-title
 *  successor never inherits an old attach's lease (#2358), and the title/repo
 *  fields are the legacy fallback for id-less rows the web never has.
 *
 *  Best-effort by contract, like the TUI's: callers ignore failures, and a lapsed
 *  lease means deliveries land as they did before #3024. */
export async function pauseStatusPoll(id: string, token: string): Promise<void> {
  await af("PauseStatusPoll", { id, title: "", repo_id: "" }, token);
}

/** Kills a session (mirrors `af sessions kill`). The session.killed event removes
 *  its row from the rail live. A committed-but-unfinished kill (the daemon
 *  durably recorded the kill but retained the row for its teardown retry)
 *  answers ok with a warning; surface it as the shared mutation-committed
 *  outcome so the caller resyncs instead of treating the row as untouched. */
export async function killSession(id: string, title: string, token: string): Promise<void> {
  const result = await af<{ warning?: string }>("KillSession", { id, title, repo_id: "" }, token);
  if (result.warning) {
    throw new ApiError(200, result.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
}

/** Reads, at confirm time, the branch a delete would leave in the repo: the HEAD
 *  of the session's worktree, not its recorded branch (#6233). A failed read is
 *  reported as unreadable rather than guessed. */
export async function fetchKeptBranch(id: string, title: string, token: string): Promise<{ name?: string; unreadable?: boolean }> {
  try {
    const r = await af<{ kept_branch?: { name?: string; unreadable?: boolean } }>("WorkspaceFacts", { id, title, repo_id: "" }, token);
    return r.kept_branch ?? {};
  } catch {
    return { unreadable: true };
  }
}

/** Clears a session's attention request (`af sessions attention --clear`), but
 *  only while it is still the request set at `setAt`. */
export async function clearAttention(id: string, setAt: string, token: string): Promise<void> {
  await af<unknown>("SetAttention", { id, clear: true, set_at: setAt }, token);
}

/** Archives a session (mirrors `af sessions archive`) — non-destructive, keeps it
 *  restorable. The session.archived event triggers a rail resync. */

export async function archiveSession(id: string, title: string, token: string): Promise<void> {
  const result = await af<{ warning?: string }>("ArchiveSession", { id, title, repo_id: "" }, token);
  if (result.warning) {
    throw new ApiError(200, result.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
}

/** Restores an archived, Lost, or Dead session (mirrors `af sessions restore`) —
 *  the reverse of archive: the daemon moves the worktree back next to the repo and
 *  re-spawns the agent (#1932). Like archive/kill, it sends the rail row's
 *  stable id as the primary key. A confirmation can outlive its row, and title
 *  reuse must not redirect the retained restore to a replacement session.
 *  repo_id stays empty because the web is an all-project client; the daemon's
 *  id-first resolver supplies the canonical repo and title. The
 *  session.restored event triggers a rail resync. */
export async function restoreSession(
  id: string,
  title: string,
  token: string,
  expectedDaemonBootId?: string,
): Promise<void> {
  const result = await af<{ warning?: string }>("RestoreSession", {
    id, title, repo_id: "", expected_daemon_boot_id: expectedDaemonBootId,
  }, token);
  if (result.warning) {
    throw new ApiError(200, result.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
}

/** Resumes a session blocked at a usage-limit wall (#1934) — the web half of the
 *  TUI's `c` key. The daemon re-spawns the agent if its tmux session exited while
 *  blocked, re-delivers the pending prompt, and clears the LimitReached liveness;
 *  the resulting session.updated event drops the ◆ badge from the rail.
 *
 *  Sends `id` like kill/archive, NOT title-only like restore: the request struct
 *  gained an `id` field in #1934 precisely so this could. It matters more here
 *  than almost anywhere — the verb re-delivers a PROMPT into a pane, so resolving
 *  a duplicate title across repos to the wrong session would type someone's
 *  instruction into an unrelated agent.
 *
 *  The daemon refuses a session that is not actually limit-blocked, so a stale
 *  click (the limit cleared itself between render and click) surfaces as an error
 *  rather than an unwanted prompt. */
export interface ResumeFromLimitResult {
  ok: boolean;
  reason?: string;
  warning?: string;
  code?: string;
}

export async function resumeFromLimit(id: string, title: string, token: string): Promise<string | null> {
  const result = await af<ResumeFromLimitResult>("ResumeFromLimit", { id, title, repo_id: "" }, token);
  // A committed-but-not-performed resume (daemon/limit.go's respawn-fail-after-
  // rebuild path) returns ok:false alongside the committed warning: the rebuild
  // mutated durable workspace state even though the resume did not complete. The
  // ok:false branch below would otherwise swallow that warning and surface the
  // generic "another operation owns its retry" reason, hiding an unsafe-to-repeat
  // committed mutation. Check the committed warning first, the way the daemon's
  // other committed outcomes already do (#3236).
  if (result.warning) {
    throw new ApiError(200, result.warning, result.code || MUTATION_COMMITTED_ERROR_CODE);
  }
  if (!result.ok) {
    throw new Error(result.reason || "resume was not performed");
  }
  // A committed-but-not-a-resume outcome — the daemon queued a pending
  // handoff mission into the scheduled limit retry — answers ok:true with a
  // reason naming it; pass it up so the caller can surface the note instead
  // of implying the agent restarted (#6928 review MED).
  return result.reason ?? null;
}

export interface ConfirmHandoffDeliveryResult {
  ok: boolean;
  reason?: string;
  warning?: string;
  code?: string;
}

const CONFIRM_HANDOFF_UNSUPPORTED =
  "daemon does not serve ConfirmHandoffDelivery (likely an older daemon — upgrade it); the pending mission was left untouched";

/** Retires a pending handoff mission on the operator's attestation that it
 *  already landed (#4429) — the web's "Mark delivered" button, the no-resend
 *  half of the TUI's `c` resolve picker. The daemon probes the runtime, settles
 *  the replacement fence, lifts startup-unknown, and clears the obligation in
 *  one commit; the resulting session.updated event repaints the rail.
 *
 *  Sends `id` like resumeFromLimit — this verb marks a durable obligation
 *  delivered, so a misroute would retire the wrong session's mission. A daemon
 *  predating the route cannot serve it: the 404 becomes an upgrade message, NOT
 *  a fallback resend — a resend is the double-delivery this verb prevents. */
export async function confirmHandoffDelivery(id: string, title: string, token: string): Promise<void> {
  let result: ConfirmHandoffDeliveryResult;
  try {
    result = await af<ConfirmHandoffDeliveryResult>("ConfirmHandoffDelivery", { id, title, repo_id: "" }, token);
  } catch (e) {
    if (e instanceof ApiError && e.status === 404 && e.daemonRejected) {
      throw new ApiError(404, CONFIRM_HANDOFF_UNSUPPORTED, e.code, true);
    }
    throw e;
  }
  if (!result.ok) {
    throw new Error(result.reason || "delivery was not confirmed");
  }
  if (result.warning) {
    throw new ApiError(200, result.warning, result.code || MUTATION_COMMITTED_ERROR_CODE);
  }
}

/** The daemon's HandoffSession response (daemon.HandoffSessionResponse): the
 *  outgoing and incoming agents and optional account identities, echoed so the
 *  UI can report the committed swap without re-reading the snapshot. */
export interface HandoffResult {
  from: string;
  to: string;
  from_account?: string;
  to_account?: string;
  head_sha?: string;
  warning?: string;
  code?: string;
}

const ACCOUNT_AWARE_HANDOFF_METHOD = "HandoffSessionV2";
const ACCOUNT_AWARE_HANDOFF_UNSUPPORTED =
  "daemon does not serve the version-bound account-aware handoff endpoint (likely an older daemon — upgrade it); the handoff was not sent";

/** Continues a session under another agent or account, in place (#2013) — the
 *  web half of the TUI's `F`. The daemon keeps the worktree and branch and
 *  delivers a mission brief to the incoming identity; the resulting
 *  session.updated event repaints the rail. `to` is optional when an account
 *  changes under the current agent.
 *
 *  Sends `id` like kill/archive/resumeFromLimit, NOT title-only: a handoff STOPS a
 *  live agent and starts another, so resolving a duplicate title across repos to
 *  the wrong session would tear down an unrelated agent. `brief` is deliberately
 *  not sent — the mission defaults to the session's stored prompt, and inline
 *  override is `af sessions handoff --brief`'s surface (see docs/dev/surface-parity.md,
 *  field_coverage HandoffSession.brief).
 *
 *  A failed handoff (not found, busy, unsupported backend, same agent) comes back
 *  as an envelope error and throws ApiError, so callers share one error path. */
export async function handoffSession(id: string, title: string, to: string, token: string, account = ""): Promise<HandoffResult> {
  let result: HandoffResult;
  try {
    // The route itself is the capability check. An older daemon cannot serve it,
    // so it returns 404 before its legacy target-only mutation can run.
    result = await af<HandoffResult>(ACCOUNT_AWARE_HANDOFF_METHOD, { id, title, repo_id: "", to, account }, token);
  } catch (e) {
    if (e instanceof ApiError && e.status === 404 && e.daemonRejected) {
      throw new ApiError(404, ACCOUNT_AWARE_HANDOFF_UNSUPPORTED, e.code, true);
    }
    throw e;
  }
  const requestedAccount = account.trim();
  // A response that names no swap (`to` empty) is the daemon asserting nothing:
  // the off-box indeterminate arm, whose host state is unknown, answers so with
  // its own committed warning. The missing account echo is not an older daemon
  // there, and saying so would contradict that warning (#8768).
  if (requestedAccount && result.to && result.to_account !== requestedAccount) {
    const mismatch = `daemon did not honor the requested account ${JSON.stringify(requestedAccount)} (likely an older daemon — upgrade it); the runtime was already restarted, but the resulting credential identity is unknown because the source account label may have carried across agent namespaces`;
    throw new ApiError(200, result.warning ? `${result.warning}\n${mismatch}` : mismatch, MUTATION_COMMITTED_ERROR_CODE);
  }
  if (result.warning) {
    throw new ApiError(200, result.warning, result.code || MUTATION_COMMITTED_ERROR_CODE);
  }
  return result;
}

/** The daemon's CheckSessionMove answer (#8656): every reason the move would be
 *  refused — text for people, not codes — and a move back's ignored files. */
export interface CheckSessionMoveResult {
  ok: boolean;
  refusals: string[];
  ignored: string[];
}

const BACKEND_MOVE_UNSUPPORTED =
  "Daemon does not serve moving a session between backends (likely an older daemon — upgrade it); nothing was changed";

/** A route an older daemon does not serve, said as such: nothing ran. */
function moveRouteMissing(e: unknown): unknown {
  return e instanceof ApiError && e.status === 404 && e.daemonRejected
    ? new ApiError(404, BACKEND_MOVE_UNSUPPORTED, e.code, true)
    : e;
}

/** Asks whether a session can move to `backend` now, moving nothing (#8656). */
export async function checkSessionMove(id: string, title: string, backend: string, token: string): Promise<CheckSessionMoveResult> {
  try {
    return await af<CheckSessionMoveResult>("CheckSessionMove", { id, title, repo_id: "", backend }, token);
  } catch (e) {
    throw moveRouteMissing(e);
  }
}

/** A backend move's reply (#8656): where the session runs now. */
export interface MoveResult extends HandoffResult {
  workspace?: string;
  conversation?: { carried?: boolean; carry_failure?: string };
}

/** A move that committed but is held (#8656): the daemon answered with a
 *  warning and no workspace, as the TUI tells it apart (handleMoveDone). The
 *  session runs nowhere until its sandbox is confirmed gone; the daemon keeps
 *  retrying the teardown. Committed, so the row resyncs, but never a success. */
export class MoveHeldError extends ApiError {
  constructor(title: string, warning: string) {
    super(200, `The move of ${title} is held: no agent runs until its sandbox is confirmed gone; af keeps retrying, and kill still works. ${warning}`, MUTATION_COMMITTED_ERROR_CODE);
    this.name = "MoveHeldError";
  }
}

/** Moves a session to `backend` (#8656), keeping its row; it takes minutes.
 *  `discard` is a move back's ignored files the user confirmed deleting, exactly
 *  as the check listed them: if they changed since, the daemon refuses again. A
 *  move that committed with a warning (the session moved; a follow-up failed)
 *  throws the committed error, as handoffSession does; one that committed with a
 *  warning and no workspace is held, and throws MoveHeldError. */
export async function moveSession(id: string, title: string, backend: string, discard: string[], token: string): Promise<MoveResult> {
  let result: MoveResult;
  try {
    result = await af<MoveResult>("HandoffSessionBackend", {
      id, title, repo_id: "", backend,
      ...(discard.length > 0 ? { discard_ignored: true, discard_ignored_paths: discard } : {}),
    }, token);
  } catch (e) {
    throw moveRouteMissing(e);
  }
  if (result.warning) {
    if (!result.workspace) throw new MoveHeldError(title, result.warning);
    throw new ApiError(200, result.warning, result.code || MUTATION_COMMITTED_ERROR_CODE);
  }
  return result;
}

/** The daemon's DeleteProject response: how many sessions it archived vs tore
 *  down (in-place ones that can't be archived), and whether it removed the
 *  durable project registration. */
export interface DeleteProjectResult {
  ok: boolean;
  archived_count: number;
  killed_count: number;
  deregistered: boolean;
  warning?: string;
}

/** Deletes a project (mirrors `af projects delete`): regular live sessions are
 *  archived (restorable), in-place sessions are torn down, and any durable
 *  project registration is removed. The real git repo is untouched. `root` is
 *  the repo path (worktree.repo_path, the stable project id). The per-session
 *  events + the projects.changed event trigger a rail/projects resync. */
export async function deleteProject(root: string, token: string): Promise<DeleteProjectResult> {
  const result = await af<DeleteProjectResult>("DeleteProject", { repo_path: root, repo_id: "" }, token);
  if (result.warning) {
    throw new ApiError(200, result.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
  return result;
}

/** A durable project identity the daemon registered (the #2355 registry record). */
export interface RegisteredProject {
  id: string;
  checkout_id: string;
  root: string;
  relative_root: string;
  path_exists: boolean;
  /** The user-chosen display color (#rrggbb); absent when none is set. */
  color?: string;
  /** The repository identity this project RESOLVED to (config.Project.RepoID,
   *  `repo_id` on the wire) — a short hex hash from config.RepoIDFromRoot, NOT the
   *  registry `id` (`prj_...`). Empty for a record written before this field
   *  existed; the daemon backfills it on the first successful resolution. This is
   *  the key the snapshot's `skipped_repos[].repo_id` carries, so the rail maps a
   *  skipped repo to its registered root through it (not through `id`, which is the
   *  registry identity and never matches a repo hash). */
  repo_id?: string;
}

/** Registers a git checkout as a durable, sessionless project (mirrors
 *  `af projects add`). `path` is a path ON THE DAEMON HOST — absolute or
 *  ~-prefixed — which the daemon resolves on its own filesystem (expand ~, walk
 *  to the git checkout's main-repo root, validate). It is sent VERBATIM: unlike
 *  the CLI, a browser has no shared working directory to resolve a relative path
 *  against, so the user supplies an absolute path and the daemon owns resolution.
 *
 *  Idempotent for a known checkout. On success the daemon emits projects.changed;
 *  the client refetches listProjects() and unions the registry into the derived
 *  project list, so the registered repo appears in the switcher and is selectable
 *  in the New session picker immediately — no session required (#2456 union). A
 *  non-git or unreadable path throws an ApiError carrying the daemon's actionable
 *  message, for inline display next to the input. */
export async function registerProject(path: string, token: string): Promise<RegisteredProject> {
  const resp = await af<{ ok: boolean; project: RegisteredProject }>("RegisterProject", { path }, token);
  return resp.project;
}

/** Reports whether a user-typed add-project value routes to the URL half of
 *  RegisterProject rather than the path half — the mirror of
 *  internal/projectclone.LooksLikeURL, which the CLI and TUI route on the same
 *  way. ROUTING only: a scheme-bearing value ("https://…", "ssh://…", and yes
 *  "file://…") or an scp-like "user@host:path" is sent as `url`; anything else
 *  ("./repo", "/srv/repo", "~/repo", "a:b") stays a `path`. The VERDICT stays
 *  where it is on the other two surfaces too — the daemon's
 *  projectclone.Validate refuses what routing let through (file://, a
 *  password-embedded URL, an option-like value), and its message surfaces
 *  verbatim. There is deliberately no client copy of Validate to drift. */
const SCP_LIKE_GIT_URL = /^[A-Za-z0-9._-]+@[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9._~/-]+$/;
export function looksLikeGitURL(value: string): boolean {
  const trimmed = value.trim();
  return trimmed.includes("://") || SCP_LIKE_GIT_URL.test(trimmed);
}

/** Registers a project by git URL (mirrors `af projects add <url>`, W9.10): the
 *  RegisterProject RPC's `url` half, so the DAEMON clones it on its own host,
 *  with its own credentials (ssh keys, credential helper), under its
 *  projects_root, then registers the checkout — never anything the caller
 *  names. The clone runs INSIDE the request, so this is by far the slowest RPC
 *  the client can make (projectclone.Budget bounds it server-side): callers
 *  must not hold a form open on the reply. Same envelope and error contract as
 *  registerProject — a refused URL or a failed clone throws an ApiError
 *  carrying the daemon's actionable message, and the echoed projects.changed
 *  refetches the registry when it lands. */
export async function registerProjectURL(url: string, token: string): Promise<RegisteredProject> {
  const resp = await af<{ ok: boolean; project: RegisteredProject }>("RegisterProject", { url }, token);
  return resp.project;
}

/** The documented remedy when a guarded rebind's versioned route proves absent:
 *  mirrors daemon.ErrGuardedRebindUnsupported's wording so every client names
 *  the same fix. */
const GUARDED_REBIND_UNSUPPORTED =
  "this daemon predates guarded rebinds — upgrade it, or rebind from the daemon host";

/** Moves a registered project's stable identity to the checkout at `path`
 *  (mirrors `af projects rebind`): the repair after the checkout a registration
 *  names was moved or recloned elsewhere — the `id` survives, only where it
 *  points changes. `path` follows the registerProject rule — a path ON THE
 *  DAEMON HOST, sent verbatim for the daemon to resolve; the daemon refuses a
 *  root another project already owns. A rejection (unknown id, not a git repo,
 *  ownership conflict) throws an ApiError carrying the daemon's actionable
 *  message for inline display; on success the echoed projects.changed refetches
 *  the registry and the rebound root lands in the switcher union.
 *
 *  `expectedRoot`/`expectedCheckoutID` are the pair the UI showed for the
 *  project — its recorded root and the checkout marker behind it. The daemon
 *  applies the rebind only while the registry still records BOTH, and otherwise
 *  refuses with PROJECT_REBOUND_ERROR_CODE (#4822): a reclone at the same path
 *  keeps the root spelling but mints a new checkout marker, so the pair is what
 *  a same-path replacement fails on. Each rides verbatim — a value the record
 *  never showed is sent as no field rather than an empty one, because a guarded
 *  precondition the client cannot fully name is a refusal, not a silent
 *  last-writer-wins. A guarded send goes to RebindProjectGuarded — the route
 *  is the capability check (#4888 review): a daemon that predates it answers
 *  its marked 404 instead of dropping the expected_* fields it does not know
 *  and applying the move unconditionally. */
export async function rebindProject(
  id: string,
  path: string,
  token: string,
  expectedRoot: string | null = null,
  expectedCheckoutID: string | null = null,
): Promise<RegisteredProject> {
  const request: { id: string; path: string; expected_root?: string; expected_checkout_id?: string } = {
    id,
    path,
  };
  if (expectedRoot !== null && expectedRoot !== "") {
    request.expected_root = expectedRoot;
  }
  if (expectedCheckoutID !== null && expectedCheckoutID !== "") {
    request.expected_checkout_id = expectedCheckoutID;
  }
  // Two literal af() calls: the parity inventory derives web RPCs statically.
  if (request.expected_root !== undefined || request.expected_checkout_id !== undefined) {
    let resp: { ok: boolean; project: RegisteredProject };
    try {
      resp = await af<{ ok: boolean; project: RegisteredProject }>("RebindProjectGuarded", request, token);
    } catch (e) {
      // The route is the capability check, so its proven absence must surface
      // as the guarded-rebind remedy rather than a bare 404 the modal invites
      // the user to retry. daemonRejected marks the daemon's own catch-all;
      // the legacy sentence covers daemons older than that marker — the same
      // pair routeNotServed404 accepts on the Go side. An unmarked 404 (an
      // intermediary's answer) stays an ordinary ApiError: the outcome is
      // unconfirmed, not unsupported.
      if (
        e instanceof ApiError &&
        e.status === 404 &&
        (e.daemonRejected || (e.code === "" && e.message === 'unknown route "/v1/RebindProjectGuarded"'))
      ) {
        throw new ApiError(404, GUARDED_REBIND_UNSUPPORTED, e.code, true);
      }
      throw e;
    }
    return resp.project;
  }
  const resp = await af<{ ok: boolean; project: RegisteredProject }>("RebindProject", request, token);
  return resp.project;
}

/** Sets (or, with "", clears) a registered project's display color (mirrors
 *  `af projects color`). The daemon normalizes it to #rrggbb and emits
 *  projects.changed, so every open client repaints from the refetched registry. */
export async function setProjectColor(id: string, color: string, token: string): Promise<RegisteredProject> {
  const resp = await af<{ ok: boolean; project: RegisteredProject }>("SetProjectColor", { id, color }, token);
  return resp.project;
}

/** Lists the daemon's registered projects (the #2355 registry) — the read half of
 *  the #2456 union. The client ∪s these roots with the projects it derives from live
 *  sessions and tasks, so a registered-but-sessionless project still shows in the
 *  switcher and is creatable-into (projectSummaries / pickerProjects). The web is the
 *  only client that reads the registry over HTTP; the TUI and CLI read
 *  config.ListProjects() in-process, so this has no Go apiclient twin. */
export async function listProjects(token: string, signal?: AbortSignal): Promise<RegisteredProject[]> {
  const resp = await af<{ projects: RegisteredProject[] | null }>("ListProjects", {}, token, signal);
  return resp.projects ?? [];
}

/** One navigable child directory of a browsed directory (#2788). `path` is the
 *  daemon-resolved CANONICAL path — for a symlink that is the target's path, not
 *  the link's — so navigating by it lands where the header says. `is_repo` marks
 *  the entries that can actually become a project. */
export interface DirectoryEntry {
  name: string;
  path: string;
  is_repo: boolean;
  is_symlink: boolean;
}

/** One directory on the daemon host, as the Add-project picker sees it (#2788).
 *  `path`/`parent` are canonical and daemon-computed: the client navigates by the
 *  strings it is handed and never does ".." surgery of its own. `parent` is ""
 *  at the filesystem root. `truncated` reports a capped listing, so "that is
 *  everything" is never implied by silence. */
export interface DirectoryListing {
  path: string;
  parent: string;
  home: string;
  is_repo: boolean;
  entries: DirectoryEntry[];
  truncated: boolean;
}

/** Lists the child directories of one directory ON THE DAEMON HOST, for the
 *  Add-project picker. An empty `path` starts at the daemon's home.
 *
 *  A directory the daemon cannot read REJECTS with the daemon's own message
 *  ("cannot read /x: permission denied") rather than resolving to an empty
 *  listing — the caller must render that as an error, because an empty list and
 *  a refusal mean opposite things and look identical once flattened. */
export async function listDirectory(path: string, token: string): Promise<DirectoryListing> {
  const resp = await af<DirectoryListing>("ListDirectory", { path }, token);
  // Go marshals a nil slice as null; the daemon sends [] today, but a client that
  // renders `undefined.map` on an older daemon is a worse failure than a defaulted
  // empty list — which here is only ever reached on a 200, never on a refusal.
  return { ...resp, entries: resp.entries ?? [] };
}

// --- tab mutations (#1592 Phase 5 PR7) -------------------------------------
//
// The web tab bar's write verbs, mirroring the TUI's `t`/`w` keys: `t` creates a
// $SHELL tab (Shell=true, exactly like Instance.AddShellTab — no command prompt),
// and `w` closes a non-agent tab. Both are thin POSTs to the daemon's CreateTab /
// CloseTab RPCs the TUI/CLI already speak (#930/#960). Both send the session's
// STABLE id as the primary lookup key alongside the (display) title with an EMPTY
// repo_id: the daemon resolves by id FIRST (resolveActionSession), so a duplicate
// title across repos can never make the web create/close a tab on the wrong
// session (#1592 Phase 5 PR7 / the #1678 id-scoping class).
//
// FAIL-CLOSED on a missing id (#1592 PR7 review): the daemon still title-resolves
// an EMPTY id (the CLI path, `af sessions tab-create <title>`), so the web MUST NOT
// send one on these destructive-ish ops — an empty id + all-repo title is the
// cross-repo landmine #1678 eliminated. Every live Snapshot row carries an id, so
// this only trips on a legacy/disk-only record; it refuses BEFORE the request
// rather than silently retargeting by title. The daemon emits NO event for a tab
// change, so callers resync the Snapshot to refresh the rail's tab list.

/** Refuses a tab op that has no stable session id to target, before any request is
 *  issued — so a missing id can never fall through to the daemon's all-repo title
 *  match on a cross-repo duplicate title (the #1678 class). */
function requireSessionID(id: string, action: string): void {
  if (id === "") {
    throw new ApiError(0, `cannot ${action}: this session has no stable id to target safely`);
  }
}

/** Creates a $SHELL tab on the session (mirrors the TUI `t` key). Returns the
 *  daemon's resolved, collision-suffixed tab name. Refuses a session with no id. */
export async function createTab(id: string, title: string, token: string): Promise<string> {
  requireSessionID(id, "create a tab");
  const resp = await af<{ name: string; warning?: string }>(
    "CreateTab",
    { id, title, repo_id: "", shell: true, command: "", name: "" },
    token,
  );
  if (resp.warning) {
    // A committed-but-failed tab create (#3237): the spawned tmux session may
    // have survived a failed rollback. Route it through the shared
    // mutation-committed path so the caller resyncs and shows the daemon's
    // explanation instead of rendering the unpersisted tab as created.
    throw new ApiError(200, resp.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
  return resp.name;
}

/** Creates a VS Code tab on the session: a code-server the daemon runs on that
 *  session's worktree. It takes no target — the worktree IS the target — so
 *  unlike a web tab there is nothing to prompt the user for, which is why this is
 *  offerable from the + menu at all. Mirrors
 *  `af sessions tab-create <title> --kind vscode`. Returns the daemon's resolved,
 *  collision-suffixed tab name. Refuses a session with no id. */
export async function createVSCodeTab(id: string, title: string, token: string): Promise<string> {
  requireSessionID(id, "create a VS Code tab");
  const resp = await af<{ name: string; warning?: string }>(
    "CreateTab",
    { id, title, repo_id: "", shell: false, command: "", name: "", kind: "vscode" },
    token,
  );
  if (resp.warning) {
    // Same committed contract as createTab (#3237).
    throw new ApiError(200, resp.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
  return resp.name;
}

/** Closes a non-agent tab (mirrors the TUI `w` key). The agent tab (index 0) is
 *  refused daemon-side — kill the session to tear it down. Refuses a session with no
 *  stable id, before issuing the request.
 *
 *  The tab is resolved by `tabId` FIRST, with `tabName` as the daemon's fallback
 *  (#1971) — the same contract as renameTab/reorderTab, and the one place it is worth
 *  more than either. A name is REUSABLE: the daemon hands a freed name straight back
 *  to the next tab that asks for it, so a name-keyed close racing another window's
 *  close+create resolves to a tab this user never looked at — and unlike a misrouted
 *  rename, that is not a wrong label but a killed tmux session with whatever was
 *  running in it. Callers pass tabRealId (ui.ts), never tabIdentity: the daemon
 *  refuses an unknown non-empty id, so a synthesized `kind:name` must not be sent.
 *  "" is the honest "no id" that keeps a pre-#1738 legacy tab on the name-keyed
 *  path. */
export async function closeTab(
  id: string,
  title: string,
  tabName: string,
  tabId: string,
  token: string,
): Promise<void> {
  requireSessionID(id, "close a tab");
  await af("CloseTab", { id, title, repo_id: "", tab_id: tabId, tab_name: tabName, tab_index: 0 }, token);
}

/** Renames a tab and returns the name the daemon actually settled on (#1813). That
 *  return value is the point: the daemon applies the same sanitize + dup-suffix rules a
 *  create goes through (`dup` → `dup-2`), so what a user typed and what the tab is now
 *  called are not the same string, and the UI must render the latter. Only web/process
 *  tabs are renameable — an agent/shell tab's label ignores its name — and the daemon
 *  refuses the rest. Refuses a session with no stable id, before issuing the request.
 *
 *  The tab is resolved by `tabId` FIRST, with `tabName` as the daemon's fallback
 *  (#1929). Identity is the honest key for the same reason it is on the session: a name
 *  is not one. It is the very thing a rename CHANGES, so a concurrent rename from
 *  another window or the CLI leaves this request naming a tab that no longer exists —
 *  or a DIFFERENT tab that has since taken the name, which is a silent wrong-tab rename
 *  rather than an error. Callers pass tabRealId (ui.ts): the daemon 404s an unknown
 *  non-empty id, so a synthesized `kind:name` must never be sent. "" is the honest "no
 *  id" that keeps a pre-#1738 legacy tab on today's name-keyed path. */
export async function renameTab(
  id: string,
  title: string,
  tabName: string,
  newName: string,
  tabId: string,
  token: string,
): Promise<string> {
  requireSessionID(id, "rename a tab");
  const resp = await af<{ name: string }>(
    "RenameTab",
    { id, title, repo_id: "", tab_id: tabId, tab_name: tabName, new_name: newName },
    token,
  );
  return resp.name;
}

/** Moves a tab to the 0-based `index`, read in the FINAL roster (#1813): moving tab 1
 *  to index 3 of a 4-tab session leaves it last. Returns the daemon's resolved
 *  {name, index}.
 *
 *  The agent tab is pinned at 0 — Go's Tabs[0] is a load-bearing invariant, indexed
 *  positionally by archive teardown and the agent's own conversation/tmux — so the
 *  daemon rejects index 0 in BOTH directions. The bar declines to offer such a drop;
 *  this is the backstop. Refuses a session with no stable id, before the request.
 *
 *  Resolved by `tabId` first, `tabName` as the fallback (#1929) — see renameTab. A
 *  reorder is if anything the more exposed of the two: it is the operation that makes
 *  the ordinals move, so a name-keyed request racing another reorder is resolved
 *  against a roster this client has already stopped mirroring. */
export async function reorderTab(
  id: string,
  title: string,
  tabName: string,
  index: number,
  tabId: string,
  token: string,
): Promise<{ name: string; index: number }> {
  requireSessionID(id, "reorder a tab");
  // The wire field is `new_index` (daemon.ReorderTabRequest); `index` is what comes
  // BACK. They are deliberately not the same name — don't "fix" one to match.
  return af("ReorderTab", { id, title, repo_id: "", tab_id: tabId, tab_name: tabName, new_index: index }, token);
}

// --- web-tab health (#1813) -------------------------------------------------

/**
 * Whether a web tab's upstream is answering, as seen from the PARENT document.
 * "dead" means the probe got through to the daemon and nothing usable answered
 * behind it; "unreachable" means the probe never reached the daemon at all, so
 * nothing was observed about the dev server (#3239) — the two need different
 * copy, because they send the user to different components.
 */
export type WebTabHealth = "ok" | "dead" | "unreachable";

/**
 * The marker the daemon's proxy sets on a 502 IT generated — i.e. the dev server never
 * answered at all (daemon/webtab_proxy.go webtabErrorHeader). Mirrored here; the daemon
 * is the contract.
 *
 * It is what makes af's own failure distinguishable from the app's (#1909). The proxy
 * relays upstream statuses unchanged, so an app that serves its OWN 502 — a framework
 * proxy whose backend is down, a local gateway error page — is identical by status to
 * af's "nothing is listening". Keying on the bare status suppressed the app's real page
 * and showed af's dead-server fallback over it.
 *
 * Trustworthy because the daemon strips this header from every upstream response before
 * its ErrorHandler can set it, so an upstream cannot forge af's verdict about itself.
 *
 * Read case-insensitively (Headers.get is), and keyed on PRESENCE, not value: a future
 * af-generated reason needs no change here.
 */
const WEBTAB_ERROR_HEADER = "x-af-webtab-error";

/**
 * Asks the daemon for a web tab's own PREVIEW ORIGIN (#1856 step 3b), or "" when
 * there is none.
 *
 * A per-tab preview origin is `http://af<label>.localhost:<preview_port>`, where the
 * tab's dev server owns the origin ROOT — so the app's ABSOLUTE-path assets resolve
 * (the thing the `/v1/webtab/` mirror structurally cannot do, #1811) and each tab is
 * a genuinely distinct origin, which is what makes a cross-tab read impossible: the
 * preview listener answers no `Access-Control-Allow-Origin`, ever.
 *
 * The origin IS the credential. Its host label is an unguessable per-tab HMAC the
 * preview listener verifies, so this endpoint — behind the daemon bearer on the
 * CONTROL origin — is the only way to obtain one. Nothing is appended to the src to
 * authenticate it, and deliberately so: the per-tab origin is cross-site with the
 * SPA, and a cross-site frame's cookies are exactly what a browser may decline to
 * send.
 *
 * "" is the everyday answer, not an error: `preview_listen_addr` is empty by default,
 * so unless an operator opted in there is no preview listener, and the caller keeps
 * the same-origin sandboxed mirror. A transport/auth failure returns "" too — this is
 * an ENHANCEMENT path, and the fallback it degrades to is the behavior every release
 * before this one had, so a failure here must never cost the user their preview.
 */
export async function fetchPreviewOrigin(sessionId: string, tabId: string, token: string): Promise<string> {
  const url = `/v1/preview-auth?session=${encodeURIComponent(sessionId)}&tab=${encodeURIComponent(tabId)}`;
  const headers: Record<string, string> = {};
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  try {
    const resp = await fetch(url, { method: "GET", headers, cache: "no-store" });
    if (!resp.ok) {
      return "";
    }
    const env = (await resp.json()) as Envelope<{ origin?: string }>;
    if (env?.error != null) {
      return "";
    }
    return env?.data?.origin ?? "";
  } catch {
    return "";
  }
}

/** A session editor's own origin for a REMOTE viewer (W5.2): the origin itself, and a
 *  single-use bootstrap URL on it that sets the session's HttpOnly key cookie and
 *  redirects to the editor root. */
export interface EditorPortOrigin {
  origin: string;
  bootstrapUrl: string;
}

/**
 * Asks the daemon for a session's editor-port origin (POST /v1/editor-origin, behind
 * the operator token). Returns null when the feature is off (network.editor_origin_ports
 * unset), the pool is full, or anything fails — the caller keeps the same-origin
 * mirror, which is what every release before this one used. Each call mints a NEW
 * single-use bootstrap URL, so callers must not cache or replay the result.
 */
export async function fetchEditorPortOrigin(sessionId: string, token: string): Promise<EditorPortOrigin | null> {
  const url = `/v1/editor-origin?session=${encodeURIComponent(sessionId)}`;
  // JSON-typed with an empty object, like every other call: the daemon's TCP listener
  // refuses a POST that declares no Content-Type, because that bare shape is the one a
  // browser can send cross-site with no other signal (daemon/crosssite.go). The route
  // ignores the body, so an older daemon is unaffected.
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  try {
    const resp = await fetch(url, { method: "POST", headers, body: "{}", cache: "no-store" });
    if (!resp.ok) {
      return null;
    }
    const env = (await resp.json()) as Envelope<{ origin?: string; bootstrap_url?: string }>;
    if (env?.error != null || !env?.data?.origin || !env?.data?.bootstrap_url) {
      return null;
    }
    return { origin: env.data.origin, bootstrapUrl: env.data.bootstrap_url };
  } catch {
    return null;
  }
}

/**
 * Probes a proxied web tab's mirror path and reports whether its dev server is up.
 *
 * This exists because the pane's iframe is sandboxed WITHOUT allow-same-origin
 * (split.ts, deliberate: an opaque frame origin is what stops a previewed dev server
 * reaching the SPA's bearer token). The parent therefore cannot read the frame's
 * document or its HTTP status, and `load` fires even for a 502 — which is why a dead
 * dev server rendered the daemon's raw JSON error envelope as the "preview" (#1813).
 * The status has to be learned out of band, and it can be: the proxy mirror path is
 * same-origin to the SPA, so the parent may just fetch it.
 *
 * The credential rides the Authorization HEADER, never the ?access_token query the
 * iframe's own src is stuck with (an iframe src cannot set headers). This request is
 * the PARENT's, so it uses the parent's route and keeps the token out of a URL — and
 * out of the frame.
 *
 * Only a transport failure or a 502/504 the DAEMON ITSELF generated counts as dead, and
 * the marker header — not the status — is what identifies af's own (#1909). Every other
 * answer means the dev server ANSWERED: a 404, a 500, or its own 502 is its page to
 * render, and the frame renders it, exactly as a browser would.
 *
 * Redirects are NOT followed (`redirect: "manual"`). fetch follows them by default,
 * which made this probe steerable by the very server it probes: a preview that redirects
 * cross-origin (an OAuth/SSO login is the everyday case) dragged the PARENT document's
 * request off-origin, subverting the same-origin assumption the probe rests on — and if
 * the destination disallowed CORS the fetch rejected and we called a perfectly live dev
 * server dead, though the frame would have followed that redirect happily. A redirect is
 * an ANSWERING server: it is reported ok and the frame follows it on its own. The opaque
 * response manual mode yields (status 0, no headers) falls out as ok for free.
 *
 * `timeoutMs` bounds the wait (Codex P2): a loopback target that ACCEPTS the
 * connection but never sends headers would otherwise leave this awaiting forever, and
 * the pane blank with no fallback and no Retry. An AbortController fires at the
 * deadline; a timed-out probe is treated as dead — a target that cannot answer within
 * the window is not answering. A rejection BEFORE the deadline is different (#3239):
 * that is the browser failing to reach the daemon origin itself, which observes
 * nothing about the dev server behind it, so it is reported "unreachable" rather than
 * folded into "dead". The caller passes the same tunable the fallback UI uses
 * (webFallbackMs), so a test can shrink it.
 */
export async function probeWebTab(path: string, token: string, timeoutMs: number): Promise<WebTabHealth> {
  const headers: Record<string, string> = {};
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const resp = await fetch(path, {
      method: "GET",
      headers,
      cache: "no-store",
      redirect: "manual",
      signal: controller.signal,
    });
    if (resp.status !== 502 && resp.status !== 504) {
      return "ok";
    }
    // A 502/504 — but whose? Only af's own carries the marker; the app's own gateway
    // error is its page to render (#1909).
    return resp.headers.get(WEBTAB_ERROR_HEADER) !== null ? "dead" : "ok";
  } catch {
    // Our own abort: the request was in flight and the deadline passed with no
    // answer — the dead-server fallback's state. Keyed on the signal WE armed, not
    // on how the browser spells the abort rejection.
    if (controller.signal.aborted) {
      return "dead";
    }
    // A rejection before the deadline is the browser failing to reach the daemon
    // origin itself. That observes nothing about the dev server behind the proxy,
    // so it must not be attributed to it (#3239).
    return "unreachable";
  } finally {
    clearTimeout(timer);
  }
}

// --- task mutations (#1592 Phase 5 PR8) ------------------------------------
//
// The tasks-view write verbs, mirroring `af tasks add/update/remove/trigger`. They
// are thin POSTs to the daemon's task-CRUD RPCs the CLI/TUI already speak (#1029
// PR3): the daemon is the SOLE writer of tasks.json and re-arms its own scheduler
// in-process, so these calls never touch local state — the resulting task.* event
// flows back over /v1/events and the tasks list refetches.
//
// Every MUTATION keys off the task's globally-unique `id`, NEVER the (optional,
// non-unique) name: UpdateTask/TriggerTask/RemoveTask all resolve the target task
// by id first-match on the daemon, so sending anything but the real id could hit the
// wrong task. Like the session tab ops, they FAIL CLOSED on a missing id
// (requireTaskID) — refusing BEFORE the request rather than letting an empty id fall
// through to the daemon's first-match, the task analogue of the #1678 id-scoping
// class the session write-path fixed.

/** Fetches the daemon's lifecycle choices in presentation order. */
export async function listOnComplete(token: string): Promise<OnCompleteOption[]> {
  const resp = await af<{ values: OnCompleteOption[] }>("ListOnComplete", {}, token);
  return resp.values;
}

/** Fetches every task across all repos (mirrors `af tasks list`). Returns [] for an
 *  empty daemon (never null); throws ApiError on transport/auth failure so callers
 *  share one error path. The read side of the task single-writer model (#1029 PR3). */
export async function listTasks(token: string): Promise<TaskData[]> {
  const resp = await af<TasksResponse>("ListTasks", {}, token);
  return resp.tasks ?? [];
}

/** Refuses a task mutation that has no stable task id to target, before any request
 *  is issued — so a missing id can never fall through to the daemon's first-match on
 *  another task. The task analogue of requireSessionID (the #1678 id-scoping class);
 *  every task from ListTasks carries an id, so this only trips on a malformed record
 *  a client somehow built without one. */
function requireTaskID(id: string, action: string): void {
  if (id === "") {
    throw new ApiError(0, `cannot ${action}: this task has no stable id to target safely`);
  }
}

/** Adds a task (mirrors `af tasks add`). The daemon re-validates (trigger, program)
 *  and owns the write; the created task also arrives via a task.created event.
 *  validate_path asks the daemon to check the picked project is still a git repo
 *  on ITS host (#5859): the select's options are derived from live state, so a
 *  path gone stale since it was read — a checkout deleted out from under a
 *  project row — would otherwise save silently and only fail when the task
 *  fires. The refusal renders in the modal. */
export async function addTask(task: TaskData, token: string): Promise<void> {
  await af("AddTask", { task, validate_path: true }, token);
}

/** Builds the project compare-and-swap from the record the caller displayed —
 *  the web's mirror of Go's task.ExpectProject, and the ONE place the web builds
 *  admission for a task mutation (#3230, the #3190 one-predicate rule). Always
 *  enforced: a caller holding a record always has a binding to pin, including
 *  the unbound one (project_path ""), which `enforce` distinguishes from "no
 *  expectation". The mutations below take the displayed record (TaskMutationRef)
 *  rather than a bare id precisely so no call site can send an id without its
 *  binding. */
function projectExpectation(task: TaskMutationRef): ProjectExpectation {
  return { enforce: true, project_path: task.project_path ?? "" };
}

/** Updates a task (mirrors `af tasks update`) — the edit + enable/disable path.
 *  Sends a FIELD-LEVEL patch (#1700): only the fields in `update` are changed, so
 *  a toggle shipping just `{ enabled }` can never clobber a concurrent edit another
 *  client made to a different field. The daemon merges the patch onto the
 *  freshly-loaded record under its file lock and leaves scheduler-owned fields
 *  (last_run_*, created_at) untouched. Refuses a task with no stable id, before
 *  issuing the request. Takes the DISPLAYED record: the request pins its project
 *  binding, so a task rebound by another client while this pane was stale is
 *  refused rather than patched (#3230). validate_path rides every patch; the
 *  daemon applies it only when the patch carries project_path — which the edit
 *  form always sends — so an edit re-checks the submitted repo the same way
 *  the TUI form's validateForm re-checks it on every save (#5859). */
export async function updateTask(task: TaskMutationRef, update: TaskUpdate, token: string): Promise<void> {
  requireTaskID(task.id, "update a task");
  await af("UpdateTask", { id: task.id, update, expect: projectExpectation(task), validate_path: true }, token);
}

/** Fires a task NOW (mirrors `af tasks trigger`). The daemon runs it through the same
 *  scheduler path it uses for a scheduled fire, and refuses disabled + watch tasks.
 *  Refuses a task with no stable id, before issuing the request. Takes the
 *  DISPLAYED record and pins its project binding (#3230). */
export async function triggerTask(task: TaskMutationRef, token: string): Promise<void> {
  requireTaskID(task.id, "trigger a task");
  const result = await af<{ warning?: string }>("TriggerTask", { id: task.id, expect: projectExpectation(task) }, token);
  if (result.warning) {
    // The run reached a committed outcome — e.g. it auto-created its target
    // session but could not confirm the start. Surface it through the shared
    // mutation-committed path like every sibling mutation, not as plain success.
    throw new ApiError(200, result.warning, MUTATION_COMMITTED_ERROR_CODE);
  }
}

/** Removes a task (mirrors `af tasks remove`). Refuses a task with no stable
 *  id, before issuing the request. Takes the DISPLAYED record and pins its
 *  project binding — the destructive verb the CAS most exists for: a stale
 *  project-A delete must not land on a task rebound to project B (#3230). */
export async function removeTask(task: TaskMutationRef, token: string): Promise<void> {
  requireTaskID(task.id, "remove a task");
  await af("RemoveTask", { id: task.id, expect: projectExpectation(task) }, token);
}

/** Fetches the config manifest zipped with the user's live values: every
 *  user-facing global key, what it means, and what it is set to now. Returns an
 *  empty list rather than null for a daemon that somehow reports none; throws
 *  ApiError on transport/auth failure so callers share one error path.
 *
 *  `repoPath` names the selected project (#7009): the rows then carry its
 *  effective values and scope markers, and `project_root`/`project_error` say
 *  whether the daemon honored it. Both default to "" so a daemon that predates
 *  the fields reads as "not honored" rather than undefined.
 *
 *  The manifest is the ONLY description of config the web UI has — there is no
 *  local key list to fall behind config_types.go. */
export async function getConfig(token: string, repoPath = ""): Promise<ConfigResponse> {
  const body: { repo_path?: string } = {};
  if (repoPath) body.repo_path = repoPath;
  const resp = await af<ConfigResponse>("GetConfig", body, token);
  return {
    entries: resp?.entries ?? [],
    path: resp?.path ?? "",
    project_root: resp?.project_root ?? "",
    project_error: resp?.project_error ?? "",
  };
}

/** Sets one global config key, exactly as `af config set key value` does: the
 *  daemon hands the value to the same validator and the same file-locked atomic
 *  writer, so an invalid value is rejected here with the CLI's own message
 *  rather than being written and discovered at the next startup.
 *
 *  Throws ApiError carrying the validator's message on a rejected value — the
 *  form shows it verbatim rather than substituting its own wording. */
export async function setConfigValue(key: string, value: string, token: string): Promise<ConfigSetResponse> {
  return af<ConfigSetResponse>("SetConfigValue", { key, value }, token);
}

/** The atomic per-entry host-table write `af hosts add|remove` rides on —
 *  SetConfigValue's `hosts_edit` arm (config.HostsEdit), one read-modify-write
 *  under the daemon's config file lock (#5855). The caller must have gated on
 *  daemonHealth().config_hosts_edit first: a daemon that does not advertise it
 *  tolerates the unknown field and writes an EMPTY `hosts` value in its place
 *  (daemon/control_types.go). Throws ApiError carrying the writer's message on
 *  a rejected edit — the form shows it verbatim rather than validating a copy
 *  of the name/destination rules itself. */
export async function editHosts(edit: HostsEdit, token: string): Promise<ConfigSetResponse> {
  return af<ConfigSetResponse>(
    "SetConfigValue",
    { key: "hosts", hosts_edit: edit },
    token,
  );
}

/** POST /v1/CheckHost — `af hosts check`. `name` "" probes every configured
 *  host, the same as the flagless CLI form. The probe itself is daemon-side;
 *  each row's probed/reachable/error fields carry the outcome rather than an
 *  envelope error. */
export async function checkHost(name: string, token: string): Promise<CheckHostResponse> {
  return af<CheckHostResponse>("CheckHost", { host: name }, token);
}

/** GET /v1/health — the capability gate for hosts_edit. af() is POST-only, so
 *  the Ping alias is fetched directly, the way config-assistant's DELETE is
 *  hand-rolled above. A refusal or an unreadable body resolves to `null`, which
 *  the hosts section treats exactly like an absent flag: the edit send is
 *  refused rather than risk the empty-`hosts` write. */
export async function daemonHealth(token: string): Promise<DaemonHealth | null> {
  const headers: Record<string, string> = {
    [CLIENT_VERSION_HEADER]: CLIENT_VERSION,
  };
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  try {
    const resp = await fetch("/v1/health", { headers });
    if (!resp.ok) return null;
    const env = (await resp.json()) as Envelope<DaemonHealth>;
    return env?.data ?? null;
  } catch {
    return null;
  }
}

/** ExplainConfig (#4803): the same `config.ResolvedValue` `af config get
 *  --explain` renders — which on-disk layer supplied the effective value, and
 *  which were shadowed, absent, or disallowed — served to clients that cannot
 *  resolve in-process. Global scope unless `repoPath` names a project (#7009);
 *  the daemon reports on-disk sources and deliberately does not consult its
 *  running config snapshot.
 *
 *  Throws ApiError carrying the daemon's message on an unknown key or on a
 *  daemon too old to know the route — the view shows it verbatim rather than
 *  fabricating a trace. */
export async function explainConfig(key: string, token: string, repoPath?: string): Promise<ExplainConfigResponse> {
  const body: { key: string; repo_path?: string } = { key };
  if (repoPath) body.repo_path = repoPath;
  return af<ExplainConfigResponse>("ExplainConfig", body, token);
}

// --- config assistant (#2467) ----------------------------------------------
//
// The web analogue of the TUI's config-agent takeover: POST spawns-or-reuses a
// single shared assistant (a bare tmux session the daemon owns), the caller streams
// it over /v1/config-assistant/stream (terminal.ts configAssistantStreamEndpoint),
// and DELETE reaps it when the pane closes. The daemon builds the whole spawn request
// server-side, so these carry no body that becomes a command.

/** The POST /v1/config-assistant reply. session_name is informational (the stream
 *  route resolves the assistant itself and accepts no name), so nothing needs it. */
export interface ConfigAssistantResponse {
  session_name?: string;
}

/**
 * Spawns-or-reuses the shared config assistant (POST /v1/config-assistant). Blocks
 * through the daemon's cold-start readiness wait (~60s) on a first spawn. The route
 * is a plain POST (not the WS upgrade) precisely so this wait is a normal request,
 * not a hung handshake.
 *
 * Throws ApiError carrying the HTTP status so the caller can honor the contract:
 *   409 — the create raced a concurrent reap; RETRYABLE, POST again.
 *   503 — the assistant is unavailable in this daemon build.
 *   0   — the daemon was unreachable.
 */
export function spawnConfigAssistant(token: string): Promise<ConfigAssistantResponse> {
  return af<ConfigAssistantResponse>("config-assistant", {}, token);
}

/**
 * Reaps the shared config assistant (DELETE /v1/config-assistant) — the pane-close
 * signal. Best-effort by design: the daemon's last-detach grace reaper is the
 * backstop, and reaping an already-gone assistant is a no-op success, so a caller on
 * the close path may ignore a failure here. Hand-rolled because af() is POST-only and
 * the client has no other DELETE route; it throws ApiError like af() for callers that
 * do care.
 */
export async function reapConfigAssistant(token: string): Promise<void> {
  // JSON-typed with an empty object for the same reason as fetchEditorPortOrigin: the
  // daemon's TCP listener refuses an untyped DELETE. The route ignores the body.
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  let resp: Response;
  try {
    resp = await fetch("/v1/config-assistant", { method: "DELETE", headers, body: "{}" });
  } catch (e) {
    throw new ApiError(0, `cannot reach the daemon: ${errorText(e)}`);
  }
  if (!resp.ok) {
    let env: Envelope<unknown> | null = null;
    try {
      env = (await resp.json()) as Envelope<unknown>;
    } catch {
      // Non-JSON error body: fall through to the status line.
    }
    throw new ApiError(
      resp.status,
      envelopeErrorText(env?.error, `${resp.status} ${resp.statusText}`.trim()),
      envelopeErrorCode(env?.error),
    );
  }
}

// --- accounts (#3384/#3385) -------------------------------------------------
//
// An account is a DIRECTORY on the daemon host that an agent CLI treats as its
// home. Nothing below carries credential material in either direction, and
// nothing may be added that does: af points one variable at a directory and runs
// the agent's own login flow there. A design in which the browser POSTs a token
// to the daemon is out of scope by the epic's standing constraint (#3388).

/** Lists the accounts registered on the DAEMON's host with their logged-in
 *  state, plus the agents an account can be registered for.
 *
 *  `repoPath` is optional and sharpens ONE thing: `defaults`, which is a
 *  per-project fact even though the registry is not — `default_accounts` admits
 *  the machine-local per-project config layer, so which account a create here
 *  would use depends on which project "here" is (#3386). The registry view passes
 *  nothing and gets the global answer. */
export async function listAccounts(token: string, repoPath = ""): Promise<AccountsResponse> {
  const body = repoPath === "" ? {} : { repo_path: repoPath };
  const resp = await af<AccountsResponse>("ListAccounts", body, token);
  // resolved_agents must pass through untouched: the handoff pickers classify
  // targets by the agent the resolved command launches, and dropping the map
  // here would silently return them to enum semantics (#4430 review round 5).
  return { entries: resp?.entries ?? [], agents: resp?.agents ?? [], defaults: resp?.defaults ?? {}, resolved_agents: resp?.resolved_agents ?? {} };
}

/** Reads the daemon's per-agent usage/quota report (#2983): the same
 *  records→quota.Build read `af quota` makes, with the words rendered
 *  server-side — so this surface shows exactly what the CLI prints rather than
 *  re-deriving vocabulary from fields. */
export async function quotaReport(token: string): Promise<QuotaReportResponse> {
  const resp = await af<QuotaReportResponse>("QuotaReport", {}, token);
  return { agents: resp?.agents ?? [], warnings: resp?.warnings ?? [], accounts: resp?.accounts ?? [], mover: resp?.mover ?? "" };
}

/** Creates an account's credential directory without logging in. Idempotent.
 *
 *  Throws ApiError carrying the daemon's own refusal — the name rule, the
 *  case-collision rule, the agent roster — which the form shows verbatim rather
 *  than substituting its own wording, for the same reason config does. */
export async function registerAccount(agent: string, name: string, token: string): Promise<RegisterAccountResponse> {
  return af<RegisterAccountResponse>("RegisterAccount", { agent, name }, token);
}

/** Opens the agent's own login flow for an account in a tmux session on the
 *  daemon host, registering the account if it does not exist yet.
 *
 *  It returns as soon as the pane is running: the flow is an interactive OAuth or
 *  device-code step only a human can finish, so the caller streams the pane
 *  (accountLoginStreamEndpoint) rather than awaiting a result. */
export async function startAccountLogin(agent: string, name: string, token: string): Promise<AccountLoginResponse> {
  return af<AccountLoginResponse>("AccountLogin", { agent, name }, token);
}
