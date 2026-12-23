import { formatTime } from "./time.js";
import { actionsDisclosure } from "./components.js";
import { recoveryScreen } from "./recovery.js";
// The TASKS view of the web client (#1592 Phase 5 PR8): the browser analogue of the
// TUI's automations / task pane (ui/task_pane.go, ui/automations.go). It lists the
// scheduled tasks the daemon owns — name, cron/watch trigger, enabled, target
// session, last-run + status — and drives their lifecycle from the browser: add,
// enable/disable (UpdateTask), trigger-now (TriggerTask), and remove (RemoveTask).
//
// Every row-level MUTATION keys off the task's globally-unique `id`, never its
// (optional, non-unique) name — the api layer's requireTaskID fails a missing id
// closed, so this view only ever hands the daemon a real target (#1592 PR8, the
// #1678 id-scoping class). The daemon is the single writer (#1029 PR3): these
// callbacks POST the RPC and let the refreshed ListTasks / task.* event update the
// list, so the pane holds no source of truth of its own.
//
// It is patched in place like the rest of the shell and CSP-safe (createElement +
// addEventListener via the shared h() helper, no innerHTML with markup).
//
// The task form's cron field is the friendly schedule PICKER (#2057 phase 2, the
// browser twin of ui/schedule_picker.go): a schedule type plus its contextual
// inputs, generating the cron underneath. Cron is still the stored/wire format —
// only the input UX changed — and the raw expression stays reachable as the
// picker's Custom type.

import { h } from "./dom.js";
import { asForm, field, modalChrome, type ModalHandle, projectLabel } from "./modals.js";
import { icon, type IconName } from "./icon.js";
import { PROGRAM_REPO_DEFAULT, type ProgramCatalog, type ProgramChoice, programChoices } from "./programs.js";
import { SCHEDULE_TYPE_OPTIONS, type Schedule, type ScheduleType, cron as scheduleCron, cronEquivalent, describe as scheduleDescribe, parseCron, previewIsRedundant } from "./schedule.js";
import type { HostOption } from "./backends.js";
import type { OnCompleteOption, TaskData } from "./types.js";
import { listToken, rebuildKeepingScroll } from "./scrollkeep.js";

/** The add-task form's inputs (a subset of task.Task the browser fills; the daemon
 *  re-validates). Exactly one of cron / watchCmd is meaningful, per `trigger`;
 *  "none" — offered only by the edit form — submits both empty so a triggerless
 *  task stays triggerless instead of gaining the picker's default cron (#8128). */
export interface AddTaskInput {
  name: string;
  projectPath: string;
  trigger: "cron" | "watch" | "none";
  cron: string;
  watchCmd: string;
  prompt: string;
  targetSession: string;
  /** The target-session field's RAW (untrimmed) value as it stood in the form at
   *  submit. Only the edit form reads this: `patchedTargetSession` compares it
   *  against the stored bytes to tell an untouched verbatim-seeded save from an
   *  explicit whitespace retarget (the field is seeded VERBATIM but submit trims,
   *  so a trimmed-only comparison would also collapse " mysession " → "mysession"
   *  onto a no-op — CanonicalTargetSession preserves non-blank values
   *  byte-for-byte, so those are DISTINCT targets). Absent on hand-built inputs
   *  (tests) and unused by the add flow, which writes the trimmed `targetSession`
   *  directly via buildTask. */
  targetSessionRaw?: string;
  onComplete?: string;
  /** "" (the default, resolved per run), "mail" or "prompt" — how a run
   *  reaches the target. */
  deliver?: string;
  /** The watch-task concurrency cap, already parsed to the stored int: 0 for
   *  unlimited, and 0 when the submitted shape cannot carry one (#4180). */
  maxConcurrentRuns?: number;
  /** A listed host name, or "" for the repo's backend (#5571 W6.3). */
  host?: string;
  program: string;
}

/** The row-level actions the tasks pane invokes; index.ts owns the real behavior
 *  (the daemon RPC + list refresh). Each mutation is handed the whole task so the
 *  handler has its stable id and current state; the toggle turns that into a
 *  field-level `{ enabled }` patch (UpdateTask), never a full-struct write (#1700). */
export interface TaskActions {
  retry?: () => void;
  addProject?: () => void;
  /** Opens the add-task modal. */
  add(): void;
  /** Opens the edit modal seeded from this task; submits the changed fields via
   *  UpdateTask (the field-level patch, #1935). */
  edit(task: TaskData): void;
  /** Flips enabled via UpdateTask. Resolves true when the new value was applied. */
  toggle(task: TaskData): Promise<boolean>;
  /** Fires the task now via TriggerTask (enabled cron tasks only). */
  trigger(task: TaskData): void;
  /** Removes the task via RemoveTask. */
  remove(task: TaskData): void;
}

/** A random 8-char (4-byte) hex task id, matching task.GenerateID's shape and the
 *  [a-zA-Z0-9_-] id class (task.ValidateTaskID). Generated CLIENT-side because the
 *  daemon's AddTask validates a non-empty id on the incoming task (it does not mint
 *  one), exactly like the CLI's `af tasks add`. Web Crypto keeps it same-origin —
 *  no fetch, so the daemon's CSP holds. */
function genTaskId(): string {
  const b = new Uint8Array(4);
  crypto.getRandomValues(b);
  return [...b].map((x) => x.toString(16).padStart(2, "0")).join("");
}

/** (An unpicked host is "" — Go's omitempty zero — which the daemon stores as no
 *  host at all.)
 *
 *  Builds a task.Task from the add-form input: a fresh id + created_at, exactly one
 *  trigger set per `trigger`, and enabled=true (a new task is armed). The daemon
 *  re-validates the trigger/prompt/program contract (task.AddTask). */
export function buildTask(input: AddTaskInput): TaskData {
  return {
    id: genTaskId(),
    name: input.name,
    prompt: input.prompt,
    cron_expr: input.trigger === "cron" ? input.cron : "",
    watch_cmd: input.trigger === "watch" ? input.watchCmd : "",
    target_session: input.targetSession,
    on_complete: input.targetSession.trim() ? "" : input.onComplete ?? "",
    deliver: input.deliver ?? "",
    max_concurrent_runs:
      // Same shape gate as on_complete above: a cap the task cannot carry is
      // stored as 0 (unlimited), never a value ValidateTrigger refuses (#4180).
      capUnavailableReason(input.trigger, input.targetSession) === null ? input.maxConcurrentRuns ?? 0 : 0,
    host: (input.host ?? "").trim(),
    project_path: input.projectPath,
    program: input.program,
    enabled: true,
    created_at: new Date().toISOString(),
  };
}

/** The consequence line beside the delivery picker — the twin of
 *  task.DeliverHint. */
export function deliverHint(value: string): string {
  switch (value) {
    case "mail":
      return "Stores the prompt as af mail; the session is told to run af mail check once it is idle.";
    case "prompt":
      return "Types the prompt into the target session.";
  }
  return "Mailed when the target runs claude or codex, otherwise typed into it.";
}

/** Why a delivery choice cannot be saved, or null. Mail needs a session to
 *  wait in (task.validateDeliver). */
export function deliverRefusal(deliver: string, targetSession: string): string | null {
  return deliver === "mail" && targetSession.trim() === "" ? "Mail delivery needs a target session." : null;
}

/** Targeted tasks reuse a session, so a spawned-session policy cannot apply. */
export function onCompleteUnavailableReason(targetSession: string): string | null {
  return targetSession.trim() ? "Target session will be reused." : null;
}

/** The cron_expr value to send in an edit's UpdateTask patch, or `undefined` to
 *  leave the stored cron unchanged. Mirrors the TUI's trigger-preservation rule
 *  (#8242, the property commit 69db1703 states): an untouched re-save must not
 *  rewrite a non-canonical-but-equivalent stored spelling (leading zeros, dow 7,
 *  unsorted day list) — the picker canonicalizes while parseCron is lenient, so
 *  the stored bytes would otherwise be rewritten and a spurious cron_expr patch
 *  emitted. `generated` is the picker's canonical cron() (or "" when the trigger
 *  is not cron); `stored` is the task's loaded cron_expr.
 *
 *  - trigger !== "cron": the cron trigger is being shed (switched to watch/none).
 *    Clear it only when it was actually set; otherwise leave it (undefined).
 *  - trigger === "cron", stored empty: a brand-new cron; send the generated value.
 *  - trigger === "cron", stored equivalent to generated: leave the stored bytes.
 *  - trigger === "cron", genuinely changed: send the canonical regeneration. */
export function patchedCronExpr(
  trigger: "cron" | "watch" | "none",
  generated: string,
  stored: string,
): string | undefined {
  if (trigger !== "cron") {
    return stored.trim() === "" ? undefined : "";
  }
  if (stored.trim() === "") {
    return generated;
  }
  if (cronEquivalent(stored, generated)) {
    return undefined;
  }
  return generated;
}

/** The watch_cmd value to send in an edit's UpdateTask patch, or `undefined` to
 *  leave the stored command unchanged. The TUI twin of the same rule as
 *  patchedCronExpr: the form seeds the watch input verbatim but submit trims
 *  surrounding whitespace, so a stored WatchCmd with leading/trailing whitespace
 *  (legacy data, a hand-edited tasks.json) would otherwise be rewritten as a
 *  watch_cmd patch on an untouched save. `generated` is the submit-trimmed
 *  command (or "" when the trigger is not watch); `stored` is the task's loaded
 *  watch_cmd. */
