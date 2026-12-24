// The status-dot + title mapping for a sidebar row (#1592 Phase 5 PR3). It follows
// the TUI renderer, ui/tree/render.go, for how (Liveness, InFlightOp) become a state
// bucket and the [lost] / [deleting] / [limit] / [remote] / [model changed] title
// prefixes. The glyphs differ: the web rail has no state words, so an idle Ready
// row is blank and a working row draws a muted spinner. Adding a Liveness value
// forces a deliberate choice here, mirroring the TUI's TOTAL liveness switch
// (render.go:274-301).
//
// Shapes keep the low-contrast/color-blindness discipline: a spinner for
// Working, hollow for Dead, dashed for Lost, an archive for Archived, and a filled
// diamond for LimitReached (see styles.css .af-dot-*).

import {
  InFlightOp,
  Liveness,
  Status,
  type IdleReason,
  type PromptDeliveryStatus,
  type SessionData,
} from "./types.js";
import { formatDuration } from "./time.js";
import type { IconName } from "./icon.js";

/** The state bucket a row READS AS. Drives the .af-dot-<kind> CSS class. It is
 *  TOTAL over sessions, which makes it the key the status filter (filter.ts)
 *  partitions the rail by. */
export type DotKind = "ready" | "working" | "lost" | "dead" | "archived" | "limit";

export type RowKind = DotKind;

/** The operator-level vocabulary for scanning the rail. It deliberately groups the
 * daemon's finer mechanical reasons by the next action, while keeping Archived as a
 * separate inactive-history bucket outside the four live-work groups. */
export type OperatorKind = "attention" | "needs-you" | "working" | "waiting-limit" | "broken" | "archived";

/** Human labels shared by the rail rows and their filter. The visible words carry
 * the state independently of color, and stay sentence case per #3220. */
export const OPERATOR_KIND_LABELS: Record<OperatorKind, string> = {
  attention: "Needs attention",
  "needs-you": "Idle",
  working: "Working",
  "waiting-limit": "Waiting on a limit",
  broken: "Broken",
  archived: "Archived",
};

/** The one-word state labels, keyed by RowKind. Single source of truth: the row's
 *  own aria/title label (rowStatus) and the filter menu's checkbox labels both read
 *  this map, so the two surfaces cannot drift into calling the same state different
 *  things. Sentence case per the repo copy convention. */
export const ROW_KIND_LABELS: Record<RowKind, string> = {
  ready: "Ready",
  working: "Working",
  lost: "Lost",
  dead: "Dead",
  limit: "Limit reached",
  archived: "Archived",
};

/** A fully-resolved status descriptor for one row: the dot to draw and the
 *  human label (used for the row's aria/title so the state is legible to a
 *  screen reader, not only by color). */
export interface RowStatus {
  /** The icon to draw, or null for an idle Ready row, which shows no dot. */
  icon: IconName | null;
  kind: DotKind;
  /** Accessible one-word state label, e.g. "Ready", "Working", "Lost". */
  label: string;
}

const IDLE_REASON_LABELS: Record<IdleReason, string> = {
  "usage-limit": "usage limit",
  "process-exited": "process exited",
  "restore-gave-up": "restore gave up",
  "restore-waiting-on-environment": "restore waiting on environment",
  "recreate-pending": "recreate notice pending",
  "prompt-not-delivered": "prompt not delivered",
  "delivery-unconfirmed": "delivery unknown",
  "no-pane-change-since-delivery": "no change after delivery",
  "settled-after-pane-change": "pane changed",
};

/** Human row detail for the daemon's mechanical idle reason and last observed
 * pane churn. Unknown future values render nothing instead of being interpreted. */
export function idleReasonDetail(s: SessionData, now: Date = new Date()): string {
  const label = idleReasonLabel(s.idle_reason);
  if (!label) {
    return "";
  }
  let detail = label;
  if (s.idle_reason === "restore-gave-up" && s.lost_restore_failure) {
    const { attempts, error, kind } = s.lost_restore_failure;
    if (Number.isInteger(attempts) && attempts > 0 && error.trim() !== "") {
      // Mirror of session.LostRestoreFailure.Detail: a did-not-finish archive
      // row carries the honest sentence as its error, not a restore give-up
      // that never ran and not a refusal the rollback rows never saw (#7755).
      // A retired account swap is the same: its sentence is the error (#8498).
      if (kind === "archive-did-not-finish" || kind === "account-swap-did-not-finish") {
        detail = error;
      } else {
        const noun = attempts === 1 ? "attempt" : "attempts";
        detail = `restore gave up after ${attempts} ${noun}: ${error}`;
      }
    }
  }
  // Mirror of session.LostRestoreWait.Detail — the wait names the error that
  // armed it until a restore attempt or a structural failure retires it.
  if (s.idle_reason === "restore-waiting-on-environment" && s.lost_restore_wait) {
    const { attempts, error } = s.lost_restore_wait;
    if (Number.isInteger(attempts) && attempts > 0 && error.trim() !== "") {
      const noun = attempts === 1 ? "environmental failure" : "environmental failures";
      detail = `restore is waiting on the environment (${attempts} ${noun}): ${error}`;
    }
  }
  if (s.last_pane_churn_at) {
    const churn = new Date(s.last_pane_churn_at);
    if (!Number.isNaN(churn.getTime())) {
      const age = `${formatPaneChurnAge(churn, now)} ago`;
      detail += s.idle_reason === "settled-after-pane-change" ? ` · ${age}` : ` · pane changed ${age}`;
    }
  }
  return detail;
}

