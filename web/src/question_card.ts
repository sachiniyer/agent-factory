// The `af ask` question card (#8448 PR 2) — a LAZY chunk, built into
// dist/lazy/question-card.js by build.mjs and loaded by question_slot.ts the
// first time a question is on screen, so the startup bundle does not carry it.
// Keep its imports to dom.ts and types: anything else it imports is bundled in.
//
// One card per open question on the selected session, between its header and
// its terminal. A single-choice question answers with one click on an option; a
// --multi question takes checkboxes and Submit; allow_other adds a free-text
// field. Once an answer lands — this page's, or one that beat it (409) — the
// question leaves the store and its card goes with it; questions_sync.ts says
// what was answered in the transient notice, as the TUI does on submit.
//
// Below the cards, the session's answered history (#8448 follow-up): a native
// <details> reading "Answered questions (N)", collapsed by default and absent
// at zero. Expanded, each entry, newest first, shows the question, the chosen
// labels and/or free text, who answered, and when. The open/closed state
// survives every update; the list inside is rebuilt only when it changes.
//
// No animation: a submit in flight disables the controls and says "Sending…".
// Built with h() only (CSP-safe, no innerHTML), so the fake DOM tests it. Its
// styles ride along below and are installed once, on first use; they read only
// --af-* tokens, like styles.css.

import { h } from "./dom.js";
import type { AnsweredHistory, AnswerInput, QuestionEntry, QuestionView } from "./questions.js";
import { formatTime } from "./time.js";

export interface QuestionCardActions {
  /** Sends the answer; resolves to an error to show, or null once the answer
   *  (or the standing one) is stored — the question has then left the store,
   *  and the panel has dropped its card. */
  answer(entry: QuestionEntry, input: AnswerInput): Promise<string | null>;
}

const CSS = `
.af-questions{flex:0 0 auto;display:flex;flex-direction:column;gap:var(--af-space-2);max-height:45vh;overflow:auto;padding:var(--af-space-2);border-bottom:calc(var(--af-space-1) * 0.25) solid var(--af-border);background:var(--af-surface)}
.af-questions[hidden]{display:none}
.af-question{display:flex;flex-direction:column;gap:var(--af-space-2);padding:var(--af-space-2) var(--af-space-3);border:calc(var(--af-space-1) * 0.25) solid var(--af-attention);border-radius:var(--af-radius-control);background:var(--af-surface-raised);color:var(--af-ink);font-size:var(--af-type-body);line-height:1.5}
.af-question-head{display:flex;align-items:center;gap:var(--af-space-2);min-width:0}
.af-question-chip{flex:0 0 auto;padding:0 var(--af-space-2);border:calc(var(--af-space-1) * 0.25) solid var(--af-attention);border-radius:var(--af-radius-control);color:var(--af-attention);font-size:var(--af-type-caption)}
.af-question-from{flex:1 1 auto;min-width:0;color:var(--af-ink-muted);font-size:var(--af-type-caption);overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.af-question-text{margin:0;white-space:pre-wrap;overflow-wrap:anywhere}
.af-question-options{display:flex;flex-wrap:wrap;gap:var(--af-space-2)}
.af-question-option,.af-question-check{display:inline-flex;flex-direction:column;align-items:flex-start;gap:calc(var(--af-space-1) * 0.5);max-width:100%;padding:var(--af-space-1) var(--af-space-2);border:calc(var(--af-space-1) * 0.25) solid var(--af-border);border-radius:var(--af-radius-control);background:var(--af-surface);color:var(--af-ink);font:inherit;text-align:left}
.af-question-check{flex-direction:row;flex-wrap:wrap;align-items:baseline;cursor:pointer}
.af-question-option{cursor:pointer}
.af-question-option:hover:not(:disabled),.af-question-option:focus-visible,.af-question-check:hover,.af-question-check:focus-within{border-color:var(--af-accent)}
.af-question-option-label{font-weight:600}
.af-question-option-desc{flex-basis:100%;color:var(--af-ink-muted);font-weight:400;font-size:var(--af-type-caption);overflow-wrap:anywhere}
.af-question-foot{display:flex;flex-wrap:wrap;align-items:center;gap:var(--af-space-2)}
.af-question-other{flex:1 1 calc(var(--af-space-4) * 8);min-width:0;padding:var(--af-space-1) var(--af-space-2);border:calc(var(--af-space-1) * 0.25) solid var(--af-border);border-radius:var(--af-radius-control);background:var(--af-surface);color:var(--af-ink);font:inherit}
.af-question-submit{padding:var(--af-space-1) var(--af-space-3);border:calc(var(--af-space-1) * 0.25) solid var(--af-accent);border-radius:var(--af-radius-control);background:var(--af-accent);color:var(--af-surface);font:inherit;cursor:pointer}
.af-question:disabled{opacity:0.6;cursor:default}
.af-question-sending{color:var(--af-ink-muted);font-size:var(--af-type-caption)}
.af-question-error{margin:0;color:var(--af-dead);font-size:var(--af-type-caption)}
.af-question-error[hidden]{display:none}
.af-answered{color:var(--af-ink);font-size:var(--af-type-body)}
.af-answered-summary{cursor:pointer;color:var(--af-ink-muted);font-size:var(--af-type-caption)}
.af-answered-summary:hover,.af-answered-summary:focus-visible{color:var(--af-ink)}
.af-answered-list{display:flex;flex-direction:column;gap:var(--af-space-2);margin:var(--af-space-2) 0 0;padding:0;list-style:none}
.af-answered-entry{display:flex;flex-direction:column;gap:var(--af-space-1);padding:var(--af-space-2) var(--af-space-3);border:calc(var(--af-space-1) * 0.25) solid var(--af-border);border-radius:var(--af-radius-control);background:var(--af-surface-raised);line-height:1.5}
.af-answered-entry .af-question-chip{border-color:var(--af-border);color:var(--af-ink-muted)}
.af-answered-answer{margin:0;font-weight:600;overflow-wrap:anywhere;white-space:pre-wrap}
.af-answered-more{margin:0;color:var(--af-ink-muted);font-size:var(--af-type-caption)}
`;