export function patchedWatchCmd(
  trigger: "cron" | "watch" | "none",
  generated: string,
  stored: string,
): string | undefined {
  if (trigger !== "watch") {
    return stored.trim() === "" ? undefined : "";
  }
  // trigger === "watch": leave the stored command unchanged when the trimmed
  // value is the same, so a stored WatchCmd with surrounding whitespace
  // round-trips intact. undefined drops out of the JSON patch, the same
  // no-op the `host` field uses.
  if (stored.trim() === generated.trim()) {
    return undefined;
  }
  return generated;
}

/** The target_session value to send in an edit's UpdateTask patch, or `undefined`
 *  to leave the stored target unchanged. The TUI twin of the same rule as
 *  patchedWatchCmd, but with a RAW byte comparison instead of a trimmed one: the
 *  form seeds the target input VERBATIM from the stored value but submit trims
 *  surrounding whitespace, so a stored TargetSession with leading/trailing
 *  whitespace (a deliberately first-class state — CLI / TUI ship it verbatim,
 *  and CanonicalTargetSession preserves non-blank values byte-identically) would
 *  otherwise be rewritten as a target_session patch on an untouched save. That
 *  patch is byte-different from the stored value, which the daemon stores RAW
 *  and its retarget heuristic compares byte-wise against the stored bytes
 *  (CanonicalTargetSession is identity for non-blank values), so a trimmed
 *  re-save rewrites the stored bytes — silently redirecting the task to the
 *  trimmed title at the next fire (delivery looks the session up by EXACT title)
 *  AND resetting the daemon-owned TargetLostRefusals backoff counter (#8150).
 *
 *  `generated` is the field's RAW (untrimmed) value as it stood in the form at
 *  submit — NOT the submit-trimmed value. A TRIMMED comparison would also
 *  collapse an explicit whitespace-only retarget (stripping the padding off
 *  " mysession " → "mysession") onto an untouched no-op, discarding the change:
 *  CanonicalTargetSession preserves non-blank values byte-for-byte, so
 *  " mysession " and "mysession" are DISTINCT targets. The raw byte comparison
 *  sees the difference. A byte-EQUAL form value (an untouched save, or a touch
 *  that landed back on the stored value) is a true no-op: omit the key so the
 *  daemon leaves both the stored bytes AND TargetLostRefusals alone. Any
 *  byte-difference rides the patch with the submit-trimmed value, matching what
 *  the add flow stores — and the daemon resets the #8150 backoff only when the
 *  CANONICAL target changed, so a retarget whose trimmed form lands on the same
 *  canonical title is harmless to send. `stored` is the task's loaded
 *  target_session. undefined drops out of the JSON patch, the same no-op the
 *  `host` field uses. */
export function patchedTargetSession(generated: string, stored: string): string | undefined {
  // Compare the RAW form value to the stored bytes: the field is seeded
  // verbatim, so a byte-equal form value means the field was not changed (a true
  // no-op that must not rewrite the stored bytes or reset TargetLostRefusals,
  // #8150) — including a touch that landed back on the stored value. Any
  // byte-difference — including an explicit whitespace-only retarget a trimmed
  // comparison would wrongly collapse to equal — rides the patch with the
  // submit-trimmed value, matching what the add flow stores.
  if (generated === stored) {
    return undefined;
  }
  return generated.trim();
}

/** THE one predicate for "can this task shape carry a concurrency cap" on the
 *  web (#4180) — the browser twin of task.CapUnavailableReason, pinned to it by
 *  the shared vectors in task/testdata/cap_vectors.json (the same
 *  shared-source-of-truth contract as the schedule module). The cap bounds the
 *  sessions a watch task spawns per event: cron fires already coalesce, and
 *  deliveries into a named session already serialize, so those shapes show the
 *  reason in place of the input rather than offering a value ValidateTrigger
 *  would refuse. Reason order is part of the contract: a shape failing both
 *  rules reports the trigger. The "none" arm is web-side only — the shared
 *  vectors cover the is_watch shapes the Go twin can express (#8128). */
export function capUnavailableReason(trigger: "cron" | "watch" | "none", targetSession: string): string | null {
  if (trigger === "none") {
    return "The task has no trigger.";
  }
  if (trigger !== "watch") {
    return "Cron fires already coalesce.";
  }
  if (targetSession.trim() !== "") {
    return "Deliveries into one session already serialize.";
  }
  return null;
}

/** The browser twin of task.ParseCapInput: empty means 0 (unlimited — the
 *  stored default), and anything else must be a non-negative integer within the
 *  ceiling both surfaces share (task.MaxCapValue = Number.MAX_SAFE_INTEGER —
 *  above it the two sides could not represent the same digits identically).
 *  Pinned by task/testdata/cap_vectors.json. Returns null for a refusal. */
export function parseCapInput(raw: string): number | null {
  const v = raw.trim();
  if (v === "") {
    return 0;
  }
  if (!/^[+-]?\d+$/.test(v)) {
    return null;
  }
  const n = Number(v);
  if (n < 0 || !Number.isSafeInteger(n)) {
    return null;
  }
  // Go's strconv.Atoi("-0") is +0 while Number("-0") is -0 — same digits, two
  // zeroes, and the vectors say the shared answer is the positive one.
  return n === 0 ? 0 : n;
}

/** The task's trigger as a one-line summary, mirroring the TUI's row detail
 *  (ui/automations.go rowDetail): the cron expression, or `watch: <cmd>`. */
function triggerSummary(t: TaskData): string {
  if (t.watch_cmd && t.watch_cmd.trim() !== "") {
    return `watch: ${t.watch_cmd}`;
  }
  if (t.cron_expr && t.cron_expr.trim() !== "") {
    return `cron: ${t.cron_expr}`;
  }
  return "no trigger";
}

/** Whether a task is a fire-now candidate: TriggerTask refuses disabled and watch
 *  tasks (they have no manual fire), so the Trigger action shows only for an enabled
 *  cron task — the same guard the daemon enforces, surfaced as UI. */
function canTrigger(t: TaskData): boolean {
  return t.enabled && !!t.cron_expr && t.cron_expr.trim() !== "" && !(t.watch_cmd && t.watch_cmd.trim() !== "");
}

/** The last-run line, or a dim placeholder before the first run. The time reads
 *  like the next-run line beside it ("5m ago", or a local date once a day old),
 *  never the daemon's raw RFC 3339 string with its nanoseconds. */
export function lastRunSummary(t: TaskData, now: Date = new Date()): string {
  if (!t.last_run_at) {
    return "never run";
  }
  const status = t.last_run_status ? ` (${t.last_run_status})` : "";
  return `last run ${formatTime(t.last_run_at, now)}${status}`;
}

/**
 * Schedule health (#3623), rendered here for the first time (#3626).
 *
 * The daemon derives every one of these and puts them on the records ListTasks
 * returns, so this file renders and never re-derives — which is the whole point:
 * the CLI, the TUI and this list must not each reach a different verdict about
 * the same task, and the way that happened before was three surfaces each
 * computing it from the cron expression themselves.
 *
 * The copy and the ordering mirror ui/automations.go deliberately, so a person
 * moving between the rail and the browser reads the same words in the same
 * order about the same task.
 */

/** Whether the row carries a WARNING: it has stopped firing, the scheduler
 *  cannot fire it at all, or the daemon reports it is not holding it. An unknown
 *  is deliberately not one — see taskHealthMark. */
export function taskNeedsAttention(t: TaskData): boolean {
  return !!t.overdue || !!t.unschedulable || notArmed(t);
}

/** An ENABLED task the running daemon reports it is not holding. It will not
 *  fire, which is #2929 exactly, and `af doctor` raises it as actionable.
 *
 *  Gated on `enabled` because the daemon reports arming for every task, and
 *  "disabled and therefore not armed" is a true, unsurprising reading of the same
 *  field — deciding that an unarmed ENABLED task is the interesting one is the
 *  consuming surface's job. And on `not-armed` specifically, never on the absence
 *  of an answer: nothing having reported is not an observation that it is
 *  unarmed. */
function notArmed(t: TaskData): boolean {
  return !!t.enabled && t.arming === "not-armed";
}

/** The row's health mark: which static glyph it carries, and the modifier class
 *  that colours it. No animation — state reads from a glyph here as in the TUI
 *  (#1766). */
export function taskHealthMark(t: TaskData): { icon: IconName; cls: string } | null {
  if (taskNeedsAttention(t)) {
    return { icon: "triangle-alert", cls: "af-task-warn" };
  }
  if (t.unassessable) {
    // Its own mark rather than either neighbour's: a tick is the claim this
    // whole feature exists to stop making, and the warning glyph would call an
    // unestablished thing a failure.
    return { icon: "circle-question", cls: "af-task-unknown" };
  }
  return null;
}

const NOT_ARMED = "enabled but not armed";

/** The leading health fragment, or "" when the row is healthy. It LEADS the meta
 *  line for the reason the TUI's leads its detail line: these lines ellipsize
 *  from the right, so a reason placed behind the configuration is the half that
 *  gets cut, leaving a marked row with nothing explaining it. */
