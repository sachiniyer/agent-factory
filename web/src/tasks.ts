import { formatTime } from "./time.js";
import { actionsDisclosure } from "./components.js";
import { recoveryScreen } from "./recovery.js";
import { capUnavailableReason, pad2 } from "./task_rules.js";
// Shared with the task form, which is a lazy chunk: a leaf module keeps the
// list's imports out of it.
export { capUnavailableReason, deliverHint, deliverRefusal, onCompleteUnavailableReason, pad2, parseCapInput } from "./task_rules.js";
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
// The task form and its schedule picker live in task_form.ts, a lazy chunk
// loaded the first time a form opens (task_form_slot.ts); the rules both share
// are in task_rules.ts.

import { h } from "./dom.js";
import { field } from "./modals.js";
import { icon, type IconName } from "./icon.js";
import { type Schedule, cronEquivalent, parseCron } from "./schedule.js";
import type { TaskData } from "./types.js";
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

