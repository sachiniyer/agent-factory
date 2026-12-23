// `af ask` questions in the web client (#8448 PR 2): the wire shapes of the
// question routes, their calls, and the pure rules that tie an open question to
// the session that asked it. This half ships in the startup bundle, which
// esbuild emits unminified with function comments kept, so it stays small and
// its notes live here; the card that renders a question, and the rules an
// answer must fit, are the lazy chunk question_card.ts.
//
// The web answers as the operator: it sends no session_id, so the daemon stamps
// the answer as `human` — the only caller that may answer a question to human
// (docs/http-api.md "Questions"). The agent polls; nothing here writes to its
// pane.
//
//   - listOpenQuestions reads one project by its repo root, the key the session
//     rows carry (worktree.repo_path). Titles can repeat across projects; the
//     repo root is what tells their questions apart.
//   - listAnsweredQuestions reads one session's answered history: the questions
//     it asked, newest first, at most `limit` of them; `total` counts them all.
//     A question records its asker's session id (#8668) and the daemon matches
//     on `from_session_id`, so the history survives a rename and never reaches
//     a later holder of the title. One stored before that records only the
//     title (`from`), and a killed session's title can be reused, so for those
//     `since` (the session's created_at) keeps a previous holder's out.
//   - isAlreadyAnswered is the daemon's "the first answer stands" refusal (409).
//   - questionSummary is the header chip, else the question's first line.
//   - answerWords is a stored answer in words — its choices, then the quoted
//     free text — for the notice that confirms it.
//   - matchQuestions ties a question addressed to the human, asked by a session
//     (its `from_session_id`, else its title `from`), to that session in the
//     same project; an archived row never carries one. Oldest first.
//   - markOpenQuestions marks each row with its newest open question, so every
//     "needs you" surface (the rail glyph, the filter, the counts, the header
//     chip) treats it like the agent's own attention request. The daemon raises
//     that request when the agent asks, but it can clear (the user replies in
//     the pane) while the question is still open; the mark keeps the session
//     flagged until it is answered. An unchanged row keeps its object, so a read
//     that finds nothing new does not make every rail row look changed.

import { af, ApiError } from "./api.js";
import { isArchived } from "./status.js";
import type { OpenQuestionMark, SessionData } from "./types.js";

// One option of a question, as the daemon stores it (mail.QuestionOption).
export interface QuestionOption {
  label: string;
  description?: string;
}

// The answer half of a question view (daemon AnswerView).
export interface AnswerView {
  id: string;
  from: string;
  created_at: string;
  choices?: string[];
  text?: string;
}

// A question view (daemon QuestionView); field names match its JSON tags.
export interface QuestionView {
  id: string;
  repo_id: string;
  from: string;
  from_session_id?: string;
  to: string;
  created_at: string;
  question: string;
  header?: string;
  options: QuestionOption[];
  multi: boolean;
  allow_other: boolean;
  state: "open" | "answered";
  answer: AnswerView | null;
}

// A question the web shows on a session: the view, and the session it is on.
export interface QuestionEntry {
  sessionId: string;
  view: QuestionView;
}

// What AnswerQuestion takes besides the id.
export interface AnswerInput {
  choices: string[];
  text: string;
}

type QuestionRef = Pick<QuestionView, "id" | "repo_id">;

export function answerWords(q: QuestionView): string {
  const a = q.answer;
  if (!a) return "";
  const parts = [...(a.choices ?? [])];
  if (a.text && a.text.trim() !== "") parts.push(`“${a.text.trim()}”`);
  return parts.join(" · ");
}

// One session's answered questions (listAnsweredQuestions), as the view shows
// them: newest first, at most the limit, and the full count.
export interface AnsweredHistory {
  sessionId: string;
  total: number;
  questions: QuestionView[];
}

export const ANSWERED_LIMIT = 50;

export async function listAnsweredQuestions(repoPath: string, from: string, sessionId: string, since: string | undefined, token: string, limit = ANSWERED_LIMIT): Promise<{ questions: QuestionView[]; total: number }> {
  const r = await af<{ questions?: QuestionView[]; total?: number }>("ListQuestions", { repo_path: repoPath, state: "answered", from, from_session_id: sessionId, since: since || undefined, limit, order: "newest" }, token);
  const got = (r?.questions ?? []).filter((q) => q.state === "answered" && q.answer);
  if (typeof r?.total === "number") return { questions: got, total: Math.max(r.total, got.length) };
  // A daemon that predates the filter ignores from/since/limit/order and sends
  // every answered question of the project, oldest first, with no total.
  const sinceMs = since ? Date.parse(since) : NaN;
  const mine = got
    .filter((q) => q.from === from && (Number.isNaN(sinceMs) || Date.parse(q.created_at) >= sinceMs))
    .sort((a, b) => b.created_at.localeCompare(a.created_at));
  return { questions: mine.slice(0, limit), total: mine.length };
}

export async function listOpenQuestions(repoPath: string, token: string): Promise<QuestionView[]> {
  return (await af<{ questions?: QuestionView[] }>("ListQuestions", { repo_path: repoPath, state: "open" }, token))?.questions ?? [];
}

export function getQuestion(q: QuestionRef, token: string): Promise<QuestionView> {
  return af<QuestionView>("GetQuestion", { id: q.id, repo_id: q.repo_id }, token);
}

export function answerQuestion(q: QuestionRef, a: AnswerInput, token: string): Promise<QuestionView> {
  return af<QuestionView>("AnswerQuestion", { id: q.id, repo_id: q.repo_id, choices: a.choices, text: a.text || undefined }, token);
}

export function isAlreadyAnswered(e: unknown): boolean {
  return e instanceof ApiError && e.status === 409;
}

export function questionSummary(q: Pick<QuestionView, "header" | "question">): string {
  return q.header?.trim() || q.question.split("\n")[0].trim();
}

export function matchQuestions(sessions: readonly SessionData[], byRepo: ReadonlyMap<string, readonly QuestionView[]>): QuestionEntry[] {
  const out: QuestionEntry[] = [];
  for (const [repo, views] of byRepo) {
    for (const view of views) {
      if (view.to !== "human" || view.from === "human" || view.state !== "open") continue;
      const s = sessions.find((s) => s.id && (view.from_session_id ? s.id === view.from_session_id : s.title === view.from) && s.worktree?.repo_path === repo && !isArchived(s));
      if (s?.id) out.push({ sessionId: s.id, view });
    }
  }
  return out.sort(byCreated);
}

function byCreated(a: QuestionEntry, b: QuestionEntry): number {
  return a.view.created_at.localeCompare(b.view.created_at);
}

export function questionRepos(sessions: readonly SessionData[]): string[] {
  return [...new Set(sessions.filter((s) => !isArchived(s)).map((s) => s.worktree?.repo_path ?? "").filter(Boolean))].sort();
}

export function markOpenQuestions(sessions: readonly SessionData[], open: readonly QuestionEntry[]): SessionData[] {
  const newest = new Map<string, OpenQuestionMark>();
  for (const { sessionId, view } of open) newest.set(sessionId, { id: view.id, summary: questionSummary(view), created_at: view.created_at });
  return sessions.map((s) => {
    const mark = s.id ? newest.get(s.id) : undefined;
    const had = s.open_question;
    if (mark?.id === had?.id && mark?.summary === had?.summary) return s;
    const next = { ...s, open_question: mark };
    if (!mark) delete next.open_question;
    return next;
  });
}