export function taskHealthSummary(t: TaskData): string {
  // ONE precedence chain, and it is taskHealthMark's: everything taskNeedsAttention
  // covers first, then the unknown, then nothing. The two must agree about which
  // fact a row is showing, or a row gets a warning glyph explained by text about
  // something else — "Health unknown" beside a warning mark, which is the round-1
  // finding reintroduced through a different door. Reachable because arming is
  // layered on separately from the derivation: unschedulable/overdue/unassessable
  // are mutually exclusive, but a task with nothing to measure from can also be
  // one the daemon refused to arm (#3626 review).
  if (t.unschedulable) {
    // The daemon's own classification, read rather than re-derived — the three
    // shapes and the three strings are ui/automations.go's attentionFragment,
    // exactly. Inspecting cron_expr here is what had other surfaces calling an
    // ABSENT expression invalid (#3648), and an older daemon that sends the
    // verdict without the reason falls back to the verdict's own words rather
    // than to a local guess at which one it is.
    switch (t.unschedulable_reason) {
      case "no-trigger":
        return "No trigger";
      case "invalid-expression":
        return "Invalid cron expression";
      case "no-occurrence":
        return "No upcoming run";
      default:
        return "Cannot be scheduled";
    }
  }
  if (t.overdue) {
    if (!t.missed_occurrences || t.missed_occurrences <= 0) {
      // A count nobody took is not a count of zero: the daemon's walk budget can
      // be spent before it reaches a task, and it says so by capping a zero.
      return "overdue";
    }
    const capped = t.missed_occurrences_capped ? "+" : "";
    return `overdue · missed ${t.missed_occurrences}${capped}`;
  }
  if (notArmed(t)) {
    // After the three above, because each is a stronger statement about the same
    // task and af doctor orders them the same way — a row it has already named is
    // not named again. An overdue task is usually also unarmed; "it has missed 432
    // fires" is the sentence worth the width.
    return NOT_ARMED;
  }
  // Only now: an unknown is the weakest thing a row can say, and anything above
  // is both truer and more actionable.
  return t.unassessable ? "Health unknown" : "";
}

/** The far-out wording, "2027-09-21 (in 11 months)" — the same words as
 *  task.FarOutNote in the TUI. Only formatting lives here: whether a run is far
 *  out is the daemon's `next_run_far`, never a threshold re-derived client-side.
 *  Whole calendar months, rounded down, in the viewer's local time. */
export function farOutNote(nextRunAt: string, now: Date = new Date()): string {
  const next = new Date(nextRunAt);
  if (Number.isNaN(next.getTime())) return "";
  let months = (next.getFullYear() - now.getFullYear()) * 12 + next.getMonth() - now.getMonth();
  const nextClock = next.getHours() * 3_600_000 + next.getMinutes() * 60_000 + next.getSeconds() * 1000 + next.getMilliseconds();
  const nowClock = now.getHours() * 3_600_000 + now.getMinutes() * 60_000 + now.getSeconds() * 1000 + now.getMilliseconds();
  if (next.getDate() < now.getDate() || (next.getDate() === now.getDate() && nextClock < nowClock)) months--;
  const date = `${next.getFullYear()}-${pad2(next.getMonth() + 1)}-${pad2(next.getDate())}`;
  return `${date} (in ${months} ${months === 1 ? "month" : "months"})`;
}

/** The next-run fragment: what the LIVE scheduler entry will fire, or the fact
 *  that nothing is holding this task. Absent arming says nothing at all — no
 *  daemon has reported on it, which is not the same as "not armed". */
export function taskArmingSummary(t: TaskData, now: Date = new Date()): string {
  if (t.next_run_at) {
    const far = t.next_run_far ? farOutNote(t.next_run_at, now) : "";
    if (far) return `Next run ${far}`;
    return `Next run ${formatTime(t.next_run_at, now)}`;
  }
  // The not-armed fact belongs to the HEALTH fragment now, which leads the line
  // and carries the mark with it — a fact that will stop the task firing has no
  // business in the dim tail that ellipsizes first. Repeating it here would say
  // it twice on the one row narrow enough to lose the second copy.
  return "";
}

type FocusLike = Pick<HTMLElement, "getAttribute" | "textContent"> & { parentElement: { className: string } | null };

/** Identifies a row control across a rebuild. The desktop icons and the phone menu
 *  repeat the same labels, so the surface (parent group) is part of the key. */
export function controlKey(el: FocusLike): { name: string; surface: string } {
  return { name: el.getAttribute("aria-label") || el.textContent || "", surface: el.parentElement?.className ?? "" };
}

export function sameControlKey(a: { name: string; surface: string }, b: { name: string; surface: string }): boolean {
  return a.name === b.name && a.surface === b.surface;
}

export interface TaskVerb {
  label: string;
  glyph: IconName;
  run: () => void;
  /** Why the verb is unavailable; set means render it disabled. */
  blocked?: string;
}

/** The row verbs both the desktop icons and the phone menu render, in order. */
export function taskVerbs(t: TaskData, actions: Pick<TaskActions, "edit" | "trigger" | "remove">): TaskVerb[] {
  const triggerBlocked = canTrigger(t)
    ? undefined
    : !t.enabled
      ? "Enable the task to trigger it"
      : "Only scheduled tasks can be triggered";
  return [
    { label: "Edit", glyph: "pencil", run: () => actions.edit(t) },
    { label: "Trigger", glyph: "play", run: () => actions.trigger(t), blocked: triggerBlocked },
    { label: "Remove", glyph: "trash", run: () => actions.remove(t) },
  ];
}

/** The slice of a switch button the pending state paints, so the rule is testable without a DOM. */
export interface SwitchEl {
  title: string;
  classList: { toggle(name: string, on: boolean): unknown };
  setAttribute(name: string, value: string): void;
  removeAttribute(name: string): void;
}

// aria-disabled, not disabled: a disabled button drops keyboard focus, and the
// rebuild after the refetch restores focus only from the active element.
export function paintSwitch(el: SwitchEl, on: boolean, busy: boolean): void {
  el.classList.toggle("af-task-switch-on", on);
  el.setAttribute("aria-checked", on ? "true" : "false");
  el.title = on ? "Enabled · click to disable" : "Disabled · click to enable";
  if (busy) {
    el.setAttribute("aria-busy", "true");
    el.setAttribute("aria-disabled", "true");
  } else {
    el.removeAttribute("aria-busy");
    el.removeAttribute("aria-disabled");
  }
}

/** One in-flight (or applied-but-unreconciled) switch flip: the value it is moving to. */
export interface PendingFlip { value: boolean; settled: boolean; timer: unknown }

/** The timer seam of the backstop: window timers in the pane, a fake in tests. */
export interface Backstop {
  ms: number;
  set(fn: () => void, ms: number): unknown;
  clear(handle: unknown): void;
  /** Called when no list reconciled the flip in time; the flip is already released. */
  expire(id: string): void;
}

/**
 * Runs one switch flip: shows the requested value and busy at once and ignores a
 * second click while it is in flight. A failed or refused request puts back the LATEST
 * known value (`latest`: a list may have changed the task while the request was in
 * flight, and the rebuilt click handler toggles from that one). An applied one stays busy, showing the new value, until the list refetch has
 * reconciled it (releaseSettled): the click handler toggles from the task it was
 * rendered with, so the switch accepts a click only when what it displays and what
 * the handler will toggle from are the same reconciled value.
 */
export function flipSwitch(
  pending: Map<string, PendingFlip>,
  t: Pick<TaskData, "id" | "enabled">,
  toggle: () => Promise<boolean>,
  paint: (on: boolean, busy: boolean) => void,
  latest: () => boolean,
  backstop?: Backstop,
): void {
  if (pending.has(t.id)) return;
  const next = !t.enabled;
  const flip: PendingFlip = { value: next, settled: false, timer: null };
  pending.set(t.id, flip);
  paint(next, true);
  void toggle().then((applied) => applied, () => false).then((applied) => {
    if (applied) {
      flip.settled = true;
      // The backstop belongs to THIS flip: it fires only while this exact flip is
      // still the pending one, and releaseSettled cancels it on reconcile.
      if (backstop) {
        flip.timer = backstop.set(() => {
          flip.timer = null;
          if (pending.get(t.id) !== flip) return;
          pending.delete(t.id);
          backstop.expire(t.id);
        }, backstop.ms);
      }
      return;
    }
    pending.delete(t.id);
    paint(latest(), false);
  });
}

/** Drops the applied flips a newly arrived task list reflects: the list carries the
 *  value the next render and the next click handler are both built from. A flip whose
 *  task still shows the old value (a list fetched before the update landed) stays
 *  pending; the backstop is its way out. A task the list no longer holds has nothing
 *  left to reconcile. */
export function releaseSettled(
  pending: Map<string, PendingFlip>,
  tasks: readonly Pick<TaskData, "id" | "enabled">[],
  backstop?: Pick<Backstop, "clear">,
): void {
  const enabled = new Map(tasks.map((t) => [t.id, t.enabled]));
  for (const [id, flip] of pending) {
    if (!flip.settled) continue;
    if (enabled.has(id) && enabled.get(id) !== flip.value) continue;
    if (flip.timer !== null) backstop?.clear(flip.timer);
    flip.timer = null;
    pending.delete(id);
  }
}

/** Only a NEW list reconciles a flip: a project switch re-renders the same array, which
 *  carries no news about an update still being refetched. */
export function reconcileOnUpdate(
  pending: Map<string, PendingFlip>,
  previous: readonly Pick<TaskData, "id" | "enabled">[] | null,
  tasks: readonly Pick<TaskData, "id" | "enabled">[],
  backstop?: Pick<Backstop, "clear">,
): void {
  if (previous !== tasks) releaseSettled(pending, tasks, backstop);
}

