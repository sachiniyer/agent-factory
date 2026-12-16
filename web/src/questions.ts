// `af ask` questions in the web client (#8448 PR 2): the wire shapes of the
// question routes, their calls, and the pure rules that tie an open question
// to the session that asked it. DOM-free, so the matching and the answer
// rules are unit-tested (questions.test.ts) without a browser; the card that
// renders a question lives in question_card.ts.
//
// The web answers as the operator: it sends no session_id, so the daemon stamps
// the answer as `human` — the only caller that may answer a question to human
// (docs/http-api.md "Questions"). The agent polls for the answer; nothing here
// writes to its pane.

import { af, ApiError } from "./api.js";
import { isArchived } from "./status.js";
import type { OpenQuestionMark, SessionData } from "./types.js";

/** One option of a question, as the daemon stores it (mail.QuestionOption). */
export interface QuestionOption {
  label: string;
  description?: string;
}

/** The answer half of a question view (daemon AnswerView). */
export interface AnswerView {
  id: string;
  from: string;
  created_at: string;
  choices?: string[];
  text?: string;
}

/** A question view (daemon QuestionView); field names match its JSON tags. */
export interface QuestionView {
  id: string;
  repo_id: string;
  from: string;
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

/** A question the web shows on a session: the view, and the session it is on. */
export interface QuestionEntry {
  sessionId: string;
  view: QuestionView;
}

/** What AnswerQuestion takes besides the id. */
export interface AnswerInput {
  choices: string[];
  text: string;
}

/** The open questions to the human in one project, named by its repo root. The
 *  project is the one the session rows carry (worktree.repo_path), so every
 *  view that comes back belongs to that project's sessions — titles can repeat
 *  across projects, and the repo root is what tells them apart. */
export async function listOpenQuestions(repoPath: string, token: string, signal?: AbortSignal): Promise<QuestionView[]> {
  const data = await af<{ questions?: QuestionView[] }>("ListQuestions", { repo_path: repoPath, state: "open" }, token, signal);
  return data?.questions ?? [];
}

/** Reads one question as the operator (its addressee). */
export function getQuestion(view: Pick<QuestionView, "id" | "repo_id">, token: string): Promise<QuestionView> {
  return af<QuestionView>("GetQuestion", { id: view.id, repo_id: view.repo_id }, token);
}

/** Answers a question as the operator and returns the stored, answered view. */
export function answerQuestion(view: Pick<QuestionView, "id" | "repo_id">, answer: AnswerInput, token: string): Promise<QuestionView> {
  const body: Record<string, unknown> = { id: view.id, repo_id: view.repo_id };
  if (answer.choices.length > 0) body.choices = answer.choices;
  if (answer.text !== "") body.text = answer.text;
  return af<QuestionView>("AnswerQuestion", body, token);
}

/** The daemon's "the first answer stands" refusal: someone (another tab, the
 *  CLI, the TUI) answered first. The card then shows the standing answer. */
export function isAlreadyAnswered(e: unknown): boolean {
  return e instanceof ApiError && e.status === 409;
}

/** The question's short name: its header chip, else its first line. */
export function questionSummary(q: Pick<QuestionView, "header" | "question">): string {
  const header = (q.header ?? "").trim();
  if (header !== "") return header;
  return (q.question.split("\n")[0] ?? "").trim();
}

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

/** Matches each project's open questions to the live session that asked them.
 *  A question is on a session when it is addressed to the human, was asked by a
 *  session (its `from` is the session's title), and came from that session's
 *  project. Archived rows never carry one: their questions stay open for the
 *  CLI, but an archived session is not asking anything of anyone right now.
 *  Returns entries oldest first, the order the daemon lists them in. */
export function matchQuestions(sessions: readonly SessionData[], byRepo: ReadonlyMap<string, readonly QuestionView[]>): QuestionEntry[] {
  const out: QuestionEntry[] = [];
  for (const [repoPath, views] of byRepo) {
    for (const view of views) {
      if (view.to !== "human" || view.from === "human" || view.state !== "open") continue;
      const owner = sessions.find((s) => s.id && s.title === view.from && s.worktree?.repo_path === repoPath && !isArchived(s));
      if (owner?.id) out.push({ sessionId: owner.id, view });
    }
  }
  out.sort((a, b) => a.view.created_at.localeCompare(b.view.created_at));
  return out;
}

/** The repo roots whose questions the web reads: each live session's project. */
export function questionRepos(sessions: readonly SessionData[]): string[] {
  const roots = new Set<string>();
  for (const s of sessions) {
    const root = s.worktree?.repo_path;
    if (root && !isArchived(s)) roots.add(root);
  }
  return [...roots].sort();
}

/** The sessions with each one's newest open question marked on it, so every
 *  "needs you" surface (the rail glyph, the filter, the counts, the header chip)
 *  sees an open question exactly as it sees the agent's own attention request.
 *  The daemon raises that request when the agent asks, but the request can clear
 *  (the user replies in the pane) while the question is still open; the mark is
 *  what keeps the session flagged until it is answered.
 *
 *  A row whose mark did not change is returned as the same object, so a refresh
 *  that finds nothing new does not make every rail row look changed. */
export function markOpenQuestions(sessions: readonly SessionData[], entries: readonly QuestionEntry[]): SessionData[] {
  const newest = new Map<string, OpenQuestionMark>();
  for (const e of entries) {
    if (e.view.state !== "open") continue;
    newest.set(e.sessionId, { id: e.view.id, summary: questionSummary(e.view), created_at: e.view.created_at });
  }
  return sessions.map((s) => {
    const mark = s.id ? newest.get(s.id) : undefined;
    const had = s.open_question;
    if (!mark && !had) return s;
    if (mark && had && had.id === mark.id && had.summary === mark.summary) return s;
    if (!mark) {
      const { open_question: _drop, ...rest } = s;
      return rest;
    }
    return { ...s, open_question: mark };
  });
}

/** The cards to show: the open questions just read, plus the ones this page
 *  answered (or found answered) that the user has not dismissed yet, so the
 *  stored answer stays on screen after Submit instead of the card vanishing. */
export function mergeQuestionEntries(open: readonly QuestionEntry[], kept: readonly QuestionEntry[]): QuestionEntry[] {
  const keptIds = new Set(kept.map((e) => e.view.id));
  const out = [...open.filter((e) => !keptIds.has(e.view.id)), ...kept];
  out.sort((a, b) => a.view.created_at.localeCompare(b.view.created_at));
  return out;
}