function idleReasonLabel(reason: IdleReason | undefined): string {
  return reason ? (IDLE_REASON_LABELS as Partial<Record<string, string>>)[reason] ?? "" : "";
}

/** Row detail for a live remote-probe outage (#5571 W1.3): static text, never
 *  an animated indicator, mirroring the TUI's "unreachable <age> · <err>"
 *  (render.go). It outranks the idle detail — the outage is why every other
 *  fact on the row may be stale. Returns "" when the pair is incomplete, so a
 *  malformed projection renders nothing rather than half a claim. */
export function unreachableDetail(s: SessionData, now: Date = new Date()): string {
  const u = s.unreachable;
  if (!u?.since || !u.error) {
    return "";
  }
  const since = new Date(u.since);
  if (Number.isNaN(since.getTime())) {
    return "";
  }
  return `unreachable ${formatPaneChurnAge(since, now)} ago · ${u.error}`;
}

/** Row detail for a deliberately suspended remote-hook session (#5571 W11):
 *  static text like the outage detail, mirroring the TUI's "paused <age> ago ·
 *  <reason>" / "resuming paused sandbox" (render.go). It outranks the idle
 *  detail — the pause is why nothing on the row moves. Returns "" when the
 *  marker is absent or its timestamp malformed, so a half-projection renders
 *  nothing rather than a claim. */
export function pausedDetail(s: SessionData, now: Date = new Date()): string {
  const p = s.paused;
  if (!p) {
    return "";
  }
  if (s.resuming) {
    return "resuming paused sandbox";
  }
  const since = p.since ? new Date(p.since) : null;
  if (!since || Number.isNaN(since.getTime())) {
    return "";
  }
  const reason = p.reason?.trim() ?? "";
  return reason === ""
    ? `paused ${formatPaneChurnAge(since, now)} ago`
    : `paused ${formatPaneChurnAge(since, now)} ago · ${reason}`;
}

/** Row detail for an off-box session whose post_worktree_commands are still
 *  running (#5571 W2.6), mirroring the TUI's "setup running <age> · <last
 *  output line>" (render.go). Returns "" when absent or malformed. */
export function setupRunningDetail(s: SessionData, now: Date = new Date()): string {
  const since = s.setup_running?.since ? new Date(s.setup_running.since) : null;
  if (!since || Number.isNaN(since.getTime())) {
    return "";
  }
  const last = s.setup_running?.output?.at(-1) ?? "";
  const lead = `setup running ${formatPaneChurnAge(since, now)}`;
  return last === "" ? lead : `${lead} · ${last}`;
}

/** True for a committed kill that has not finished and has no op running on it. Its
 *  own state stands in for the liveness it outdates (#8381), as in render.go. */
export function isKillPending(s: SessionData): boolean {
  return s.user_killed === true && !hasInFlightOp(s);
}

/** Row detail for a pending kill: how it is going, the way out, the last cause.
 *  Mirrors session.KillPendingData.Summary and the TUI's killPendingDetail. */
export function killPendingDetail(s: SessionData, now: Date = new Date()): string {
  if (!isKillPending(s)) {
    return "";
  }
  const k = s.kill_pending ?? {};
  const since = k.since ? new Date(k.since) : null;
  const age = since && !Number.isNaN(since.getTime()) ? formatPaneChurnAge(since, now) : "";
  const failures = k.failures ?? 0;
  if (failures <= 0) {
    return age === "" ? "kill pending" : `kill pending for ${age}`;
  }
  const lead =
    k.state === "failing" ? "kill keeps failing" : k.state === "stopped" ? "kill stopped" : "kill retrying";
  const attempts = `${failures} failed ${failures === 1 ? "attempt" : "attempts"}${age === "" ? "" : ` in ${age}`}`;
  return [lead, attempts, k.remedy ?? "", k.last_cause ?? ""].filter((part) => part !== "").join(" · ");
}

function formatPaneChurnAge(churn: Date, now: Date): string {
  return formatDuration(now.getTime() - churn.getTime());
}

const DEAD_ICON: IconName = "circle";
const LOST_ICON: IconName = "circle-dashed";
const ARCHIVED_ICON: IconName = "archive";
const LIMIT_ICON: IconName = "diamond";

const WORKING: RowStatus = { icon: "loader-circle", kind: "working", label: ROW_KIND_LABELS.working };