/**
 * The tasks pane: build once (its `el` mounts into the app body), then
 * update(tasks) re-renders on a change. A small stateful class like the projects
 * pane so a task.* event patches only this subtree.
 */
export class TasksPane {
  readonly el: HTMLElement;
  private menus: ReturnType<typeof actionsDisclosure>[] = [];
  private lastError: string | undefined;
  private lastTasks: TaskData[] | null = null;
  private lastProject: string | null = null;
  // Which list was last rendered, so a rebuild driven by a task event (a cron fire, a
  // next-run recalculation) keeps the reader's place (#2933).
  private lastToken: string | null = null;
  // Task id -> the value an in-flight toggle is moving to. Rebuilds re-apply it so
  // a refetch mid-request cannot hand back an enabled switch for the same task.
  private readonly pending = new Map<string, PendingFlip>();

  constructor(private readonly actions: TaskActions) {
    this.el = h("section", { class: "af-tasks" });
    this.el.setAttribute("aria-label", "Tasks");
  }

  /** Re-renders the tasks list SCOPED to the selected project (redesign PR2): only
   *  tasks whose project_path matches, so the tasks view operates within the same
   *  project the rail is scoped to. A null project (none exist) shows no tasks. */
  update(tasks: TaskData[], selectedProject: string | null, error?: string): void {
    if (this.lastTasks === tasks && this.lastProject === selectedProject && this.lastError === error) {
      return;
    }
    this.lastError = error;
    reconcileOnUpdate(this.pending, this.lastTasks, tasks, { clear: (h) => window.clearTimeout(h as number) });
    const token = listToken([selectedProject]);
    const previous = this.lastToken;
    this.lastToken = token;
    this.lastTasks = tasks;
    this.lastProject = selectedProject;
    const openIds = new Set(this.menus.filter((menu) => !menu.panel.hidden)
      .map((menu) => menu.el.closest<HTMLElement>("[data-task-id]")?.dataset.taskId));
    const active = document.activeElement as HTMLElement | null;
    const focusedId = active?.closest<HTMLElement>("[data-task-id]")?.dataset.taskId;
    const focused = active ? controlKey(active) : null;
    for (const menu of this.menus) menu.dispose();
    this.menus = [];
    const scoped = selectedProject ? tasks.filter((t) => t.project_path === selectedProject) : [];
    rebuildKeepingScroll(this.el, previous, token, () => this.render(scoped));
    for (const menu of this.menus) {
      if (openIds.has(menu.el.closest<HTMLElement>("[data-task-id]")?.dataset.taskId)) menu.open();
    }
    if (focusedId && focused?.name) {
      const row = this.el.querySelector(`[data-task-id="${CSS.escape(focusedId)}"]`);
      const control = [...(row?.querySelectorAll<HTMLButtonElement>("button") ?? [])]
        .find((button) => sameControlKey(controlKey(button), focused));
      control?.focus({ preventScroll: true });
    }
  }

  /** If no list ever arrives to reconcile an applied flip, fall back to the last one. */
  private backstop(paint: (id: string, on: boolean, busy: boolean) => void): Backstop {
    return {
      ms: 5000,
      set: (fn, ms) => window.setTimeout(fn, ms),
      clear: (handle) => window.clearTimeout(handle as number),
      expire: (id) => {
        const known = this.lastTasks?.find((x) => x.id === id);
        if (known) paint(id, known.enabled, false);
      },
    };
  }

  private flip(t: TaskData): void {
    const paint = (id: string, on: boolean, busy: boolean): void => {
      const el = this.el.querySelector<HTMLButtonElement>(`[data-task-id="${CSS.escape(id)}"] .af-task-switch`);
      if (el) paintSwitch(el, on, busy);
    };
    flipSwitch(this.pending, t, () => this.actions.toggle(t), (on, busy) => paint(t.id, on, busy),
      () => this.lastTasks?.find((x) => x.id === t.id)?.enabled ?? t.enabled, this.backstop(paint));
  }

  private render(tasks: TaskData[]): void {
    if (this.lastError) {
      this.el.replaceChildren(recoveryScreen({ condition: "Tasks unavailable", detail: this.lastError,
        failed: true, action: "Retry", run: () => this.actions.retry?.() }));
      return;
    }
    if (this.lastProject === null) {
      this.el.replaceChildren(recoveryScreen({ condition: "No project registered",
        action: "Add project", run: () => this.actions.addProject?.() }));
      return;
    }
    const addBtn = h(
      "button",
      { type: "button", class: "af-tasks-add", title: "Add task" },
      icon("plus"),
      "Add",
    );
    addBtn.addEventListener("click", () => this.actions.add());
    const head = h(
      "div",
      { class: "af-tasks-head" },
      h("span", { class: "af-tasks-title" }, "Tasks"),
      h("span", { class: "af-view-count" }, String(tasks.length)),
      addBtn,
    );
    if (tasks.length === 0) {
      this.el.replaceChildren(
        recoveryScreen({ condition: "No tasks", action: "Add task", run: () => this.actions.add() }),
      );
      return;
    }
    const rows = [...tasks]
      .sort((a, b) => (a.created_at < b.created_at ? -1 : a.created_at > b.created_at ? 1 : 0))
      .map((t) => this.taskRow(t));
    this.el.replaceChildren(head, h("ul", { class: "af-tasks-list" }, ...rows));
  }

  private taskRow(t: TaskData): HTMLElement {
    // The health mark REPLACES the enabled tick rather than adding a column, as
    // the rail's does: only an enabled task can carry one, so the two can never
    // collide, and a marked row stays exactly as wide as an unmarked one.
    const mark = taskHealthMark(t);
    const enabledDot = h(
      "span",
      { class: `af-task-enabled${t.enabled ? " af-task-on" : ""}${mark ? ` ${mark.cls}` : ""}` },
      ...(mark ? [icon(mark.icon)] : []),
    );
    // Hidden from assistive tech even when it is a MARK. The glyph exists to
    // survive visual CLIPPING, and clipping is a sighted-reader problem: CSS
    // ellipsis does not remove the health text from the accessibility tree, so
    // labelling the glyph with the same summary announced the verdict twice. The
    // words carry it, and taskHealthMark returns a mark on exactly the states
    // taskHealthSummary has words for — pinned below, because a mark with no
    // words would be a row that says nothing at all to a screen reader (#3626
    // review).
    enabledDot.setAttribute("aria-hidden", "true");

    const name = h("div", { class: "af-task-name" }, t.name && t.name.trim() !== "" ? t.name : "(unnamed task)");
    const trigger = h("div", { class: "af-task-trigger" }, triggerSummary(t));
    const metaParts: (Node | string)[] = [];
    // Health LEADS the line — see taskHealthSummary.
    const health = taskHealthSummary(t);
    if (health !== "") {
      // The text takes the MARK's class, so the glyph and the words it explains
      // cannot end up in different colours: an unknown is muted in both places.
      // Painting "Health unknown" in the warning colour would present something
      // unestablished as a failure, which is how people learn to ignore the rows
      // that are one.
      metaParts.push(h("span", { class: `af-task-health${mark ? ` ${mark.cls}` : ""}` }, health), " · ");
    }
    if (t.target_session && t.target_session.trim() !== "") {
      metaParts.push(
        h("span", { class: "af-task-target" }, icon("arrow-right"), t.target_session),
        " · ",
      );
      if (t.deliver === "mail") {
        metaParts.push(h("span", { class: "af-task-deliver" }, "by mail"), " · ");
      }
    }
    metaParts.push(lastRunSummary(t));
    const meta = h("div", { class: "af-task-meta" }, ...metaParts);
    const next = h("div", { class: "af-task-next" }, taskArmingSummary(t));
    const detail = h("div", { class: "af-task-detail" }, next, trigger, meta);
    const main = h("div", { class: "af-task-main" }, name, detail);
    if (t.last_run_status?.startsWith("errored:")) {
      main.insertBefore(h("div", { class: "af-task-failure" }, t.last_run_status), detail);
    }

    const toggle = h(
      "button",
      { type: "button", class: `af-task-switch${t.enabled ? " af-task-switch-on" : ""}`, role: "switch" },
      h("span", { class: "af-task-switch-track" }, h("span", { class: "af-task-switch-thumb" })),
    );
    toggle.setAttribute("aria-checked", t.enabled ? "true" : "false");
    toggle.setAttribute("aria-label", `Enabled: ${t.name}`);
    toggle.title = t.enabled ? "Enabled · click to disable" : "Disabled · click to enable";
    const inFlight = this.pending.get(t.id);
    if (inFlight !== undefined) {
      paintSwitch(toggle, inFlight.value, true);
    }
    toggle.addEventListener("click", () => this.flip(t));

    const verbs = taskVerbs(t, this.actions);

    const iconBtns = verbs.map(({ label, glyph, run, blocked }) => {
      const btn = h("button", { type: "button", class: "af-task-icon-btn", title: blocked ?? label }, icon(glyph));
      btn.setAttribute("aria-label", label);
      if (blocked) {
        btn.disabled = true;
      } else {
        btn.addEventListener("click", run);
      }
      return btn;
    });

    // Phones show the same verbs as a menu; CSS picks one of the two sets.
    const menu = actionsDisclosure(`Actions for ${t.name}`);
    this.menus.push(menu);
    menu.panel.append(...verbs.map(({ label, glyph, run, blocked }) => {
      const btn = h("button", { type: "button", class: "af-ghost af-task-action" }, icon(glyph), label);
      if (blocked) {
        btn.disabled = true;
        btn.title = blocked;
      } else {
        btn.addEventListener("click", run);
      }
      return btn;
    }));
    menu.panel.addEventListener("click", () => menu.close(true), { capture: true });

    const actions = h(
      "div",
      { class: "af-task-actions" },
      h("div", { class: "af-task-icons" }, ...iconBtns),
      menu.el,
      toggle,
    );
    const row = h("li", { class: "af-task-row" }, enabledDot, main, actions);
    row.dataset.taskId = t.id;
    return row;
  }
}

