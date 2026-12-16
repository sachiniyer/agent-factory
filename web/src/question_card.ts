// The `af ask` question card (#8448 PR 2): one card per open question on the
// selected session, shown between its header and its terminal. A single-choice
// question answers with one click on an option; a --multi question takes
// checkboxes and Submit; allow_other adds a free-text field. After an answer
// lands — this page's, or one that beat it (409) — the card shows the stored
// answer until the user dismisses it.
//
// No animation: a submit in flight disables the controls and says "Sending…".
// Built with h() only (CSP-safe, no innerHTML), so the fake DOM tests it.

import { h } from "./dom.js";
import { icon } from "./icon.js";
import { buildAnswer, type AnswerInput, type QuestionEntry, type QuestionView } from "./questions.js";

export interface QuestionCardActions {
  /** Sends the answer; resolves to an error to show, or null once the answer
   *  (or the standing one) is in the store — the panel then redraws the card. */
  answer(entry: QuestionEntry, input: AnswerInput): Promise<string | null>;
  /** Drops an answered card from view. */
  dismiss(entry: QuestionEntry): void;
}

/** The stored answer in words: the choices, then the free text. */
export function answerWords(q: QuestionView): string {
  const a = q.answer;
  if (!a) return "";
  const parts = [...(a.choices ?? [])];
  if (a.text && a.text.trim() !== "") parts.push(`“${a.text.trim()}”`);
  return parts.join(" · ");
}

/** One card. Open: the controls; answered: the stored answer and a dismiss. */
export function questionCard(entry: QuestionEntry, actions: QuestionCardActions): HTMLElement {
  const q = entry.view;
  const card = h("section", { class: "af-question" });
  card.dataset.questionId = q.id;
  card.dataset.state = q.state;
  card.setAttribute("aria-label", `Question from ${q.from}`);

  const head = h("div", { class: "af-question-head" });
  if (q.header && q.header.trim() !== "") {
    head.append(h("span", { class: "af-question-chip" }, q.header.trim()));
  }
  head.append(h("span", { class: "af-question-from" }, `${q.from} asks`));
  card.append(head, h("p", { class: "af-question-text" }, q.question));

  if (q.state === "answered" && q.answer) {
    const dismiss = h("button", { type: "button", class: "af-question-dismiss", title: "Dismiss" }, icon("x"));
    dismiss.setAttribute("aria-label", "Dismiss answered question");
    dismiss.addEventListener("click", () => actions.dismiss(entry));
    head.append(dismiss);
    card.append(h("p", { class: "af-question-answer", role: "status" },
      h("span", { class: "af-question-answer-label" }, "Answered: "), answerWords(q)));
    return card;
  }

  const error = h("p", { class: "af-question-error", role: "alert" });
  error.hidden = true;
  const controls: (HTMLButtonElement | HTMLInputElement)[] = [];
  const status = h("span", { class: "af-question-sending", role: "status" });

  let other: HTMLInputElement | null = null;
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
      // A success redraws the card from the store; only a failure lands here
      // with a card still on screen to re-enable.
      status.textContent = "";
      if (msg !== null) {
        for (const c of controls) c.disabled = false;
        error.textContent = msg;
        error.hidden = false;
      }
    });
  };

  const options = h("div", { class: "af-question-options" });
  const boxes: HTMLInputElement[] = [];
  for (const opt of q.options) {
    const desc = opt.description && opt.description.trim() !== ""
      ? h("span", { class: "af-question-option-desc" }, opt.description.trim()) : null;
    if (q.multi) {
      const box = h("input", { type: "checkbox", class: "af-question-box", value: opt.label });
      boxes.push(box);
      controls.push(box);
      const row = h("label", { class: "af-question-check" }, box, h("span", { class: "af-question-option-label" }, opt.label));
      if (desc) row.append(desc);
      options.append(row);
    } else {
      const btn = h("button", { type: "button", class: "af-question-option" }, h("span", { class: "af-question-option-label" }, opt.label));
      if (desc) btn.append(desc);
      btn.dataset.label = opt.label;
      btn.addEventListener("click", () => send([opt.label]));
      controls.push(btn);
      options.append(btn);
    }
  }
  card.append(options);

  const foot = h("div", { class: "af-question-foot" });
  if (q.allow_other) {
    other = h("input", { type: "text", class: "af-question-other", placeholder: q.multi ? "Add your own answer (optional)…" : "Or write your own answer…" });
    other.setAttribute("aria-label", "Other answer");
    other.maxLength = 2000;
    controls.push(other);
    foot.append(other);
  }
  if (q.multi || q.allow_other) {
    const submit = h("button", { type: "button", class: "af-question-submit" }, q.multi ? "Submit" : "Send");
    submit.addEventListener("click", () => send(q.multi ? boxes.filter((b) => b.checked).map((b) => b.value) : []));
    controls.push(submit);
    foot.append(submit);
  }
  if (other) {
    const field = other;
    field.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" && !ev.isComposing) {
        ev.preventDefault();
        send(q.multi ? boxes.filter((b) => b.checked).map((b) => b.value) : []);
      }
    });
  }
  foot.append(status);
  card.append(foot, error);
  return card;
}

/** The selected session's cards, kept across store updates: a card is rebuilt
 *  only when its question's state changes, so a half-ticked checkbox list or a
 *  half-typed answer survives every unrelated session event. */
export class QuestionPanel {
  readonly el: HTMLElement;
  private readonly cards = new Map<string, { state: string; el: HTMLElement }>();

  constructor(private readonly actions: QuestionCardActions) {
    this.el = h("div", { class: "af-questions" });
    this.el.hidden = true;
  }

  /** Shows exactly `entries` (the selected session's), in order. */
  update(entries: readonly QuestionEntry[]): void {
    const keep = new Set(entries.map((e) => e.view.id));
    for (const [id, card] of this.cards) {
      if (!keep.has(id)) {
        card.el.remove();
        this.cards.delete(id);
      }
    }
    let prev: HTMLElement | null = null;
    for (const entry of entries) {
      let card = this.cards.get(entry.view.id);
      if (!card || card.state !== entry.view.state) {
        const el = questionCard(entry, this.actions);
        if (card) {
          this.el.insertBefore(el, card.el);
          card.el.remove();
        }
        card = { state: entry.view.state, el };
        this.cards.set(entry.view.id, card);
      }
      const want: Node | null = prev ? prev.nextSibling : this.el.firstChild;
      if (want !== card.el) this.el.insertBefore(card.el, want);
      prev = card.el;
    }
    this.el.hidden = entries.length === 0;
  }
}