/**
 * Resolves a session's status dot from its two axes: any in-flight op is a
 * working/busy state; otherwise the liveness picks the dot. Falls back to the legacy `status` int only when `liveness`
 * is absent (a pre-#1195 record — never emitted by the daemon's live Snapshot, but
 * handled so a stray zero renders as working, matching render.go's LivenessUnset arm).
 */
export function rowStatus(s: SessionData): RowStatus {
  const op = s.in_flight_op ?? InFlightOp.None;
  // The [deleting] title prefix (rowTitleParts) distinguishes kill/archive.
  if (op !== InFlightOp.None) {
    return WORKING;
  }
  if (isKillPending(s) && !isArchived(s)) {
    return { icon: DEAD_ICON, kind: "dead", label: "Kill pending" };
  }
  return dotForLiveness(livenessOf(s));
}

export function isWorking(s: SessionData): boolean {
  return rowStatus(s).kind === "working";
}

/** True while ANY client-visible op is in flight (create, kill, archive, restore,
 * replace, respawn). Every one of them either has no live pane yet or is about to
 * end the current one — with one exception, isRestoringLiveSession, where the
 * op respawns only the agent tab while sibling tabs stay live — so a row
 * carrying one is not a place to open or stay bound to. One predicate rather
 * than a list, so a new op is fenced by default (#6104). */
export function hasInFlightOp(s: SessionData): boolean {
  return (s.in_flight_op ?? InFlightOp.None) !== InFlightOp.None;
}

/** True while a restore runs on a session that was LIVE — liveness Lost or
 * Dead, so an Archived row's restore (the shelved-record case, nothing under
 * it live) does not qualify. The restore respawns only the agent tab while
 * its sibling tabs keep their own live tmux sessions, and the daemon keeps
 * every tab's PTY broker — and each stream already attached to it — across
 * the respawn (resetBrokerCaptures, #1682). Treating such a row as
 * unopenable is what tore a live shell pane down mid-keystroke and swallowed
 * the input typed into it (#8053), so the web keeps the row openable: the
 * bound panes — and the keyboard routed to them — survive the op. The
 * lifecycle verbs still stay withheld; the op fence keeps refusing the
 * competing archive/restore mutation lifecycleActionFor exists to block. */
export function isRestoringLiveSession(s: SessionData): boolean {
  const lv = livenessOf(s);
  return (
    (s.in_flight_op ?? InFlightOp.None) === InFlightOp.Restoring &&
    (lv === Liveness.Lost || lv === Liveness.Dead)
  );
}

/** True only for the daemon-owned create operation. Unlike isWorking (which also
 * includes a running agent and every other in-flight operation), this is used to
 * keep a not-yet-attachable row inert until its completed projection arrives. */
export function isCreating(s: SessionData): boolean {
  return (s.in_flight_op ?? InFlightOp.None) === InFlightOp.Creating;
}

/**
 * The state bucket a row READS AS, the key the rail's status filter partitions by
 * (filter.ts). Deliberately derived from rowStatus — the DISPLAYED status — and not
 * from the raw liveness, because the two genuinely differ: a session with an
 * in-flight op renders as Working whatever its liveness is. Filtering on
 * liveness would hide a row the user is looking at and reveal one they are not — the filter must
 * partition by what the eye sees, so it stays the single mapping in rowStatus.
 */
export function rowKind(s: SessionData): RowKind {
  return rowStatus(s).kind;
}

/** Groups liveness + idle_reason by what the operator should do next.
 *
 * In-flight work wins over stale evidence because rowStatus applies that daemon
 * overlay first. A positive non-delivery result is broken even though its process
 * is Ready; uncertainty remains Needs you rather than being mislabeled as failure.
 * Unknown future idle reasons fall back to the mechanically established liveness. */
export function operatorKind(s: SessionData): OperatorKind {
  const displayed = rowKind(s);
  if (hasAttention(s)) {
    return "attention";
  }
  if (displayed === "working") {
    return "working";
  }
  if (displayed === "archived") {
    return "archived";
  }
  if (displayed === "limit" || s.idle_reason === "usage-limit") {
    return "waiting-limit";
  }
  if (
    displayed === "lost" ||
    displayed === "dead" ||
    s.idle_reason === "process-exited" ||
    s.idle_reason === "prompt-not-delivered"
  ) {
    return "broken";
  }
  return "needs-you";
}

/** True when the agent asked for the user and the row is still live. The daemon
 * clears the request on Lost/Dead/Archived; this guard keeps a stale projection
 * from painting it over those glyphs. An open `af ask` question counts too. */
export function hasAttention(s: SessionData): boolean {
  if (!s.attention && !s.open_question) {
    return false;
  }
  const kind = rowKind(s);
  return kind === "ready" || kind === "working";
}

/** How many sessions OTHER than `selectedId` are asking for the user. The
 * selected session already shows its own chip; this is what a phone with the
 * rail drawer closed cannot otherwise see (#6405). */