/** Weekday toggles render Monday-first ("M T W T F S S", #2057) but map onto the
 *  Sunday-first weekday numbering the schedule model normalizes on — the same
 *  display order as the TUI picker's weekdayDisplayOrder. */
const WEEKDAY_DISPLAY: ReadonlyArray<{ weekday: number; letter: string; name: string }> = [
  { weekday: 1, letter: "M", name: "Monday" },
  { weekday: 2, letter: "T", name: "Tuesday" },
  { weekday: 3, letter: "W", name: "Wednesday" },
  { weekday: 4, letter: "T", name: "Thursday" },
  { weekday: 5, letter: "F", name: "Friday" },
  { weekday: 6, letter: "S", name: "Saturday" },
  { weekday: 0, letter: "S", name: "Sunday" },
];

/** A form row that is NOT a <label>: the picker's multi-control rows (a time, a
 *  weekday toggle group) hold several controls, and a <label> wrapping them forwards
 *  a click on its own text to the first control inside — which would silently toggle
 *  Monday when the user clicks the word "Days". Same class + look as modals' field(),
 *  which stays the right helper for a single-control row. */
function fieldGroup(label: string, control: HTMLElement): HTMLElement {
  return h("div", { class: "af-modal-field" }, h("span", { class: "af-modal-label" }, label), control);
}

/** Parses a numeric cell, clamping into [min,max] and falling back to `def` for
 *  anything unparseable — the browser twin of the TUI picker's atoiClamp. Clamping
 *  happens when the schedule is MATERIALIZED, not on every keystroke, so a mid-edit
 *  "7" on the way to "17" is never fought. */
function clampField(raw: string, min: number, max: number, def: number): number {
  const n = Number.parseInt(raw.trim(), 10);
  if (!Number.isFinite(n)) {
    return def;
  }
  return Math.min(Math.max(n, min), max);
}

/**
 * The friendly schedule picker (#2057 phase 2): the browser twin of the TUI's
 * ui/schedule_picker.go, and the cron field's replacement in the task form. A
 * schedule-type selector plus ONLY the inputs that type needs, a live plain-English
 * preview, and the generated cron shown read-only so users can see exactly what
 * gets saved.
 *
 * All model logic — cron generation, the preview text, and seeding an existing task
 * back into its matching preset — lives in the shared schedule module, which mirrors
 * the canonical Go package under a vectors-driven parity test. This class is only
 * the DOM surface over it, so the two pickers cannot drift apart in what a state
 * means, only in how it is drawn.
 *
 * Cron remains the stored/wire format: cron() is what the form submits, and Custom
 * hands back a raw expression verbatim (today's behavior, kept as the escape hatch).
 */
class SchedulePicker {
  /** The rows to append into the modal body, in visual order. */
  readonly rows: HTMLElement[];

  private readonly typeSelect: HTMLSelectElement;
  private readonly intervalInput: HTMLInputElement;
  private readonly intervalUnit: HTMLElement;
  private readonly hourInput: HTMLInputElement;
  private readonly minuteInput: HTMLInputElement;
  private readonly meridiemSelect: HTMLSelectElement;
  private readonly domInput: HTMLInputElement;
  private readonly rawInput: HTMLInputElement;
  private readonly humanLine: HTMLElement;
  private readonly cronOut: HTMLInputElement;

  private readonly intervalRow: HTMLElement;
  private readonly timeRow: HTMLElement;
  private readonly timeLabel: HTMLElement;
  private readonly hourGroup: HTMLElement;
  private readonly weekdayRow: HTMLElement;
  private readonly domRow: HTMLElement;
  private readonly rawRow: HTMLElement;
  private readonly previewRow: HTMLElement;

  private readonly weekdayButtons: HTMLButtonElement[] = [];
  private readonly weekdaysOn = new Set<number>();

  constructor() {
    this.typeSelect = h("select", { class: "af-input" });
    this.typeSelect.setAttribute("aria-label", "Schedule type");
    for (const opt of SCHEDULE_TYPE_OPTIONS) {
      this.typeSelect.append(h("option", { value: opt.type }, opt.label));
    }
    this.typeSelect.addEventListener("change", () => this.onTypeChange());

    this.intervalInput = this.numberInput("Interval", "1", "59");
    this.intervalUnit = h("span", { class: "af-schedule-unit" }, "minutes");
    this.intervalRow = fieldGroup(
      "Run every",
      h("div", { class: "af-schedule-row" }, this.intervalInput, this.intervalUnit),
    );

    this.hourInput = this.numberInput("Hour", "1", "12");
    this.minuteInput = this.numberInput("Minute", "0", "59");
    this.meridiemSelect = h("select", { class: "af-input af-schedule-meridiem" });
    this.meridiemSelect.setAttribute("aria-label", "AM/PM");
    this.meridiemSelect.append(h("option", { value: "AM" }, "AM"), h("option", { value: "PM" }, "PM"));
    this.meridiemSelect.addEventListener("change", () => this.sync());
    // Hour and AM/PM travel together: an hourly schedule keeps only the minute, so
    // the whole group hides and the row's label switches to name what is left.
    this.hourGroup = h(
      "span",
      { class: "af-schedule-clock" },
      this.hourInput,
      h("span", { class: "af-schedule-sep" }, ":"),
    );
    this.timeRow = fieldGroup("Time", h("div", { class: "af-schedule-row" }, this.hourGroup, this.minuteInput, this.meridiemSelect));
    this.timeLabel = this.timeRow.firstElementChild as HTMLElement;

    const weekdayGroup = h("div", { class: "af-weekdays" });
    weekdayGroup.setAttribute("role", "group");
    weekdayGroup.setAttribute("aria-label", "Days of the week");
    for (const day of WEEKDAY_DISPLAY) {
      // The letters repeat (T/T, S/S), so the accessible name is the full day name
      // and aria-pressed carries the state — never the glyph alone.
      const btn = h("button", { type: "button", class: "af-weekday" }, day.letter);
      btn.setAttribute("aria-label", day.name);
      btn.setAttribute("aria-pressed", "false");
      btn.addEventListener("click", () => this.toggleWeekday(day.weekday));
      this.weekdayButtons.push(btn);
      weekdayGroup.append(btn);
    }
    this.weekdayRow = fieldGroup("Days", weekdayGroup);

    this.domInput = this.numberInput("Day of month", "1", "31");
    this.domRow = field("Day of month", this.domInput);

    this.rawInput = h("input", { type: "text", class: "af-input", placeholder: "0 9 * * 1-5", autocomplete: "off" });
    this.rawInput.setAttribute("aria-label", "Cron expression");
    this.rawInput.addEventListener("input", () => this.sync());
    this.rawRow = field("Cron expression", this.rawInput);

    this.humanLine = h("p", { class: "af-schedule-human" });
    this.humanLine.setAttribute("aria-live", "polite");
    this.cronOut = h("input", { type: "text", class: "af-input af-schedule-cron", readOnly: true, tabIndex: -1 });
    this.cronOut.setAttribute("aria-label", "Generated cron");
    this.previewRow = h("div", { class: "af-schedule-preview" }, this.humanLine, this.cronOut);

    this.rows = [
      field("Schedule", this.typeSelect),
      this.intervalRow,
      this.timeRow,
      this.weekdayRow,
      this.domRow,
      this.rawRow,
      this.previewRow,
    ];

    this.reset();
  }

  private numberInput(label: string, min: string, max: string): HTMLInputElement {
    const el = h("input", { type: "number", class: "af-input af-schedule-num", min, max, autocomplete: "off" });
    el.setAttribute("aria-label", label);
    el.addEventListener("input", () => this.sync());
    return el;
  }

  /** Seeds a brand-new task: daily at 9:00 AM, with every other type's fields
   *  carrying valid defaults so switching type never lands on an empty input. The
   *  same defaults the TUI picker resets to. */
  private reset(): void {
    this.typeSelect.value = "daily";
    this.intervalInput.value = "15";
    this.hourInput.value = "9";
    this.minuteInput.value = "00";
    this.meridiemSelect.value = "AM";
    this.domInput.value = "1";
    this.rawInput.value = "";
    this.weekdaysOn.clear();
    this.weekdaysOn.add(1); // Monday
    this.sync();
  }

