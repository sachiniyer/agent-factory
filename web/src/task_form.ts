// The task form (#2057, #1935): the add- and edit-task modal and its schedule
// picker. It is its own lazy chunk, dist/lazy/task-form.js, built by build.mjs
// and loaded by task_form_slot.ts the first time a task form opens: it is needed only
// after a click, so it stays out of the main bundle (#8798's bundle budget).
// Moved here unchanged from tasks.ts, which keeps the list; the helpers the
// list and the form share live in task_rules.ts.
//
// The task form's cron field is the friendly schedule PICKER (#2057 phase 2, the
// browser twin of ui/schedule_picker.go): a schedule type plus its contextual
// inputs, generating the cron underneath. Cron is still the stored/wire format —
// only the input UX changed — and the raw expression stays reachable as the
// picker's Custom type.

import { h } from "./dom.js";
import { asForm, field, modalChrome, type ModalHandle, projectLabel } from "./modals.js";
import { icon } from "./icon.js";
import { PROGRAM_REPO_DEFAULT, type ProgramCatalog, type ProgramChoice, programChoices } from "./programs.js";
import { SCHEDULE_TYPE_OPTIONS, type Schedule, type ScheduleType, cron as scheduleCron, cronEquivalent, describe as scheduleDescribe, parseCron, previewIsRedundant } from "./schedule.js";
import type { HostOption } from "./backends.js";
import type { OnCompleteOption, TaskData } from "./types.js";
import type { AddTaskInput } from "./tasks.js";
import { capUnavailableReason, deliverHint, deliverRefusal, onCompleteUnavailableReason, pad2, parseCapInput } from "./task_rules.js";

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