export function otherAttentionCount(sessions: readonly SessionData[], selectedId: string | null): number {
  return sessions.filter(s => s.id !== selectedId && hasAttention(s)).length;
}

/** "1 session needs attention" / "3 sessions need attention", or "" for none. */
export function attentionWords(count: number): string {
  if (count <= 0) return "";
  return count === 1 ? "1 session needs attention" : `${count} sessions need attention`;
}

/** The reason the agent gave with its attention request, else the open question's
 *  summary, trimmed, or "". */
export function attentionReason(s: SessionData): string {
  if (!hasAttention(s)) return "";
  const reason = (s.attention?.reason ?? "").trim();
  return reason !== "" ? reason : (s.open_question?.summary ?? "").trim();
}

export type GlyphKind = DotKind | "attention";

/** The glyph a rail row draws. An idle Ready row is blank, except when its idle
 * reason makes it Broken or Waiting on a limit: the rail has no state words, so
 * the glyph must carry that. */
export function rowDot(s: SessionData): { icon: IconName; kind: GlyphKind } | null {
  if (hasAttention(s)) {
    return { icon: "circle", kind: "attention" };
  }
  const status = rowStatus(s);
  if (status.kind !== "ready") {
    return status.icon ? { icon: status.icon, kind: status.kind } : null;
  }
  switch (operatorKind(s)) {
    case "broken":
      return { icon: DEAD_ICON, kind: "dead" };
    case "waiting-limit":
      return { icon: LIMIT_ICON, kind: "limit" };
    default:
      return null;
  }
}

/** The daemon always emits `liveness`; this only guards a pre-#1195 record by
 *  deriving it from the legacy `status` int (session.LivenessForStatus). */
function livenessOf(s: SessionData): number {
  const lv = s.liveness ?? Liveness.Unset;
  if (lv !== Liveness.Unset) {
    return lv;
  }
  switch (s.status) {
    case Status.Ready:
      return Liveness.Ready;
    case Status.Dead:
      return Liveness.Dead;
    case Status.Lost:
      return Liveness.Lost;
    case Status.Archived:
      return Liveness.Archived;
    // Running and the transient values (Loading/Deleting, which never persist)
    // fall through to the working dot, matching render.go's LivenessUnset arm.
    default:
      return Liveness.Running;
  }
}

/** The TOTAL liveness→dot switch, one arm per value (render.go:284-301). */
function dotForLiveness(lv: number): RowStatus {
  switch (lv) {
    case Liveness.Ready:
      return { icon: null, kind: "ready", label: ROW_KIND_LABELS.ready };
    case Liveness.Lost:
      return { icon: LOST_ICON, kind: "lost", label: ROW_KIND_LABELS.lost };
    case Liveness.Dead:
      return { icon: DEAD_ICON, kind: "dead", label: ROW_KIND_LABELS.dead };
    case Liveness.Archived:
      return { icon: ARCHIVED_ICON, kind: "archived", label: ROW_KIND_LABELS.archived };
    case Liveness.LimitReached:
      return { icon: LIMIT_ICON, kind: "limit", label: ROW_KIND_LABELS.limit };
    // LiveRunning and LivenessUnset both render as working (render.go:285, 297).
    case Liveness.Running:
    case Liveness.Unset:
    default:
      return WORKING;
  }
}

/** True when the row is an archived session (dimmed, no text prefix — the archive
 *  icon and dimming already convey it), mirroring render.go:335. */
export function isArchived(s: SessionData): boolean {
  return livenessOf(s) === Liveness.Archived;
}

/** True when the session is parked at a usage-limit wall — the state the diamond
 *  and the "[limit] resets …" title prefix already render.
 *
 *  It gates the Retry action (#1934), mirroring the TUI, which advertises `c` only
 *  when the selected session is actually limit-blocked (ui/menu.go) and refuses it
 *  with an explanatory error otherwise (app/handle_actions.go handleLimitRetry).
 *  Reading the liveness rather than the mere presence of `limit_reset_at` is the
 *  point: a session can be limit-blocked with no parsed reset time yet, and a
 *  resumed one keeps its stale reset timestamp in the projection.
 *
 *  An in-flight operation withholds it (#2997). A resume already running keeps the
 *  row LiveLimitReached by design — its fence preserves liveness — so liveness alone
 *  would advertise a Retry the daemon then refuses as busy.
 *
 *  This gates the action. It is NOT the whole story for display, and an earlier
 *  version of this note claimed otherwise: rowStatus above returns WORKING for any
 *  in-flight op, so a respawning row shows the working circle and isWorking() counts it as
 *  working (project.ts). Only the "[limit] resets …" prefix from rowTitleParts survives,
 *  because that arm keys on liveness. Consistent with every other op. */
export function isLimitReached(s: SessionData): boolean {
  return (
    livenessOf(s) === Liveness.LimitReached &&
    (s.in_flight_op ?? InFlightOp.None) === InFlightOp.None
  );
}

