// Keeps the web's `af ask` questions current (#8448 PR 2). It reads the open
// questions of every project with a live session, ties each to the session that
// asked it, and hands index.ts two things to commit together: the cards to show
// and the session rows with their open questions marked (so "needs you" sees
// them). It also owns the answer path, including the 409 a second answer gets.
//
// When it reads: on a poll, and soon after any session's attention request
// changes — the daemon raises one when an agent asks the human and settles it
// when the question is answered, so that change is the event that says "the
// questions moved" without a new event type. Reads are fenced: a slow read that
// lands after a newer one is dropped, never committed over it.

import { errorText } from "./api.js";
import { createLatestRequestGate } from "./refetch.js";
import {
  answerQuestion,
  getQuestion,
  isAlreadyAnswered,
  listOpenQuestions,
  markOpenQuestions,
  matchQuestions,
  mergeQuestionEntries,
  questionRepos,
  type AnswerInput,
  type QuestionEntry,
  type QuestionView,
} from "./questions.js";
import type { SessionData } from "./types.js";

export interface QuestionsSyncDeps {
  readToken(): string | null;
  /** The current session rows (marked or not; marks are recomputed). */
  sessions(): SessionData[];
  /** Commits the cards and the marked rows together. */
  commit(questions: QuestionEntry[], sessions: SessionData[]): void;
  list?: typeof listOpenQuestions;
  answer?: typeof answerQuestion;
  get?: typeof getQuestion;
  setTimer?: (fn: () => void, ms: number) => unknown;
}

/** How soon after an attention change the questions are re-read. Short: the
 *  change usually IS a question being asked or answered. */
export const QUESTIONS_EVENT_DEBOUNCE_MS = 150;

/** The background poll. Covers what no attention change announces — a question
 *  asked while the session already had a request up, one answered from the CLI
 *  while the user had dismissed the flag. One small read per project. */
export const QUESTIONS_POLL_MS = 15_000;

export class QuestionsSync {
  private byRepo = new Map<string, QuestionView[]>();
  private kept: QuestionEntry[] = [];
  private readonly gate = createLatestRequestGate();
  private attentionSig = "";
  private timer: unknown = null;

  constructor(private readonly deps: QuestionsSyncDeps) {}

  /** The rows with their open questions marked, and the cards that go with
   *  them, for `sessions` as they stand now. index.ts runs every session commit
   *  through this, so a row from the daemon never drops its mark between reads. */
  decorate(sessions: readonly SessionData[]): { sessions: SessionData[]; questions: QuestionEntry[] } {
    const live = new Set(sessions.map((s) => s.id));
    this.kept = this.kept.filter((e) => live.has(e.sessionId));
    const keptIds = new Set(this.kept.map((e) => e.view.id));
    const open = matchQuestions(sessions, this.byRepo).filter((e) => !keptIds.has(e.view.id));
    return { sessions: markOpenQuestions(sessions, open), questions: mergeQuestionEntries(open, this.kept) };
  }

  /** Called with each committed session list: a change in any row's attention
   *  request schedules a read. */
  noteSessions(sessions: readonly SessionData[]): void {
    const sig = sessions.map((s) => (s.attention ? `${s.id}@${s.attention.set_at}` : "")).filter(Boolean).join(",");
    if (sig === this.attentionSig) return;
    this.attentionSig = sig;
    this.requestRefresh();
  }

  /** A debounced read: a burst of session events costs one. */
  requestRefresh(): void {
    if (this.timer !== null) return;
    const set = this.deps.setTimer ?? ((fn, ms) => setTimeout(fn, ms));
    this.timer = set(() => {
      this.timer = null;
      void this.refresh();
    }, QUESTIONS_EVENT_DEBOUNCE_MS);
  }

  /** Reads every live project's open questions and commits them. A project whose
   *  read fails keeps what was last read for it, so a blip does not drop its
   *  cards; a project with no live session any more is forgotten. */
  async refresh(): Promise<void> {
    const tok = this.deps.readToken();
    if (tok === null) return;
    const request = this.gate.begin();
    const repos = questionRepos(this.deps.sessions());
    const list = this.deps.list ?? listOpenQuestions;
    const results = await Promise.allSettled(repos.map((r) => list(r, tok)));
    if (!request.isCurrent() || this.deps.readToken() !== tok) return;
    const next = new Map<string, QuestionView[]>();
    repos.forEach((repo, i) => {
      const r = results[i];
      if (r.status === "fulfilled") next.set(repo, r.value);
      else if (this.byRepo.has(repo)) next.set(repo, this.byRepo.get(repo)!);
    });
    this.byRepo = next;
    this.commit();
  }

  /** Answers as the operator. Resolves to null once the stored answer is
   *  committed — this page's, or the standing one when another client answered
   *  first (409) — or to the error to show on the card. */
  async answer(entry: QuestionEntry, input: AnswerInput): Promise<string | null> {
    const tok = this.deps.readToken();
    if (tok === null) return "Not connected to the daemon.";
    let view: QuestionView;
    try {
      view = await (this.deps.answer ?? answerQuestion)(entry.view, input, tok);
    } catch (e) {
      if (!isAlreadyAnswered(e)) return errorText(e);
      try {
        view = await (this.deps.get ?? getQuestion)(entry.view, tok);
      } catch (e2) {
        return `Already answered, but the answer could not be read: ${errorText(e2)}`;
      }
    }
    if (view.state !== "answered" || !view.answer) {
      return "The daemon did not record an answer. Try again.";
    }
    this.kept = [...this.kept.filter((e) => e.view.id !== view.id), { sessionId: entry.sessionId, view }];
    this.commit();
    // The session may have another open question; read again so it shows.
    this.requestRefresh();
    return null;
  }

  /** Drops an answered card. An open one cannot be dismissed — it is answered. */
  dismiss(entry: QuestionEntry): void {
    const before = this.kept.length;
    this.kept = this.kept.filter((e) => e.view.id !== entry.view.id);
    if (this.kept.length !== before) this.commit();
  }

  /** Forgets everything (sign-out), and disowns any read in flight. */
  reset(): void {
    this.gate.invalidate();
    this.byRepo = new Map();
    this.kept = [];
    this.attentionSig = "";
  }

  private commit(): void {
    const { sessions, questions } = this.decorate(this.deps.sessions());
    this.deps.commit(questions, sessions);
  }
}
