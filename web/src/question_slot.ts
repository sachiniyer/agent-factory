// Where the `af ask` cards mount (#8448), in the startup bundle: a panel that
// sits between the session header and its terminal ONLY while it shows a
// question. With nothing to show it is out of the DOM, so the header stays the
// terminal host's previous sibling — the #2224/#3981 layout invariant the web
// selftest pins (#8523). The cards themselves are the lazy chunk
// dist/lazy/question-card.js (question_card.ts), fetched the first time the
// selected session has a question to show — most sessions never pay for it.
// update() shows the selected session's entries and loads the chunk on first
// need (a computed specifier keeps esbuild from inlining it); one load serves
// every update that arrives meanwhile (the newest entries win), and a failed
// load is retried on the next update with something to show. mountBefore()
// names the node the panel goes before (the terminal host); place() keeps it
// there, directly above the host, exactly while a card is showing. The
// session's answered history is not in the panel (#8793): it opens from the top
// bar's "Answered questions (N)" button, and fillHistory() fills that button's
// list from the same lazy chunk, only when it is opened.

import type { QuestionCardActions } from "./question_card.js";
import type { AnsweredHistory, QuestionEntry } from "./questions.js";

type CardModule = typeof import("./question_card.js");

export class QuestionSlot {
  readonly el = document.createElement("div");
  private panel: { update(e: readonly QuestionEntry[]): void } | null = null;
  private module: Promise<CardModule> | null = null;
  private latest: readonly QuestionEntry[] = [];
  private anchor: HTMLElement | null = null;

  constructor(private readonly actions: QuestionCardActions, private readonly load: () => Promise<CardModule> = loadCardModule) {
    this.el.className = "af-questions";
    this.el.hidden = true;
  }

  mountBefore(anchor: HTMLElement): void {
    this.anchor = anchor;
    this.place();
  }

  /** Shows the selected session's open questions; none keeps the panel out of
   *  the DOM. */
  update(entries: readonly QuestionEntry[]): void {
    this.latest = entries;
    if (this.panel) {
      this.panel.update(entries);
      return this.place();
    }
    this.el.hidden = true;
    this.place();
    if (entries.length === 0) return;
    void this.chunk().then((m) => {
      if (this.panel) return;
      this.panel = new m.QuestionPanel(this.el, this.actions);
      this.panel.update(this.latest);
      this.place();
    }, () => {});
  }

  /** Fills `into` — the open "Answered questions (N)" list — with `history`,
   *  loading the cards chunk first if this page has not needed it yet. */
  fillHistory(into: HTMLElement, history: AnsweredHistory): Promise<void> {
    return this.chunk().then(
      (m) => into.replaceChildren(...m.answeredList(history)),
      () => {
        // Never an empty box: say what failed and how to try again (opening the
        // list fills it afresh).
        const note = document.createElement("p");
        note.className = "af-answered-error";
        note.textContent = "Could not load the answers. Close and open this list to try again.";
        into.replaceChildren(note);
      },
    );
  }

  /** One load serves every caller meanwhile; a failed load is retried by the
   *  next caller. */
  private chunk(): Promise<CardModule> {
    if (!this.module) {
      this.module = this.load();
      this.module.catch(() => (this.module = null));
    }
    return this.module;
  }

  private place(): void {
    const parent = this.anchor?.parentNode;
    if (!this.anchor || !parent || this.el.hidden || this.latest.length === 0) {
      this.el.remove();
      return;
    }
    if (this.el.parentNode !== parent || this.el.nextSibling !== this.anchor) parent.insertBefore(this.el, this.anchor);
  }
}

function loadCardModule(): Promise<CardModule> {
  return import(new URL("./lazy/question-card.js", import.meta.url).href) as Promise<CardModule>;
}