/** True when the row's liveness is the limit wall — INCLUDING under a parked
 * handoff fence, which isLimitReached deliberately excludes. The queued-
 * transfer label needs the wall itself, not the fence-free badge shape
 * (#6928 review MED). */
export function hasLimitWallLiveness(s: SessionData): boolean {
  return livenessOf(s) === Liveness.LimitReached;
}

/** True when an operator must inspect the pane before explicitly retrying a
 * manual handoff mission whose first submission may already have landed. The
 * verdict is transaction-scoped; session-wide prompt evidence may describe a
 * later, unrelated delivery.
 *
 * Mirrors session.Instance.CanRetryPendingManualAccountSwapDelivery: the
 * limit wall admits because the daemon's manual-swap resume re-pastes the
 * mission, and startup-unknown admits at the same live livenesses because the
 * committed-swap bypass resends past the startup gate — the marker
 * suppresses only automatic retries, and the explicit retry IS the
 * inspection it waits for. Dead liveness states still refuse: the daemon
 * will not act on them. */
export function isPendingManualHandoffDeliveryUnconfirmed(s: SessionData): boolean {
  const pending = s.pending_account_swap;
  const liveness = livenessOf(s);
  return (
    (s.in_flight_op ?? InFlightOp.None) === InFlightOp.None &&
    s.user_killed !== true &&
    (liveness === Liveness.Running || liveness === Liveness.Ready || liveness === Liveness.LimitReached) &&
    pending?.manual === true &&
    pending.replacement_panes_started === true &&
    pending.mission_delivery_status !== undefined &&
    pending.mission_delivery_status !== "not-delivered"
  );
}

/** True when a mission verdict leaves it unknown whether the mission landed.
 * The one list of those verdicts on this side; mirrors
 * session.ambiguousHandoffDelivery. */
function ambiguousHandoffDelivery(status: PromptDeliveryStatus | undefined): boolean {
  return status === "sent-unverified" || status === "could-not-confirm";
}

/** True when an operator may retire a pending mission on the attestation that
 * it already landed (#4429): any ambiguous verdict, plus a recorded delivery
 * whose settle a crash interrupted. Mirrors session.confirmableHandoffDelivery. */
function confirmableHandoffDelivery(status: PromptDeliveryStatus | undefined): boolean {
  return ambiguousHandoffDelivery(status) || status === "delivered";
}

/** True when an agent-only handoff has a known incoming pane whose mission
 * submission was ambiguous. The operator may inspect that pane and explicitly
 * override the replay fence; positive non-delivery stays owned by automation.
 *
 * A startup-unknown row DOES admit the explicit retry (#4429): the daemon
 * probes the pane first and restores the runtime binding only if it answers,
 * then runs readiness and the send; a pane that does not answer refuses the
 * retry. Dead liveness states still refuse: restore owns a runtime that no
 * longer exists. A startup-unknown row parked at its limit wall stays IN too
 * — the admission is deliberately wide because the daemon routes on it —
 * but its retry transfers the mission into the stored Prompt for the
 * scheduled limit retry rather than submitting: nothing is sent and nothing
 * is restarted, which is why the web labels that shape "Queue for limit
 * resume" instead of "Retry handoff" (#6928 review MED).
 * Mirrors session.Instance.CanRetryPendingHandoffMissionDelivery. */
export function isPendingAgentHandoffDeliveryUnconfirmed(s: SessionData): boolean {
  const liveness = livenessOf(s);
  const status = s.pending_handoff_delivery_status;
  const op = s.in_flight_op ?? InFlightOp.None;
  const dead =
    liveness === Liveness.Lost || liveness === Liveness.Dead || liveness === Liveness.Archived;
  return (
    s.pending_handoff_mission !== undefined &&
    s.pending_handoff_mission !== "" &&
    ambiguousHandoffDelivery(status) &&
    s.user_killed !== true &&
    !dead &&
    // Mirrors CanRetryPendingHandoffMissionDelivery: ADMISSION, not
    // presentation — the daemon routes on this shape, and its limit arm
    // transfers a startup-unknown-at-the-wall mission to scheduled retry
    // rather than refusing it (#6928 review). The resend-vs-resume label
    // split lives in the TUI picker; the web offers the retry the daemon
    // admits.
    (liveness === Liveness.Running || liveness === Liveness.Ready ||
      s.startup_state_unknown === true) &&
    (op === InFlightOp.None || op === InFlightOp.Replacing)
  );
}

/** True when the operator can attest the agent handoff's pending mission
 * already landed and retire it WITHOUT a resend (#4429) — the "mark delivered"
 * exit for an ambiguous verdict, and the supported way out of a startup-unknown
 * wedge. A delivered verdict is included: it is the crash window between a
 * confirmed send and its clearing settle. Not-delivered belongs to automatic
 * recovery; dead liveness belongs to restore. Mirrors
 * session.Instance.CanConfirmPendingHandoffDelivery. */