  /**
   * Seeds the picker from an existing task's cron: the matching preset if the
   * expression is one of the shapes the model emits, otherwise Custom holding the
   * original text verbatim. An empty expression (e.g. a watch task being switched to
   * a cron trigger) keeps the new-task defaults rather than dropping into an empty
   * Custom field.
   */
  seed(cronExpr: string): void {
    this.reset();
    if (cronExpr.trim() === "") {
      return;
    }
    const { schedule: s } = parseCron(cronExpr);
    this.typeSelect.value = s.type;
    switch (s.type) {
      case "everyNMinutes":
      case "everyNHours":
        if (s.interval !== undefined && s.interval > 0) {
          this.intervalInput.value = String(s.interval);
        }
        break;
      case "hourly":
        this.minuteInput.value = pad2(s.minute ?? 0);
        break;
      case "daily":
        this.setClock(s.hour ?? 0, s.minute ?? 0);
        break;
      case "weekly":
        this.setClock(s.hour ?? 0, s.minute ?? 0);
        this.weekdaysOn.clear();
        for (const d of s.weekdays ?? []) {
          this.weekdaysOn.add(d);
        }
        break;
      case "monthly":
        this.setClock(s.hour ?? 0, s.minute ?? 0);
        if (s.dayOfMonth !== undefined && s.dayOfMonth > 0) {
          this.domInput.value = String(s.dayOfMonth);
        }
        break;
      default: // custom — the raw expression, unchanged
        this.rawInput.value = s.raw ?? cronExpr;
        break;
    }
    this.sync();
  }

  /** Splits a 24-hour time into the 12-hour hour + AM/PM cells (to12Hour). */
  private setClock(hour24: number, minute: number): void {
    let h12 = hour24;
    let pm = false;
    if (hour24 === 0) {
      h12 = 12;
    } else if (hour24 === 12) {
      pm = true;
    } else if (hour24 > 12) {
      h12 = hour24 - 12;
      pm = true;
    }
    this.hourInput.value = String(h12);
    this.minuteInput.value = pad2(minute);
    this.meridiemSelect.value = pm ? "PM" : "AM";
  }

  private toggleWeekday(weekday: number): void {
    if (this.weekdaysOn.has(weekday)) {
      this.weekdaysOn.delete(weekday);
    } else {
      this.weekdaysOn.add(weekday);
    }
    this.sync();
  }

  private get type(): ScheduleType {
    return this.typeSelect.value as ScheduleType;
  }

  /** Switching INTO Custom prefills the raw field with the cron the previous preset
   *  generated (when it is empty), so the escape hatch starts from a working
   *  expression rather than blank — the TUI does the same. */
  private onTypeChange(): void {
    if (this.type === "custom" && this.rawInput.value.trim() === "") {
      this.rawInput.value = this.cronOut.value;
    }
    this.sync();
  }

  /** Materializes the current cell state into a canonical Schedule, clamping the
   *  numeric cells so the generated cron is always well-formed (Custom's raw text
   *  excepted — the daemon validates that). */
  schedule(): Schedule {
    switch (this.type) {
      case "everyNMinutes":
        return { type: "everyNMinutes", interval: clampField(this.intervalInput.value, 1, 59, 15) };
      case "everyNHours":
        return { type: "everyNHours", interval: clampField(this.intervalInput.value, 1, 23, 1) };
      case "hourly":
        return { type: "hourly", minute: clampField(this.minuteInput.value, 0, 59, 0) };
      case "daily":
        return { type: "daily", hour: this.hour24(), minute: clampField(this.minuteInput.value, 0, 59, 0) };
      case "weekly":
        return {
          type: "weekly",
          hour: this.hour24(),
          minute: clampField(this.minuteInput.value, 0, 59, 0),
          weekdays: [...this.weekdaysOn],
        };
      case "monthly":
        return {
          type: "monthly",
          hour: this.hour24(),
          minute: clampField(this.minuteInput.value, 0, 59, 0),
          dayOfMonth: clampField(this.domInput.value, 1, 31, 1),
        };
      default: // custom
        return { type: "custom", raw: this.rawInput.value.trim() };
    }
  }

  private hour24(): number {
    const h = clampField(this.hourInput.value, 1, 12, 12);
    const pm = this.meridiemSelect.value === "PM";
    if (pm) {
      return h === 12 ? 12 : h + 12;
    }
    return h === 12 ? 0 : h; // 12 AM = midnight
  }

  /** The cron expression the form submits — always live off the current state. */
  cron(): string {
    return scheduleCron(this.schedule());
  }

  /** Re-applies the per-type row visibility and preview. The task form calls this
   *  after showing the picker again (switching the trigger back to cron), which
   *  unhides every row wholesale. */
  refresh(): void {
    this.sync();
  }

  /** A user-facing message for an unsavable schedule, or null when it is good to
   *  save. The daemon re-validates the expression itself (it always has); these are
   *  the picker-level constraints that would otherwise generate a nonsense cron. */
  validate(): string | null {
    if (this.type === "custom" && this.rawInput.value.trim() === "") {
      return "Enter a cron expression.";
    }
    if (this.type === "weekly" && this.weekdaysOn.size === 0) {
      return "Select at least one day.";
    }
    return null;
  }

  /** Shows only the cells the selected type needs, and refreshes the preview + the
   *  read-only generated cron. Runs on every edit, so what the user reads is always
   *  what a submit would store. */
  private sync(): void {
    const type = this.type;
    const isClock = type === "daily" || type === "weekly" || type === "monthly";
    this.intervalRow.hidden = type !== "everyNMinutes" && type !== "everyNHours";
    this.intervalUnit.textContent = type === "everyNHours" ? "hours" : "minutes";
    this.intervalInput.max = type === "everyNHours" ? "23" : "59";
    this.timeRow.hidden = !isClock && type !== "hourly";
    this.hourGroup.hidden = !isClock;
    this.meridiemSelect.hidden = !isClock;
    this.timeLabel.textContent = isClock ? "Time" : "Minute past the hour";
    this.weekdayRow.hidden = type !== "weekly";
    this.domRow.hidden = type !== "monthly";
    this.rawRow.hidden = type !== "custom";

    for (let i = 0; i < this.weekdayButtons.length; i++) {
      const on = this.weekdaysOn.has(WEEKDAY_DISPLAY[i].weekday);
      this.weekdayButtons[i].setAttribute("aria-pressed", on ? "true" : "false");
      this.weekdayButtons[i].classList.toggle("af-weekday-on", on);
    }

    const s = this.schedule();
    // Keep the values current even while hidden, so unhiding never flashes a
    // stale preview from the previously selected type.
    this.humanLine.textContent = scheduleDescribe(s);
    this.cronOut.value = scheduleCron(s);
    // Custom echoes the field the user is typing into, three times over (#2812).
    this.previewRow.hidden = previewIsRedundant(s);
  }
}

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

/**
 * The task form modal (mirrors the TUI's task editor + `af tasks add`/`update`):
 * name, project, a cron/watch trigger toggle with its value — the schedule PICKER
 * for cron (#2057), a command for watch — a prompt, an optional target session, and
 * the agent program. Shared by the ADD and EDIT flows — the only
 * difference is the chrome (title/confirm label) and, in edit mode, that every field
 * is SEEDED from the existing task (#1935). onSubmit fires with the collected input;
 * the caller turns it into an AddTask (buildTask) or a field-level UpdateTask patch.
 * A cron task requires a prompt (the daemon rejects an empty one — there is no event
 * line to fall back to); a watch task requires its command and may omit the prompt.
 */