/** The answer a card's controls make, or the reason it cannot be sent yet. The
 *  rules are the daemon's (mail.ValidateAnswer), checked here so a click that
 *  could only be refused never leaves the page:
 *    - every choice is one of the labels;
 *    - a single-choice question takes one choice, or the free text instead;
 *    - free text needs allow_other;
 *    - an answer says something. */
export function buildAnswer(q: QuestionView, choices: readonly string[], other: string): AnswerInput | { error: string } {
  const text = other.trim();
  const labels = new Set(q.options.map((o) => o.label));
  const picked = choices.filter((c) => labels.has(c));
  if (text !== "" && !q.allow_other) {
    return { error: "This question takes only the listed options." };
  }
  if (!q.multi && picked.length + (text === "" ? 0 : 1) > 1) {
    return { error: "Pick one option, or write your own answer." };
  }
  if (picked.length === 0 && text === "") {
    return { error: q.multi ? "Pick at least one option." : "Pick an option." };
  }
  return { choices: picked, text };
}

/** One open question's card: its options, and a field and Submit as it takes them. */
export function questionCard(entry: QuestionEntry, actions: QuestionCardActions): HTMLElement {
  const q = entry.view;
  const card = h("section", { class: "af-question" });
  card.dataset.questionId = q.id;
  card.setAttribute("aria-label", `Question from ${q.from}`);

  const head = h("div", { class: "af-question-head" });
  if (q.header && q.header.trim() !== "") {
    head.append(h("span", { class: "af-question-chip" }, q.header.trim()));
  }
  head.append(h("span", { class: "af-question-from" }, `${q.from} asks`));
  card.append(head, h("p", { class: "af-question-text" }, q.question));

  const error = h("p", { class: "af-question-error", role: "alert" });
  error.hidden = true;
  const controls: (HTMLButtonElement | HTMLInputElement)[] = [];
  const status = h("span", { class: "af-question-sending", role: "status" });
  const boxes: HTMLInputElement[] = [];
  let other: HTMLInputElement | null = null;
  const ticked = () => boxes.filter((b) => b.checked).map((b) => b.value);

  const send = (choices: string[]): void => {
    const built = buildAnswer(q, choices, other?.value ?? "");
    if ("error" in built) {
      error.textContent = built.error;
      error.hidden = false;
      return;
    }
    error.hidden = true;
    for (const c of controls) c.disabled = true;
    status.textContent = "Sending…";
    void actions.answer(entry, built).then((msg) => {
      // A success has already removed this card with its question; only a
      // failure lands here with a card still on screen to re-enable.
      status.textContent = "";
      if (msg !== null) {
        for (const c of controls) c.disabled = false;
        error.textContent = msg;
        error.hidden = false;
      }
    });
  };

  const options = h("div", { class: "af-question-options" });
  for (const opt of q.options) {
    const label = h("span", { class: "af-question-option-label" }, opt.label);
    const desc = opt.description?.trim() ? h("span", { class: "af-question-option-desc" }, opt.description.trim()) : "";
    if (q.multi) {
      const box = h("input", { type: "checkbox", class: "af-question-box", value: opt.label });
      boxes.push(box);
      controls.push(box);
      options.append(h("label", { class: "af-question-check" }, box, label, desc));
    } else {
      const btn = h("button", { type: "button", class: "af-question-option" }, label, desc);
      btn.addEventListener("click", () => send([opt.label]));
      controls.push(btn);
      options.append(btn);
    }
  }
  card.append(options);

  const foot = h("div", { class: "af-question-foot" });
  if (q.allow_other) {
    const field = h("input", { type: "text", class: "af-question-other", placeholder: q.multi ? "Add your own answer (optional)…" : "Or write your own answer…" });
    field.setAttribute("aria-label", "Other answer");
    field.maxLength = 2000;
    field.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" && !ev.isComposing) {
        ev.preventDefault();
        send(ticked());
      }
    });
    other = field;
    controls.push(field);
    foot.append(field);
  }
  if (q.multi || q.allow_other) {
    const submit = h("button", { type: "button", class: "af-question-submit" }, q.multi ? "Submit" : "Send");
    submit.addEventListener("click", () => send(ticked()));
    controls.push(submit);
    foot.append(submit);
  }
  foot.append(status);
  card.append(foot, error);
  return card;
}

