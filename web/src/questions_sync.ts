// Keeps the web's `af ask` questions current (#8448 PR 2). It reads the open
// questions of every project with a live session, ties each to the session that
// asked it, and hands index.ts two things to commit together: the cards to show
// and the session rows with their open questions marked (so "needs you" sees
// them). It also owns the answer path, including the 409 a second answer gets.
//
// This file is in the startup bundle, which esbuild emits unminified and with
// member comments kept, so the rationale lives here rather than on members:
//
//   - decorate(): index.ts runs every session commit through it, so a row from
//     the daemon never drops its mark between reads.
//   - When it reads: a 15 s poll (QUESTIONS_POLL_MS) covers what nothing
//     announces, and noteSessions() schedules a debounced read whenever any
//     row's attention request changes — the daemon raises one when an agent
//     asks the human and settles it on the answer, so that change says "the
//     questions moved" without a new event type.
//   - refresh(): one read per project root; a project whose read fails keeps
//     its last listing, so a blip does not drop its cards.
//   - byRepo is the last open listing per project root; settled is every
//     question this connection saw answered. A listing read before an answer
//     landed can still call that question open, and settled is what overrules
//     it, so a late read cannot bring an answered question's card or its
//     "needs you" flag back (Codex P2 on #8522).
//   - answer(): once the answer is stored — this page's, or the standing one
//     after a 409, read back with GetQuestion — the question is settled, so its
//     card goes at once (and the panel with it when it was the last), and the
//     notice says what was answered, as the TUI's status line does: "Answered
//     '<asker>' · <answer>", or "'<asker>' was already answered · <answer>".
//     It then resolves null; any failure resolves to the error the card shows.
//   - Fencing: conn is bumped by reset() (sign-out or reconnect) and read by
//     every refresh. A read or an answer (including its 409 readback) that
//     completes on an older conn, an older read, or under another token commits
//     nothing — no hide, no notice — so a previous connection's state never
//     lands in a fresh UI (Codex P2 on #8522).

import { errorText } from "./api.js";
import {
  answerQuestion,
  answerWords,
  getQuestion,
  isAlreadyAnswered,
  listOpenQuestions,
  markOpenQuestions,
  matchQuestions,
  questionRepos,
  type AnswerInput,
  type QuestionEntry,
  type QuestionView,
} from "./questions.js";
import type { SessionData } from "./types.js";

export interface QuestionsSyncDeps {
  readToken(): string | null;
  sessions(): SessionData[];
  commit(questions: QuestionEntry[], sessions: SessionData[]): void;
  notice(message: string): void;
  /** Called once an answer is stored, so the answered history can re-read. */
  answered?(): void;
  list?: typeof listOpenQuestions;
  answer?: typeof answerQuestion;
  get?: typeof getQuestion;
  setTimer?: (fn: () => void, ms: number) => unknown;
}

export const QUESTIONS_POLL_MS = 15_000;

const STALE = "Disconnected before the answer was confirmed.";

export class QuestionsSync {
  private byRepo = new Map<string, QuestionView[]>();
  private settled = new Set<string>();
  private conn = 0;
  private read = 0;
  private sig = "";
  private timer = false;

  constructor(private readonly deps: QuestionsSyncDeps) {}

  decorate(sessions: readonly SessionData[]): { sessions: SessionData[]; questions: QuestionEntry[] } {
    const open = matchQuestions(sessions, this.byRepo);
    return { sessions: markOpenQuestions(sessions, open), questions: open };
  }

  noteSessions(sessions: readonly SessionData[]): void {
    const sig = sessions.map((s) => (s.attention ? `${s.id}@${s.attention.set_at}` : "")).join();
    if (sig !== this.sig) {
      this.sig = sig;
      this.requestRefresh();
    }
  }

  requestRefresh(): void {
    if (this.timer) return;
    this.timer = true;
    (this.deps.setTimer ?? setTimeout)(() => {
      this.timer = false;
      void this.refresh();
    }, 150);
  }

  async refresh(): Promise<void> {
    const tok = this.deps.readToken();
    if (tok === null) return;
    const conn = this.conn;
    const read = ++this.read;
    const repos = questionRepos(this.deps.sessions());
    const results = await Promise.allSettled(repos.map((r) => (this.deps.list ?? listOpenQuestions)(r, tok)));
    if (conn !== this.conn || read !== this.read || this.deps.readToken() !== tok) return;
    const next = new Map<string, QuestionView[]>();
    repos.forEach((repo, i) => {
      const r = results[i];
      const views = r.status === "fulfilled" ? r.value : this.byRepo.get(repo);
      if (views) next.set(repo, views.filter((v) => !this.settled.has(v.id)));
    });
    this.byRepo = next;
    this.commit();
  }

  async answer(entry: QuestionEntry, input: AnswerInput): Promise<string | null> {
    const tok = this.deps.readToken();
    if (tok === null) return "Not connected to the daemon.";
    const conn = this.conn;
    const stale = () => conn !== this.conn || this.deps.readToken() !== tok;
    let view: QuestionView;
    let standing = false;
    try {
      view = await (this.deps.answer ?? answerQuestion)(entry.view, input, tok);
    } catch (e) {
      if (stale()) return STALE;
      if (!isAlreadyAnswered(e)) return errorText(e);
      standing = true;
      try {
        view = await (this.deps.get ?? getQuestion)(entry.view, tok);
      } catch (e2) {
        return `Already answered, but the answer could not be read: ${errorText(e2)}`;
      }
    }
    if (stale()) return STALE;
    if (view.state !== "answered") return "The daemon did not record an answer. Try again.";
    this.settle(view.id);
    this.commit();
    const asker = view.from || entry.view.from;
    this.deps.notice(standing ? `'${asker}' was already answered · ${answerWords(view)}` : `Answered '${asker}' · ${answerWords(view)}`);
    this.requestRefresh();
    this.deps.answered?.();
    return null;
  }

  reset(): void {
    this.conn++;
    this.byRepo = new Map();
    this.settled = new Set();
    this.sig = "";
  }

  private settle(id: string): void {
    this.settled.add(id);
    for (const [repo, views] of this.byRepo) this.byRepo.set(repo, views.filter((v) => v.id !== id));
  }

  private commit(): void {
    const { sessions, questions } = this.decorate(this.deps.sessions());
    this.deps.commit(questions, sessions);
  }
}