function taskFormModal(opts: {
  title: string;
  confirmLabel: string;
  projects: string[];
  /** The project the picker defaults to (add) or is seeded to (edit). */
  defaultProject: string | null;
  /** Present only in edit mode: the task whose current values seed the form. */
  seed?: TaskData;
  /** Fetches the agent catalog for a project (#1970). Passed in rather than
   *  imported so this module stays free of the API/token layer, and re-run on every
   *  project change: the program a repo defaults to is a per-repo fact. */
  loadPrograms: (repoPath: string) => Promise<ProgramCatalog>;
  loadOnComplete: () => Promise<OnCompleteOption[]>;
  /** Fetches the listed hosts for a project (ListBackends.hosts). Re-run on every
   *  project change: availability is a per-repo fact (#5571 W6.3). */
  loadHosts: (repoPath: string) => Promise<HostOption[]>;
  onSubmit: (input: AddTaskInput) => void;
  onCancel: () => void;
}): ModalHandle {
  const { handle, body, confirmBtn } = modalChrome({
    title: opts.title,
    confirmLabel: opts.confirmLabel,
    confirmClass: "af-primary",
    onCancel: opts.onCancel,
  });

  const nameInput = h("input", { type: "text", class: "af-input", placeholder: "Task name", autocomplete: "off" });
  nameInput.setAttribute("aria-label", "Task name");

  const projectSelect = h("select", { class: "af-input" });
  projectSelect.setAttribute("aria-label", "Project");
  if (opts.projects.length === 0) {
    // Post-#2456 a registered repo is a valid task target (opts.projects ∪ the
    // registry), so the coherent action is the switcher's "+ Add project", not a
    // session — matching the New session modal's empty state.
    const opt = h("option", { value: "" }, "Add a project first.");
    opt.disabled = true;
    opt.selected = true;
    projectSelect.append(opt);
    confirmBtn.disabled = true;
  } else {
    for (const p of opts.projects) {
      projectSelect.append(h("option", { value: p }, projectLabel(p)));
    }
    // Default the picker to the currently-scoped project (redesign PR2), so adding a
    // task from within a project lands it in that project without extra clicks. In
    // edit mode this is the task's own project (its seed), so it starts on it.
    if (opts.defaultProject && opts.projects.includes(opts.defaultProject)) {
      projectSelect.value = opts.defaultProject;
    }
  }

  const triggerSelect = h("select", { class: "af-input" });
  triggerSelect.setAttribute("aria-label", "Trigger type");
  triggerSelect.append(h("option", { value: "cron" }, "Cron schedule"));
  triggerSelect.append(h("option", { value: "watch" }, "Watch command"));
  if (opts.seed) {
    // Only an EDIT may leave a task triggerless: a created task is armed
    // (enabled=true), and an enabled task must carry exactly one trigger
    // (task.ValidateTrigger). "none" is the draft state a disabled task can
    // hold — and the state a triggerless seed must open on, not the picker's
    // reset default (#8128).
    triggerSelect.append(h("option", { value: "none" }, "No trigger"));
  }

  // The friendly schedule picker replaces the raw-cron text field (#2057). It still
  // yields a cron expression — the stored/wire format is unchanged — and keeps the
  // raw field available under its Custom type.
  const picker = new SchedulePicker();

  const watchInput = h("input", { type: "text", class: "af-input", placeholder: "tail -F events.log", autocomplete: "off" });
  watchInput.setAttribute("aria-label", "Watch command");
  const watchField = field("Watch command", watchInput);
  watchField.hidden = true;

  // A "none" selection carries no value input — the same explanatory-row
  // pattern the inapplicable cap and On done rows use.
  const noTriggerReason = h("p", { class: "af-muted" });
  noTriggerReason.textContent = "The task saves with no trigger.";
  const noTriggerField = fieldGroup("Trigger", noTriggerReason);
  noTriggerField.hidden = true;

  // Show only the field(s) for the selected trigger; the other is hidden (its value
  // is ignored on submit, and the daemon rejects a task with both set).
  const syncTriggerFields = (): void => {
    const isWatch = triggerSelect.value === "watch";
    const isNone = triggerSelect.value === "none";
    for (const row of picker.rows) {
      row.hidden = isWatch || isNone;
    }
    watchField.hidden = !isWatch;
    noTriggerField.hidden = !isNone;
    if (!isWatch && !isNone) {
      // Re-assert the picker's own per-type row visibility, which the blanket
      // unhide above just cleared.
      picker.refresh();
    }
  };
  triggerSelect.addEventListener("change", syncTriggerFields);

  const promptArea = h("textarea", { class: "af-input af-textarea", placeholder: "Prompt to deliver ({{line}} for the watch line)", rows: 3 });
  promptArea.setAttribute("aria-label", "Prompt");

  const targetInput = h("input", { type: "text", class: "af-input", placeholder: "Target session (optional)", autocomplete: "off" });
  targetInput.setAttribute("aria-label", "Target session");

  const onCompleteSelect = h("select", { class: "af-input", disabled: true });
  onCompleteSelect.setAttribute("aria-label", "On done");
  // Preserve the seed while loading or if the catalog is unavailable. Do not
  // invent selectable choices from a local enum copy.
  const seedOnComplete = opts.seed?.on_complete ?? "";
  onCompleteSelect.append(h("option", { value: seedOnComplete }, seedOnComplete ? seedOnComplete[0].toUpperCase() + seedOnComplete.slice(1) : "Default"));
  const onCompleteHint = h("span", { class: "af-modal-hint af-on-complete-hint", id: "af-task-on-complete-hint" });
  onCompleteSelect.setAttribute("aria-describedby", onCompleteHint.id);
  const onCompleteField = field("On done", onCompleteSelect);
  onCompleteField.append(onCompleteHint);
  const onCompleteReason = h("p", { class: "af-muted" });
  const onCompleteReasonField = fieldGroup("On done", onCompleteReason);
  const syncOnComplete = (): void => {
    const reason = onCompleteUnavailableReason(targetInput.value);
    onCompleteField.hidden = reason !== null;
    onCompleteReasonField.hidden = reason === null;
    onCompleteReason.textContent = reason ?? "";
  };
  targetInput.addEventListener("input", syncOnComplete);

  // Delivery mode: shown while a target is set (mail needs one), and kept
  // visible for a seeded mail task so clearing the target is refused, not
  // silently reverted to typing.
  const deliverSelect = h("select", { class: "af-input" },
    h("option", { value: "" }, "Default"),
    h("option", { value: "mail" }, "Send as af mail"),
    h("option", { value: "prompt" }, "Type into the session"));
  deliverSelect.setAttribute("aria-label", "Delivery");
  const deliverHintEl = h("span", { class: "af-modal-hint", id: "af-task-deliver-hint" });
  deliverSelect.setAttribute("aria-describedby", deliverHintEl.id);
  const deliverField = field("Delivery", deliverSelect);
  deliverField.append(deliverHintEl);
  const syncDeliver = (): void => {
    deliverField.hidden = targetInput.value.trim() === "" && deliverSelect.value !== "mail";
    deliverHintEl.textContent = deliverHint(deliverSelect.value);
  };
  targetInput.addEventListener("input", syncDeliver);
  deliverSelect.addEventListener("change", syncDeliver);

  // The watch-task concurrency cap (#4180): a plain text input like the target
  // field, shown only while the shape can carry one (capUnavailableReason, the
  // pinned twin of task.CapUnavailableReason). The reason row takes its place
  // otherwise — the same inapplicable-row pattern as On done.
  const capInput = h("input", { type: "text", inputMode: "numeric", class: "af-input", placeholder: "0 · unlimited", autocomplete: "off" });
  capInput.setAttribute("aria-label", "Max concurrent runs");
  const capField = field("Max concurrent runs", capInput);
  const capReason = h("p", { class: "af-muted" });
  const capReasonField = fieldGroup("Max concurrent runs", capReason);
  const syncCap = (): void => {
    const reason = capUnavailableReason(
      triggerSelect.value === "watch" ? "watch" : triggerSelect.value === "none" ? "none" : "cron",
      targetInput.value,
    );
    capField.hidden = reason !== null;
    capReasonField.hidden = reason === null;
    capReason.textContent = reason ?? "";
  };
  targetInput.addEventListener("input", syncCap);
  triggerSelect.addEventListener("change", syncCap);
  let onCompleteOptions: OnCompleteOption[] = [];
  const renderOnCompleteHint = (): void => {
    onCompleteHint.textContent = onCompleteOptions.find(option => option.value === onCompleteSelect.value)?.hint ?? "";
  };
  onCompleteSelect.addEventListener("change", renderOnCompleteHint);
  void opts.loadOnComplete().then((options) => {
    onCompleteOptions = options;
    const choices = [...options];
    if (seedOnComplete && !choices.some(option => option.value === seedOnComplete)) {
      choices.push({ value: seedOnComplete, hint: "" });
    }
    onCompleteSelect.replaceChildren();
    for (const { value } of choices) {
      onCompleteSelect.append(h("option", { value }, value[0].toUpperCase() + value.slice(1)));
    }
    // The daemon serves the default first, in least-destructive-first order.
    onCompleteSelect.value = seedOnComplete || choices[0]?.value || "";
    onCompleteSelect.disabled = false;
    renderOnCompleteHint();
  }).catch(() => {
    onCompleteHint.textContent = "Choices unavailable · current value kept.";
  });

  // The host field (#5571 W6.3): the listed hosts the daemon reports for this
  // project, never a list here. "Repo backend" (empty) is the default and sends no
  // host; an unusable host is shown with the daemon's reason and cannot be chosen.
  // A seeded host the catalog no longer lists is carried through as a choice so an
  // unrelated edit never silently clears it.
  const hostSelect = h("select", { class: "af-input" });
  hostSelect.setAttribute("aria-label", "Host");
  const hostHint = h("span", { class: "af-modal-hint", id: "af-task-host-hint" });
  hostSelect.setAttribute("aria-describedby", hostHint.id);
  const keepHost = opts.seed?.host ?? "";
  let hostOptions: HostOption[] = [];
  // The seed only decides the selection until the user touches the field: after
  // that the current value wins even when it is "" (Repo backend), so clearing a
  // task's host is not undone by the next render (#5967).
  let hostTouched = false;
  const renderHosts = (): void => {
    const previous = hostSelection(hostTouched, hostSelect.value, keepHost);
    hostSelect.replaceChildren(h("option", { value: "" }, "Repo backend"));
    for (const o of hostOptions) {
      const opt = h("option", { value: o.name }, o.status === "available" ? o.name : `${o.name} — unavailable`);
      if (o.status !== "available") opt.disabled = true;
      hostSelect.append(opt);
    }
    if (keepHost !== "" && !hostOptions.some((o) => o.name === keepHost)) {
      hostSelect.append(h("option", { value: keepHost }, keepHost));
    }
    hostSelect.value = previous;
    if (hostSelect.value !== previous) hostSelect.value = "";
    const chosen = hostOptions.find((o) => o.name === hostSelect.value);
    hostHint.textContent = chosen && chosen.status !== "available" ? (chosen.reason ?? "") : "";
  };
  const hostField = field("Host", hostSelect);
  hostField.append(hostHint);
  renderHosts();
  hostSelect.addEventListener("change", () => {
    hostTouched = true;
    renderHosts();
  });
  let hostSeq = 0;
  const loadHostsFor = (repoPath: string): void => {
    const seq = ++hostSeq;
    void opts
      .loadHosts(repoPath)
      .then((hosts) => {
        if (seq !== hostSeq) return;
        hostOptions = hosts;
        renderHosts();
      })
      .catch(() => {
        if (seq !== hostSeq) return;
        // An unreachable catalog costs the user the choice, never the task.
        hostOptions = [];
        renderHosts();
        hostHint.textContent = "Hosts unavailable · current value kept.";
      });
  };
  projectSelect.addEventListener("change", () => loadHostsFor(projectSelect.value));

  // The program field (#1970). Its options come from the daemon, never from a list
  // here, so an agent added server-side shows up with no change to the web.
  const programSelect = h("select", { class: "af-input" });
  programSelect.setAttribute("aria-label", "Program");

  // A program the catalog doesn't list (e.g. one set via the CLI, or one retired
  // since the task was written) is carried through as a choice so an unrelated edit
  // never silently resets it to the repo default — programChoices appends it last.
  const keepProgram = opts.seed?.program ?? "";
  let programs: ProgramChoice[] = programChoices(null, keepProgram);

  const renderPrograms = (): void => {
    const previous = programSelect.value;
    programSelect.replaceChildren();
    for (const choice of programs) {
      programSelect.append(h("option", { value: choice.value }, choice.label));
    }
    programSelect.value = programs.some((c) => c.value === previous) ? previous : PROGRAM_REPO_DEFAULT;
  };
  renderPrograms();

  // A per-load token: a slow catalog for the project the user just left must not
  // overwrite the choices for the one they just picked.
  let programSeq = 0;
  const loadProgramsFor = (repoPath: string): void => {
    const seq = ++programSeq;
    void opts
      .loadPrograms(repoPath)
      .then((catalog) => {
        if (seq !== programSeq) {
          return;
        }
        programs = programChoices(catalog, keepProgram);
        renderPrograms();
      })
      .catch(() => {
        if (seq !== programSeq) {
          return;
        }
        // Degrade to "repo default" (plus any seeded program) — an unreachable
        // catalog costs the user the choice, never the task.
        programs = programChoices(null, keepProgram);
        renderPrograms();
      });
  };
  projectSelect.addEventListener("change", () => loadProgramsFor(projectSelect.value));

  // Seed every field from the existing task (edit mode). The trigger picker follows
  // whichever of watch_cmd / cron_expr the task carries — a task with neither is a
  // triggerless draft and opens on "none", not on a daily-9:00 cron (#8128) — and
  // its field visibility is synced to match.
  if (opts.seed) {
    const s = opts.seed;
    nameInput.value = s.name ?? "";
    const isWatch = !!(s.watch_cmd && s.watch_cmd.trim() !== "");
    const isCron = !!(s.cron_expr && s.cron_expr.trim() !== "");
    triggerSelect.value = isWatch ? "watch" : isCron ? "cron" : "none";
    // The picker re-opens as the preset the stored cron maps to, or as Custom
    // holding the original expression verbatim (#2057).
    picker.seed(s.cron_expr ?? "");
    watchInput.value = s.watch_cmd ?? "";
    syncTriggerFields();
    promptArea.value = s.prompt ?? "";
    targetInput.value = s.target_session ?? "";
    deliverSelect.value = s.deliver === "mail" || s.deliver === "prompt" ? s.deliver : "";
    // 0/absent stores as unlimited and seeds an empty field — the same
    // empty-means-default convention the target field uses — so only a positive
    // cap is shown as a value.
    capInput.value = s.max_concurrent_runs ? String(s.max_concurrent_runs) : "";
    programSelect.value = s.program ?? "";
  }

  // Kicked off after the seed so the catalog's re-render preserves the seeded
  // program as the current selection rather than clobbering it with the default.
  loadProgramsFor(projectSelect.value);
  loadHostsFor(projectSelect.value);
  syncOnComplete();
  syncDeliver();
  syncCap();

  body.append(
    field("Name", nameInput),
    field("Project", projectSelect),
    field("Trigger", triggerSelect),
    ...picker.rows,
    watchField,
    noTriggerField,
    field("Prompt", promptArea),
    field("Target session", targetInput),
    deliverField,
    onCompleteField,
    onCompleteReasonField,
    capField,
    capReasonField,
    hostField,
    field("Program", programSelect),
  );

  const card = handle.el.firstElementChild as HTMLElement;
  asForm(card, () => {
    const trigger = triggerSelect.value === "watch" ? "watch" : triggerSelect.value === "none" ? "none" : "cron";
    const name = nameInput.value.trim();
    const watchCmd = watchInput.value.trim();
    const prompt = promptArea.value.trim();
    if (name === "" || projectSelect.value === "") {
      handle.setError("Enter a name and choose a project.");
      return;
    }
    // Only a disabled task may save without a trigger (task.ValidateTrigger
    // requires exactly one once enabled), so an enabled seed pointed at "none"
    // is refused here rather than by the daemon. Create mode never offers the
    // option, but a stale value is refused the same way.
    if (trigger === "none" && (opts.seed === undefined || opts.seed.enabled)) {
      handle.setError("An enabled task needs a trigger — pick cron or watch, or disable the task first.");
      return;
    }
    // The picker always yields a well-formed expression for a preset; validate()
    // only catches the states that cannot generate one (an empty Custom cron, a
    // weekly with no days). The daemon re-validates whatever we send, as before.
    const scheduleErr = trigger === "cron" ? picker.validate() : null;
    if (scheduleErr !== null) {
      handle.setError(scheduleErr);
      return;
    }
    const cron = trigger === "cron" ? picker.cron() : "";
    if (trigger === "cron" && prompt === "") {
      handle.setError("Enter a prompt.");
      return;
    }
    if (trigger === "watch" && watchCmd === "") {
      handle.setError("Enter a watch command.");
      return;
    }
    // The cap field is shown only while the shape can carry one, so an
    // inapplicable submission stores 0 (unlimited) — agreeing with what the
    // daemon's merge would do anyway (task.clearInapplicableCap) — and an
    // applicable one is parsed by the same rule the TUI uses (parseCapInput,
    // pinned by the shared vectors in task/testdata/cap_vectors.json).
    let maxConcurrentRuns = 0;
    if (capUnavailableReason(trigger, targetInput.value) === null) {
      const parsed = parseCapInput(capInput.value);
      if (parsed === null) {
        handle.setError("Max concurrent runs must be a non-negative integer.");
        return;
      }
      maxConcurrentRuns = parsed;
    }
    const deliverErr = deliverRefusal(deliverSelect.value, targetInput.value);
    if (deliverErr !== null) {
      handle.setError(deliverErr);
      return;
    }
    handle.setError(null);
    opts.onSubmit({
      name,
      projectPath: projectSelect.value,
      trigger,
      cron,
      watchCmd,
      prompt: promptArea.value,
      targetSession: targetInput.value.trim(),
      // The RAW (untrimmed) field value so patchedTargetSession's byte
      // comparison can tell an untouched verbatim-seeded save from an explicit
      // whitespace retarget (the field is seeded VERBATIM but submit trims).
      // buildTask / the add flow ignore this field.
      targetSessionRaw: targetInput.value,
      onComplete: onCompleteSelect.value,
      deliver: deliverSelect.value,
      maxConcurrentRuns,
      host: hostSelect.value,
      program: programSelect.value,
    });
  });

  queueMicrotask(() => nameInput.focus());
  return handle;
}