export function isPendingAgentHandoffDeliveryConfirmable(s: SessionData): boolean {
  const liveness = livenessOf(s);
  const status = s.pending_handoff_delivery_status;
  const op = s.in_flight_op ?? InFlightOp.None;
  const dead =
    liveness === Liveness.Lost || liveness === Liveness.Dead || liveness === Liveness.Archived;
  return (
    s.pending_handoff_mission !== undefined &&
    s.pending_handoff_mission !== "" &&
    confirmableHandoffDelivery(status) &&
    s.user_killed !== true &&
    !dead &&
    (op === InFlightOp.None || op === InFlightOp.Replacing) &&
    (s.startup_state_unknown === true ||
      liveness === Liveness.Running ||
      liveness === Liveness.Ready ||
      liveness === Liveness.LimitReached)
  );
}

/** True when an account swap's pending mission can be retired on the
 * operator's attestation that it already landed — the account-swap half of
 * #4429's confirm verb, for a swap of either kind (#6767). Unlike the retry
 * gate this admits startup-unknown and an orphaned respawn fence: the daemon
 * probes the pane before honoring the attestation. Mirrors
 * session.Instance.CanConfirmPendingAccountSwapDelivery. */
export function isPendingSwapDeliveryConfirmable(s: SessionData): boolean {
  const pending = s.pending_account_swap;
  const liveness = livenessOf(s);
  const op = s.in_flight_op ?? InFlightOp.None;
  const dead =
    liveness === Liveness.Lost || liveness === Liveness.Dead || liveness === Liveness.Archived;
  const status = pending?.mission_delivery_status;
  return (
    pending !== undefined &&
    pending !== null &&
    pending.replacement_panes_started === true &&
    confirmableHandoffDelivery(status) &&
    s.user_killed !== true &&
    !dead &&
    (op === InFlightOp.None || op === InFlightOp.Respawning) &&
    (s.startup_state_unknown === true ||
      liveness === Liveness.Running ||
      liveness === Liveness.Ready ||
      liveness === Liveness.LimitReached)
  );
}

/** True when this session's agent can be handed off to a different one in place
 *  (#2013) — the state that gates the Handoff action, mirroring the TUI, which
 *  advertises `F` only for a handoff-capable selection (app/handle_handoff.go) and
 *  refuses it with an explanatory error otherwise.
 *
 *  Reads the daemon-projected `can_handoff` decision (a local-worktree session in a
 *  runtime state that admits the swap) rather than re-deriving it from
 *  backend_type/liveness here: a second copy of the handoff rule in the browser is
 *  how the picker's "who can be replaced" drifts from the daemon's same-agent guard.
 *  Fails closed — `=== true`, so an older daemon that omits the field offers nothing. */
export function canHandoff(s: SessionData): boolean {
  return s.can_handoff === true;
}

/** True when the Handoff action is offered at all: an agent swap, or the move
 *  back from a hook sandbox the daemon projects (#8656) — a hook session cannot
 *  swap its agent, but it can move. */
export function handoffActionVisible(s: SessionData): boolean {
  return canHandoff(s) || s.move_to === "local";
}

/** True when the session's Proposal action is reachable — the gate for the
 *  start/attach/detach modal (#6753). The daemon owns the verb-level rules and
 *  states them in one place: start/attach refuse a session whose workspace is
 *  off-box (refuseOffBox, proposal/service.go — the agent inside a docker/ssh/
 *  sandbox workspace cannot open the proposal docs, which live on the daemon
 *  host). isOffBoxWorkspace is the web's projected equivalent of that check,
 *  so the button hides exactly where the primary verbs would refuse rather
 *  than re-deriving the rule. The other half the client can pre-answer is
 *  archival: an archived session is not loaded, so the session_id lookup
 *  cannot resolve. Everything else — a taken slug, a dead tmux, a tab that
 *  fails to open — the daemon answers itself and the modal shows verbatim. */
export function canProposal(s: SessionData): boolean {
  return !isArchived(s) && !isOffBoxWorkspace(s);
}


/**
 * The rail's session comparator, a line-for-line mirror of the TUI sidebar
 * (ui/sidebar_model.go partitionByArchived, #1605; ui/store/order.go
 * LessInstanceOrder, #1144): live rows first, then the archived group last.
 * The two dated groups order OPPOSITELY —
 * live rows are oldest-created first (the projection's stable order), while
 * archived rows are NEWEST-created first, so the archive reads as a
 * most-recent-on-top history, the inverse of the live tree (#1605). Title breaks
 * a created_at tie in BOTH groups so the order is total and never jitters. Shared
 * by the sessions rail (ui.ts orderedSessions) and the project switcher
 * (project.ts) so the two surfaces can never diverge on order (#1674 PR3 review:
 * the web must sort archived desc like the TUI, not asc).
 */