/** An answer in words: its choices, then the quoted free text. */
export function answeredWords(q: QuestionView): string {
  const a = q.answer;
  if (!a) return "";
  const parts = [...(a.choices ?? [])];
  if (a.text && a.text.trim() !== "") parts.push(`“${a.text.trim()}”`);
  return parts.join(" · ");
}

/** One answered question in the history list. */
export function answeredEntry(q: QuestionView, now: Date = new Date()): HTMLElement {
  const li = h("li", { class: "af-answered-entry" });
  li.dataset.questionId = q.id;
  const head = h("div", { class: "af-question-head" });
  if (q.header && q.header.trim() !== "") head.append(h("span", { class: "af-question-chip" }, q.header.trim()));
  const by = q.answer ? `Answered by ${q.answer.from} · ${formatTime(q.answer.created_at, now)}` : "";
  head.append(h("span", { class: "af-question-from" }, by));
  li.append(head, h("p", { class: "af-question-text" }, q.question), h("p", { class: "af-answered-answer" }, answeredWords(q)));
  return li;
}

/** The collapsed "Answered questions (N)" list. */
export function answeredSummary(total: number): string {
  return `Answered questions (${total})`;
}

/** The selected session's cards inside `host`, kept across store updates: a
 *  card is built once per question and dropped when the question leaves the
 *  store (answered, or its session gone), so a half-ticked checkbox list or a
 *  half-typed answer survives every unrelated session event. */
export class QuestionPanel {
  private readonly cards = new Map<string, HTMLElement>();
  private answered: HTMLDetailsElement | null = null;
  private answeredSig = "";

  constructor(readonly el: HTMLElement, private readonly actions: QuestionCardActions) {
    if (typeof document !== "undefined" && document.head && !document.getElementById("af-question-css")) {
      const style = h("style", { id: "af-question-css" }, CSS);
      document.head.append(style);
    }
  }

  /** Shows exactly `entries` (the selected session's), in order, then its
   *  answered history when it has one. */
  update(entries: readonly QuestionEntry[], history: AnsweredHistory | null = null): void {
    const keep = new Set(entries.map((e) => e.view.id));
    for (const [id, el] of this.cards) {
      if (!keep.has(id)) {
        el.remove();
        this.cards.delete(id);
      }
    }
    let prev: HTMLElement | null = null;
    for (const entry of entries) {
      let el = this.cards.get(entry.view.id);
      if (!el) {
        el = questionCard(entry, this.actions);
        this.cards.set(entry.view.id, el);
      }
      const want: Node | null = prev ? prev.nextSibling : this.el.firstChild;
      if (want !== el) this.el.insertBefore(el, want);
      prev = el;
    }
    this.updateAnswered(history && history.total > 0 ? history : null);
    this.el.hidden = entries.length === 0 && this.answered === null;
  }

  private updateAnswered(history: AnsweredHistory | null): void {
    if (!history) {
      this.answered?.remove();
      this.answered = null;
      this.answeredSig = "";
      return;
    }
    if (!this.answered) {
      this.answered = h("details", { class: "af-answered" });
      this.answeredSig = "";
    }
    const d = this.answered;
    if (this.el.lastChild !== d) this.el.append(d);
    const sig = `${history.sessionId}:${history.total}:${history.questions.map((q) => `${q.id}@${q.answer?.created_at ?? ""}`).join(",")}`;
    if (sig === this.answeredSig) return;
    this.answeredSig = sig;
    const open = d.open;
    d.replaceChildren(h("summary", { class: "af-answered-summary" }, answeredSummary(history.total)));
    const list = h("ul", { class: "af-answered-list" });
    for (const q of history.questions) list.append(answeredEntry(q));
    d.append(list);
    if (history.total > history.questions.length) {
      d.append(h("p", { class: "af-answered-more" }, `Showing the newest ${history.questions.length} · af ask list --state answered lists the rest`));
    }
    d.open = open;
  }
}
