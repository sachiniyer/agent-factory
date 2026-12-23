// Tests for the selected session's answered `af ask` history (#8448 follow-up):
// the read and its fallback for an older daemon, the sync's fencing, and the
// "Answered questions (N)" button in the session's top bar and its list (#8793).

import { test } from "node:test";
import assert from "node:assert/strict";

import { AnsweredSync } from "./answered_sync.js";
import { FakeEvent, installFakeDom, type FakeElement } from "./fakedom.js";
import { answeredLabel, terminalChrome } from "./components.js";
import { answeredEntry, answeredList, answeredWords, QuestionPanel } from "./question_card.js";
import { QuestionSlot } from "./question_slot.js";
import { listAnsweredQuestions, type AnsweredHistory, type QuestionView } from "./questions.js";
import { Liveness, type SessionData } from "./types.js";
import { AppShell } from "./ui.js";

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
    assert.equal(answeredLabel(3), "Answered questions (3)");
  } finally {
    restore();
  }
});

test("the list holds the entries newest first, and says when only the newest are shown", () => {
  const { restore } = installFakeDom();
  try {
    const nodes = answeredList(history(2, [answered("q2"), answered("q1")])).map(fake);
    assert.equal(nodes.length, 2);
    assert.equal(nodes[0].textContent, "Answered questions (2)", "a heading says what the list is (no tooltip on a phone)");
    assert.deepEqual(nodes[1].querySelectorAll(".af-answered-entry").map((e) => e.dataset.questionId), ["q2", "q1"]);
    const capped = answeredList(history(60, [answered("q3")])).map(fake);
    assert.equal(capped[0].textContent, "Answered questions (60)");
    assert.match(capped[2]?.textContent ?? "", /^Showing the newest 1 · /);
  } finally {
    restore();
  }
});

test("the panel shows only open questions: no answered line at rest (#8793)", () => {
  const { restore } = installFakeDom();
  try {
    const host = document.createElement("div");
    const panel = new QuestionPanel(host, { answer: async () => null });
    panel.update([]);
    assert.equal(fake(host).hidden, true);
    assert.equal(fake(host).querySelector(".af-answered-list"), null);
  } finally {
    restore();
  }
});

test("the slot stays out of the DOM without open questions, and fills the history list from the chunk", async () => {
  const { restore } = installFakeDom();
  try {
    let loads = 0;
    const slot = new QuestionSlot({ answer: async () => null }, () => {
      loads++;
      return Promise.resolve({ QuestionPanel, answeredList } as never);
    });
    const main = fake(document.createElement("div"));
    const head = fake(document.createElement("div"));
    const host = fake(document.createElement("div"));
    main.append(head, host);
    slot.mountBefore(host as unknown as HTMLElement);
    slot.update([]);
    await flush();
    assert.equal(loads, 0, "nothing to show: no fetch");
    assert.equal(host.previousElementSibling, head, "nothing between the header and the terminal");
    const into = document.createElement("div");
    await slot.fillHistory(into, history(2, [answered("q2"), answered("q1")]));
    assert.equal(loads, 1);
    assert.deepEqual(fake(into).querySelectorAll(".af-answered-entry").map((e) => e.dataset.questionId), ["q2", "q1"]);
    assert.equal(host.previousElementSibling, head, "the history never mounts the panel");
  } finally {
    restore();
  }
});