export function compareSessionsForRail(a: SessionData, b: SessionData): number {
  const aArchived = isArchived(a);
  const aa = aArchived ? 1 : 0;
  const bb = isArchived(b) ? 1 : 0;
  if (aa !== bb) {
    return aa - bb;
  }
  const at = a.created_at ?? "";
  const bt = b.created_at ?? "";
  if (at !== bt) {
    const asc = at < bt ? -1 : 1;
    // Live: oldest-first (asc). Archived: newest-first (desc), matching the TUI.
    return aArchived ? -asc : asc;
  }
  return a.title < b.title ? -1 : a.title > b.title ? 1 : 0;
}

/** The backend types whose workspace lives off-box (session/archive_sandbox.go
 *  backendKindForType: docker, ssh, "sandbox", and "remote" — the hook runtime).
 *  None of them can service tab management: every Add*Tab path needs a
 *  daemon-side git worktree they do not have, so the daemon's
 *  Capabilities().TabManagement is false for all four (#1874).
 *
 *  This list is the ONE place the web names backend types. It exists only because
 *  the session envelope carries `backend_type` but not the daemon's capability
 *  bits — the honest fix is to serialize the capability so no client re-derives
 *  it (see #1874). Until then, a NEW off-box runtime must be added here, which is
 *  what ui.test.ts pins. */
const OFF_BOX_BACKENDS = new Set(["docker", "ssh", "sandbox", "remote"]);

/** The existing backend-type fallback for off-box workspace ownership. */
export function isOffBoxWorkspace(s: Pick<SessionData, "backend_type">): boolean {
  return OFF_BOX_BACKENDS.has(s.backend_type ?? "local");
}

/** One prefix of a rail row's title. `reset` marks the "resets <t> " half of the
 *  limit badge, which gives way before any bracketed badge text (#8712). */
export interface RowTitlePart {
  text: string;
  reset?: boolean;
}

/**
 * The row title's prefixes, outermost first, and the bare name: the same prefixes
 * the TUI prepends (render.go:400-465), in the same precedence for ordinary status
 * prefixes, with the orthogonal model diagnostic outermost. Archived rows carry NO
 * word prefix (render.go:423-434) — the glyph + dimming say it, and an 11-char
 * prefix would eat the title cell. The rail renders the prefixes and the name as
 * separate elements so CSS shrinks the prefixes first and the name keeps its share
 * (#8712, the TUI's fitNameAndBadge).
 */
export function rowTitleParts(s: SessionData): { prefixes: RowTitlePart[]; name: string } {
  const lv = livenessOf(s);
  const op = s.in_flight_op ?? InFlightOp.None;
  const killPending = isKillPending(s);
  const prefixes: RowTitlePart[] = [];
  const add = (text: string, reset = false) => prefixes.unshift(reset ? { text, reset } : { text });
  if (isOffBoxWorkspace(s)) {
    add("[remote] ");
  }
  if (lv === Liveness.Lost && !killPending) {
    add("[lost] ");
  }
  if (op === InFlightOp.Killing || op === InFlightOp.Archiving) {
    add("[deleting] ");
  }
  if (lv === Liveness.LimitReached && !killPending) {
    const reset = limitResetText(s);
    if (reset !== "") {
      add(`resets ${reset} `, true);
    }
    add("[limit] ");
  }
  if (archiveWarningText(s) !== "") {
    add("[archive incomplete] ");
  }
  // Mirroring render.go: the outage marker is static text and sits just inside
  // [model changed]; only a complete since/error pair earns it.
  if (s.unreachable?.since && s.unreachable?.error && !killPending) {
    add("[unreachable] ");
  }
  // Same slot, same static-text rule (#5571 W11): [resuming] wins while the
  // wake is in flight so the row says which way the state is moving.
  if (s.paused && !killPending) {
    add(s.resuming ? "[resuming] " : "[paused] ");
  }
  if (killPending) {
    add("[kill pending] ");
  }
  if (s.model_change) {
    add("[model changed] ");
  }
  return { prefixes, name: s.title };
}

/** The daemon-projected, bounded incomplete-archive notice. Keeping the trim in
 * one helper means the rail badge and the persistent pane banner cannot disagree
 * about whether a warning exists. */
export function archiveWarningText(s: SessionData): string {
  return s.archive_warning?.trim() ?? "";
}

/** The cross-surface phrase every surface renders before the reason a session
 *  has no af callback (#5571 W3.1) — kept as one exported constant so the rail
 *  banner, the row tooltip and the backend picker can never spell it three ways.
 *  Mirrors session.CallbackUnavailablePrefix. */
export const CALLBACK_UNAVAILABLE_PREFIX = "af callback unavailable: ";

/** The daemon-projected callback-absence reason, rendered under the shared
 *  prefix. "" means callback was delivered (or the backend injects none). */
export function callbackUnavailableText(s: SessionData): string {
  const reason = s.callback_unavailable?.trim() ?? "";
  return reason === "" ? "" : CALLBACK_UNAVAILABLE_PREFIX + reason;
}

