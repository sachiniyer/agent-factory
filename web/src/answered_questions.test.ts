// Tests for the selected session's answered `af ask` history (#8448 follow-up):
// the read and its fallback for an older daemon, the sync's fencing, and the
// collapsed "Answered questions (N)" list in the question panel and slot.

import { test } from "node:test";
import assert from "node:assert/strict";

import { AnsweredSync } from "./answered_sync.js";
import { installFakeDom, type FakeElement } from "./fakedom.js";
import { answeredEntry, answeredSummary, answeredWords, QuestionPanel } from "./question_card.js";
import { QuestionSlot } from "./question_slot.js";
import { listAnsweredQuestions, type AnsweredHistory, type QuestionView } from "./questions.js";
import { Liveness, type SessionData } from "./types.js";

const fake = (el: HTMLElement): FakeElement => el as unknown as FakeElement;
const flush = () => new Promise((r) => setTimeout(r, 0));

function answered(id: string, over: Partial<QuestionView> = {}): QuestionView {
  return {
    id,
    repo_id: "abc123",
    from: "worker",
    to: "human",
    created_at: "2026-12-16T10:00:00Z",
    question: "Which database should I use?",
    header: "Database",
    options: [{ label: "Postgres" }, { label: "SQLite" }],
    multi: false,
    allow_other: true,
    state: "answered",
    answer: { id: `a-${id}`, from: "human", created_at: "2026-12-16T10:05:00Z", choices: ["Postgres"] },
    ...over,
  };
}

function session(over: Partial<SessionData> = {}): SessionData {
  return {
    id: "s-worker",
    title: "worker",
    branch: "b",
    created_at: "2026-12-16T09:00:00Z",
    liveness: Liveness.Ready,
    worktree: { repo_path: "/repo/a" },
    ...over,
  } as SessionData;
}

function history(total: number, questions = [answered("q1")]): AnsweredHistory {
  return { sessionId: "s-worker", total, questions };
}

async function withFetch<T>(body: unknown, fn: (calls: unknown[]) => Promise<T>): Promise<T> {
  const calls: unknown[] = [];
  const orig = globalThis.fetch;
  globalThis.fetch = (async (_url: string, init: RequestInit) => {
    calls.push(JSON.parse(String(init.body)));
    return new Response(JSON.stringify({ data: body }), { status: 200, headers: { "content-type": "application/json" } });
  }) as typeof fetch;
  try {
    return await fn(calls);
  } finally {
    globalThis.fetch = orig;
  }
}

test("listAnsweredQuestions asks for one session's answered questions, newest first, bounded", async () => {
  await withFetch({ questions: [answered("q2"), answered("q1")], total: 7 }, async (calls) => {
    const got = await listAnsweredQuestions("/repo/a", "worker", "s-worker", "2026-12-16T09:00:00Z", "tok", 2);
    assert.deepEqual(calls[0], { repo_path: "/repo/a", state: "answered", from: "worker", from_session_id: "s-worker", since: "2026-12-16T09:00:00Z", limit: 2, order: "newest" });
    assert.deepEqual(got.questions.map((q) => q.id), ["q2", "q1"]);
    assert.equal(got.total, 7);
  });
});

test("listAnsweredQuestions filters client-side when the daemon predates the filter", async () => {
  const rows = [
    answered("old-holder", { created_at: "2026-12-15T10:00:00Z" }), // a previous session under the same title
    answered("other", { from: "someone-else", created_at: "2026-12-16T11:00:00Z" }),
    answered("q1", { created_at: "2026-12-16T10:00:00Z" }),
    answered("q2", { created_at: "2026-12-16T12:00:00Z" }),
  ];
  await withFetch({ questions: rows }, async () => {
    const got = await listAnsweredQuestions("/repo/a", "worker", "s-worker", "2026-12-16T09:00:00Z", "tok", 1);
    assert.deepEqual(got.questions.map((q) => q.id), ["q2"]);
    assert.equal(got.total, 2);
  });
});

