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
// session's answered history (a collapsed "Answered questions (N)" list) rides
// in the same panel and chunk, so a session with history but no open question
// shows the panel too, and one with neither keeps it out of the DOM.

import type { QuestionCardActions } from "./question_card.js";
import type { AnsweredHistory, QuestionEntry } from "./questions.js";

type CardModule = typeof import("./question_card.js");

export class QuestionSlot {
  readonly el = document.createElement("div");
  private panel: { update(e: readonly QuestionEntry[], h: AnsweredHistory | null): void } | null = null;
  private loading = false;
  private latest: readonly QuestionEntry[] = [];
  private history: AnsweredHistory | null = null;
  private anchor: HTMLElement | null = null;

  constructor(private readonly actions: QuestionCardActions, private readonly load: () => Promise<CardModule> = loadCardModule) {
    this.el.className = "af-questions";
    this.el.hidden = true;
  }

  mountBefore(anchor: HTMLElement): void {
    this.anchor = anchor;
    this.place();
  }

  update(entries: readonly QuestionEntry[], history: AnsweredHistory | null = null): void {
    this.latest = entries;
    this.history = history && history.total > 0 ? history : null;
    if (this.panel) {
      this.panel.update(entries, this.history);
      return this.place();
    }
    this.el.hidden = true;
    this.place();
    if (!this.showing() || this.loading) return;
    this.loading = true;
    void this.load().then(
      (m) => {
        this.panel = new m.QuestionPanel(this.el, this.actions);
        this.panel.update(this.latest, this.history);
        this.place();
      },
      () => {},
    ).finally(() => (this.loading = false));
  }

  private showing(): boolean {
    return this.latest.length > 0 || this.history !== null;
  }

  private place(): void {
    const parent = this.anchor?.parentNode;
    if (!this.anchor || !parent || this.el.hidden || !this.showing()) {
      this.el.remove();
      return;
    }
    if (this.el.parentNode !== parent || this.el.nextSibling !== this.anchor) parent.insertBefore(this.el, this.anchor);
  }
}

function loadCardModule(): Promise<CardModule> {
  return import(new URL("./lazy/question-card.js", import.meta.url).href) as Promise<CardModule>;
}