/** The cross-surface phrase every surface renders before the list of declared
 *  agent-config files af could not place (#6337) — kept as one exported
 *  constant so the rail banner and the row tooltip can never spell it two
 *  ways. Mirrors session.AgentConfigSkippedPrefix. */
export const AGENT_CONFIG_SKIPPED_PREFIX = "af agent config skipped: ";

/** The daemon-projected skipped agent-config entries, joined under the shared
 *  prefix the way the TUI row renders them. "" means every declared file
 *  landed (or none applied). */
export function agentConfigSkippedText(s: SessionData): string {
  const entries = (s.agent_config_skipped ?? [])
    .map((entry) => entry.trim())
    .filter((entry) => entry !== "");
  return entries.length === 0 ? "" : AGENT_CONFIG_SKIPPED_PREFIX + entries.join("; ");
}

/** The cross-surface phrase every surface renders before a session's
 *  setup-hook failure note (#6667) — kept as one exported constant so the rail
 *  banner and the row tooltip can never spell it two ways. Mirrors
 *  session.SetupHookFailedPrefix. */
export const SETUP_HOOK_FAILED_PREFIX = "af setup hook failed: ";

/** The daemon-projected setup-hook failure note, rendered under the shared
 *  prefix. "" means the hook ran clean (or the session has none). */
export function setupHookFailedText(s: SessionData): string {
  const note = s.setup_hook_failed?.trim() ?? "";
  return note === "" ? "" : SETUP_HOOK_FAILED_PREFIX + note;
}

/** The cross-surface phrase every surface renders before the credential
 *  broker's verdict on a session's synced account (#8340). The verdict starts
 *  with its own label, so the line reads "af account refresh failed: …".
 *  Mirrors session.AccountRefreshPrefix. */
export const ACCOUNT_REFRESH_PREFIX = "af account ";

/** The daemon-projected broker verdict, rendered under the shared prefix. ""
 *  means the account refreshes cleanly (or the session has none the daemon
 *  refreshes). */
export function accountRefreshText(s: SessionData): string {
  const note = s.account_refresh?.trim() ?? "";
  return note === "" ? "" : ACCOUNT_REFRESH_PREFIX + note;
}

/** Every session-level notice the persistent pane banner carries — the
 *  incomplete-archive warning, the callback-absence advisory, the skipped
 *  agent-config list, the setup-hook failure note, and the account-refresh
 *  verdict — joined so a row carrying several cannot drop one. "" means there
 *  is nothing to show. */
export function sessionWarningText(s: SessionData): string {
  return [
    archiveWarningText(s),
    callbackUnavailableText(s),
    agentConfigSkippedText(s),
    setupHookFailedText(s),
    accountRefreshText(s),
  ]
    .filter((t) => t !== "")
    .join(" · ");
}


/** Mirrors ui/tree/render.go:limitBadgePrefix: the reset time when one is known
 *  (the badge reads "[limit] resets <t> "), else "" (a bare "[limit] "). */
function limitResetText(s: SessionData): string {
  if (!s.limit_reset_at) {
    return "";
  }
  const reset = new Date(s.limit_reset_at);
  if (Number.isNaN(reset.getTime())) {
    return "";
  }
  return formatLimitReset(reset, new Date());
}

/**
 * Mirrors ui/tree/render.go:formatLimitReset: a bare hour like "3pm" on the hour,
 * "3:04pm" otherwise, prefixed with the month/day ("Jul 6 3pm") when the reset is
 * not today, rendered in the viewer's local zone.
 */
function formatLimitReset(reset: Date, now: Date): string {
  const h12 = ((reset.getHours() + 11) % 12) + 1;
  const ampm = reset.getHours() < 12 ? "am" : "pm";
  const min = reset.getMinutes();
  const clock = min === 0 ? `${h12}${ampm}` : `${h12}:${String(min).padStart(2, "0")}${ampm}`;
  const sameDay =
    reset.getFullYear() === now.getFullYear() &&
    reset.getMonth() === now.getMonth() &&
    reset.getDate() === now.getDate();
  if (sameDay) {
    return clock;
  }
  const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  return `${months[reset.getMonth()]} ${reset.getDate()} ${clock}`;
}

/** One word for a narrow rail row: the host's name, else the runtime type; empty
 *  for a local session or a daemon that projects no placement. Mirrors Go
 *  PlacementData.Short. */
export function placementShort(s: SessionData): string {
  const p = s.placement;
  if (!p || p.kind !== "remote") return "";
  return p.host || p.backend || "";
}

/** The full one-line place for a detail view. Mirrors Go PlacementData.Detail. */
export function placementDetail(s: SessionData): string {
  const p = s.placement;
  if (!p) return "";
  const parts: string[] = [];
  if (p.kind === "remote") {
    parts.push(placementShort(s));
    if (p.host && p.backend) parts.push(p.backend);
  } else {
    parts.push("local");
  }
  if (p.location) parts.push(p.location);
  return parts.filter(Boolean).join(" · ");
}