test("the sync reads the selected session, drops a stale read, and clears on a new selection", async () => {
  let selected: SessionData | null = session();
  const commits: (AnsweredHistory | null)[] = [];
  const pending: { args: unknown[]; resolve: (v: { questions: QuestionView[]; total: number }) => void }[] = [];
  const sync = new AnsweredSync({
    readToken: () => "tok",
    selected: () => selected,
    commit: (h) => commits.push(h),
    list: ((...args: unknown[]) => new Promise((resolve) => pending.push({ args, resolve }))) as never,
  });
  sync.note();
  assert.deepEqual(pending[0].args.slice(0, 4), ["/repo/a", "worker", "s-worker", "2026-12-16T09:00:00Z"]);
  // The selection moves before the first read lands: its result is dropped.
  selected = session({ id: "s-other", title: "other" });
  sync.note();
  pending[0].resolve({ questions: [answered("q1")], total: 1 });
  await flush();
  assert.equal(commits.length, 0, "a stale read commits nothing");
  pending[1].resolve({ questions: [answered("q9", { from: "other" })], total: 1 });
  await flush();
  assert.equal(commits.length, 1);
  assert.equal(commits[0]?.sessionId, "s-other");
  // An identical re-read commits nothing; a new selection clears at once.
  void sync.refresh();
  pending[2].resolve({ questions: [answered("q9", { from: "other" })], total: 1 });
  await flush();
  assert.equal(commits.length, 1);
  selected = session({ id: "s-third", title: "third" });
  sync.note();
  await flush();
  assert.equal(commits.at(-1), null, "the previous session's history leaves with its selection");
  pending[3].resolve({ questions: [], total: 0 });
  await flush();
  assert.equal(commits.at(-1), null);
});

test("an answered entry shows the question, the answer, who answered and when", () => {
  const { restore } = installFakeDom();
  try {
    const q = answered("q1", { answer: { id: "a1", from: "human", created_at: "2026-12-16T10:05:00Z", choices: ["Postgres"], text: "and keep SQLite for tests" } });
    q.multi = true;
    const li = fake(answeredEntry(q, new Date("2026-12-16T10:15:00Z")));
    assert.equal(li.querySelector(".af-question-chip")?.textContent, "Database");
    assert.equal(li.querySelector(".af-question-text")?.textContent, "Which database should I use?");
    assert.equal(li.querySelector(".af-answered-answer")?.textContent, "Postgres · “and keep SQLite for tests”");
    assert.equal(li.querySelector(".af-question-from")?.textContent, "Answered by human · 10m ago");
    assert.equal(answeredWords(answered("t", { answer: { id: "a", from: "human", created_at: "", text: "neither" } })), "“neither”");
    assert.equal(answeredSummary(3), "Answered questions (3)");
  } finally {
    restore();
  }
});

test("the panel shows a collapsed list after the cards, keeps it open across updates, and drops it at zero", () => {
  const { restore } = installFakeDom();
  try {
    const host = document.createElement("div");
    const panel = new QuestionPanel(host, { answer: async () => null });
    const el = fake(host);
    panel.update([], history(2, [answered("q2"), answered("q1")]));
    assert.equal(el.hidden, false, "history alone shows the panel");
    const d = el.querySelector(".af-answered")!;
    assert.equal(d.open, false, "collapsed by default");
    assert.equal(d.querySelector(".af-answered-summary")?.textContent, "Answered questions (2)");
    assert.deepEqual(d.querySelectorAll(".af-answered-entry").map((e) => e.dataset.questionId), ["q2", "q1"]);
    d.open = true;
    panel.update([], history(3, [answered("q3"), answered("q2"), answered("q1")]));
    assert.equal(el.querySelector(".af-answered"), d);
    assert.equal(d.open, true, "the user's expand survives a refresh");
    assert.equal(d.querySelector(".af-answered-summary")?.textContent, "Answered questions (3)");
    panel.update([], history(60, [answered("q3")]));
    assert.match(d.querySelector(".af-answered-more")?.textContent ?? "", /^Showing the newest 1 · /);
    panel.update([], null);
    assert.equal(el.querySelector(".af-answered"), null);
    assert.equal(el.hidden, true, "nothing open and no history: hidden");
  } finally {
    restore();
  }
});

test("the slot mounts for history alone and leaves the DOM when there is none (#8523)", async () => {
  const { restore } = installFakeDom();
  try {
    let loads = 0;
    const slot = new QuestionSlot({ answer: async () => null }, () => {
      loads++;
      return Promise.resolve({ QuestionPanel } as never);
    });
    const el = fake(slot.el);
    const main = fake(document.createElement("div"));
    const head = fake(document.createElement("div"));
    const host = fake(document.createElement("div"));
    main.append(head, host);
    slot.mountBefore(host as unknown as HTMLElement);
    slot.update([], history(0, []));
    assert.equal(loads, 0, "zero answered: no fetch, no panel");
    assert.equal(host.previousElementSibling, head);
    slot.update([], history(1));
    await flush();
    assert.equal(loads, 1);
    assert.equal(host.previousElementSibling, el);
    assert.ok(el.querySelector(".af-answered"));
    slot.update([], null);
    assert.equal(el.parentNode, null);
    assert.equal(host.previousElementSibling, head);
  } finally {
    restore();
  }
});