/** The add-task modal: the shared task form with add chrome. The caller builds the
 *  task (buildTask) and POSTs AddTask. */
export function addTaskModal(
  projects: string[],
  defaultProject: string | null,
  callbacks: {
    onSubmit: (input: AddTaskInput) => void;
    onCancel: () => void;
    loadPrograms: (repoPath: string) => Promise<ProgramCatalog>;
    loadOnComplete: () => Promise<OnCompleteOption[]>;
    loadHosts: (repoPath: string) => Promise<HostOption[]>;
  },
): ModalHandle {
  return taskFormModal({
    title: "Add task",
    confirmLabel: "Add",
    projects,
    defaultProject,
    loadPrograms: callbacks.loadPrograms,
    loadOnComplete: callbacks.loadOnComplete,
    loadHosts: callbacks.loadHosts,
    onSubmit: callbacks.onSubmit,
    onCancel: callbacks.onCancel,
  });
}

/** The edit-task modal (#1935): the same form seeded from `task`'s current values.
 *  The caller submits the collected fields as a field-level UpdateTask patch. The
 *  project picker starts on the task's own project and can move it to another. */
export function editTaskModal(
  projects: string[],
  task: TaskData,
  callbacks: {
    onSubmit: (input: AddTaskInput) => void;
    onCancel: () => void;
    loadPrograms: (repoPath: string) => Promise<ProgramCatalog>;
    loadOnComplete: () => Promise<OnCompleteOption[]>;
    loadHosts: (repoPath: string) => Promise<HostOption[]>;
  },
): ModalHandle {
  return taskFormModal({
    title: "Edit task",
    confirmLabel: "Save",
    projects,
    defaultProject: task.project_path,
    seed: task,
    loadPrograms: callbacks.loadPrograms,
    loadOnComplete: callbacks.loadOnComplete,
    loadHosts: callbacks.loadHosts,
    onSubmit: callbacks.onSubmit,
    onCancel: callbacks.onCancel,
  });
}

/** Which host a re-rendered task form selects (#5967). The seed decides only until
 *  the user touches the field; after that the current value wins even when it is
 *  "" (Repo backend), so an explicit clear is never replaced by the seeded host. */
export function hostSelection(touched: boolean, current: string, seed: string): string {
  return touched ? current : seed;
}