/** A shell with just what the answered button's methods touch. */
function answeredShell(slot: QuestionSlot) {
  const header = document.createElement("div");
  const appControls = { el: document.createElement("div") };
  header.append(appControls.el);
  const proto = AppShell.prototype as unknown as Record<string, unknown>;
  const shell = {
    header, appControls, questionPanel: slot, answeredHistory: null, answeredSig: "",
    terminalChrome: null as ReturnType<typeof terminalChrome> | null,
    openQuestionIds: null as Set<string> | null,
    mountAnswered: proto.mountAnswered, patchAnswered: proto.patchAnswered, fillAnswered: proto.fillAnswered,
    noteOpenQuestions: proto.noteOpenQuestions,
  };
  const call = (name: "mountAnswered" | "patchAnswered" | "noteOpenQuestions", arg: unknown) => (shell[name] as (a: unknown) => void).call(shell, arg);
  const select = () => {
    shell.terminalChrome?.dispose();
    const chrome = terminalChrome({ title: "worker", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
    shell.terminalChrome = chrome;
    call("mountAnswered", chrome);
    return chrome;
  };
  return {
    header: fake(header), select,
    patch: (h: AnsweredHistory | null) => call("patchAnswered", h),
    open: (ids: string[]) => call("noteOpenQuestions", ids),
  };
}

test("the answered button: hidden with no history, never opens by itself, opens and closes on press and Esc", async () => {
  const { restore } = installFakeDom();
  try {
    const slot = new QuestionSlot({ answer: async () => null }, () => Promise.resolve({ QuestionPanel, answeredList } as never));
    const ui = answeredShell(slot);
    const chrome = ui.select();
    const button = fake(chrome.answered.trigger);
    const wrap = fake(chrome.answered.el);
    const list = fake(chrome.answered.panel);

    ui.patch(null);
    assert.equal(wrap.hidden, true, "no answered questions: no button");
    assert.equal(wrap.parentNode, ui.header, "it sits in the top bar");

    ui.patch(history(2, [answered("q2"), answered("q1")]));
    assert.equal(wrap.hidden, false);
    assert.equal(button.title, "Answered questions (2)");
    assert.equal(button.getAttribute("aria-label"), "Answered questions (2)");
    assert.equal(list.hidden, true, "an update never opens the list");
    assert.equal(list.querySelector(".af-answered-entry"), null, "nothing is built before the press");

    button.click();
    await flush();
    assert.equal(list.hidden, false, "the press opens it");
    assert.equal(button.getAttribute("aria-expanded"), "true");
    assert.deepEqual(list.querySelectorAll(".af-answered-entry").map((e) => e.dataset.questionId), ["q2", "q1"]);

    ui.patch(history(3, [answered("q3"), answered("q2"), answered("q1")]));
    await flush();
    assert.equal(button.title, "Answered questions (3)");
    assert.equal(list.querySelectorAll(".af-answered-entry").length, 3, "an open list follows the history");
    assert.equal(list.querySelector(".af-answered-heading")?.textContent, "Answered questions (3)", "and so does its heading");

    button.click();
    assert.equal(list.hidden, true, "pressing again closes it");

    button.click();
    await flush();
    assert.equal(list.hidden, false);
    button.dispatchEvent(new FakeEvent("keydown", { key: "Escape" }));
    assert.equal(list.hidden, true, "Esc closes it");

    button.click();
    await flush();
    ui.patch(null);
    assert.equal(wrap.hidden, true, "the history went away: the button and its list go");
    assert.equal(list.hidden, true);
  } finally {
    restore();
  }
});

test("switching session closes the list, and the new session's starts closed", async () => {
  const { restore } = installFakeDom();
  try {
    const slot = new QuestionSlot({ answer: async () => null }, () => Promise.resolve({ QuestionPanel, answeredList } as never));
    const ui = answeredShell(slot);
    const first = ui.select();
    ui.patch(history(2, [answered("q2"), answered("q1")]));
    fake(first.answered.trigger).click();
    await flush();
    assert.equal(fake(first.answered.panel).hidden, false);

    const second = ui.select();
    assert.equal(fake(first.answered.el).parentNode, null, "the old session's button and list leave the bar");
    assert.equal(fake(first.answered.panel).hidden, true, "and its list is closed");
    ui.patch({ sessionId: "s-other", total: 1, questions: [answered("o1")] });
    assert.equal(fake(second.answered.el).hidden, false);
    assert.equal(fake(second.answered.panel).hidden, true, "nothing carries the open state across a switch");
    assert.equal(ui.header.querySelectorAll(".af-term-answered-wrap").length, 1);
  } finally {
    restore();
  }
});

test("a newly arrived open question closes the list; a pending one does not keep it shut (#8794 review)", async () => {
  const { restore } = installFakeDom();
  try {
    const slot = new QuestionSlot({ answer: async () => null }, () => Promise.resolve({ QuestionPanel, answeredList } as never));
    const ui = answeredShell(slot);
    const chrome = ui.select();
    const list = fake(chrome.answered.panel);
    ui.patch(history(2, [answered("q2"), answered("q1")]));
    ui.open(["pending"]);
    fake(chrome.answered.trigger).click();
    await flush();
    assert.equal(list.hidden, false, "the list opens while a question is already pending");
    ui.open(["pending"]);
    assert.equal(list.hidden, false, "the same open questions leave it open");
    ui.open(["pending", "new"]);
    assert.equal(list.hidden, true, "a question that just arrived closes it, so its card is not covered");
    fake(chrome.answered.trigger).click();
    await flush();
    ui.open(["new"]);
    assert.equal(list.hidden, false, "an answered one leaving closes nothing");
  } finally {
    restore();
  }
});

test("Esc closes the open list wherever the focus is, and never reaches the terminal (#8794 review)", async () => {
  const { restore } = installFakeDom();
  try {
    const slot = new QuestionSlot({ answer: async () => null }, () => Promise.resolve({ QuestionPanel, answeredList } as never));
    const ui = answeredShell(slot);
    const chrome = ui.select();
    ui.patch(history(1));
    const idle = new FakeEvent("keydown", { key: "Escape" });
    chrome.answeredEscape(idle as unknown as KeyboardEvent);
    assert.equal(idle.defaultPrevented, false, "with the list closed, Esc is left alone");
    fake(chrome.answered.trigger).click();
    await flush();
    const esc = new FakeEvent("keydown", { key: "Escape" });
    chrome.answeredEscape(esc as unknown as KeyboardEvent);
    assert.equal(fake(chrome.answered.panel).hidden, true, "Esc from anywhere closes it");
    assert.equal(esc.defaultPrevented, true);
    assert.equal(esc.stopped, true, "and the key goes no further");
  } finally {
    restore();
  }
});

test("a failed chunk load says so in the list instead of leaving an empty box (#8794 review)", async () => {
  const { restore } = installFakeDom();
  try {
    let fail = true;
    const slot = new QuestionSlot({ answer: async () => null }, () =>
      fail ? Promise.reject(new Error("offline")) : Promise.resolve({ QuestionPanel, answeredList } as never));
    const into = fake(document.createElement("div"));
    await slot.fillHistory(into as unknown as HTMLElement, history(1));
    assert.equal(into.textContent, "Could not load the answers. Close and open this list to try again.");
    fail = false;
    await slot.fillHistory(into as unknown as HTMLElement, history(1));
    assert.equal(into.querySelectorAll(".af-answered-entry").length, 1, "opening it again retries the load");
  } finally {
    restore();
  }
});
