// Where the `af ask` cards mount (#8448), in the startup bundle: an empty host
// between the session header and its terminal. The cards themselves are the lazy
// chunk dist/lazy/question-card.js (question_card.ts), fetched the first time the
// selected session has a question to show — most sessions never pay for it.
// update() shows the selected session's entries and loads the chunk on first
// need (a computed specifier keeps esbuild from inlining it); one load serves
// every update that arrives meanwhile (the newest entries win), and a failed
// load is retried on the next update with something to show.

import type { QuestionCardActions } from "./question_card.js";
import type { QuestionEntry } from "./questions.js";

type CardModule = typeof import("./question_card.js");

export class QuestionSlot {
  readonly el = document.createElement("div");
  private panel: { update(e: readonly QuestionEntry[]): void } | null = null;
  private loading = false;
  private latest: readonly QuestionEntry[] = [];

  constructor(private readonly actions: QuestionCardActions, private readonly load: () => Promise<CardModule> = loadCardModule) {
    this.el.className = "af-questions";
    this.el.hidden = true;
  }

  update(entries: readonly QuestionEntry[]): void {
    this.latest = entries;
    if (this.panel) return this.panel.update(entries);
    this.el.hidden = true;
    if (entries.length === 0 || this.loading) return;
    this.loading = true;
    void this.load().then(
      (m) => {
        this.panel = new m.QuestionPanel(this.el, this.actions);
        this.panel.update(this.latest);
      },
      () => {},
    ).finally(() => (this.loading = false));
  }
}

function loadCardModule(): Promise<CardModule> {
  return import(new URL("./lazy/question-card.js", import.meta.url).href) as Promise<CardModule>;
}
