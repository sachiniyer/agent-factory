// Tests for the web's `af ask` question card (#8448 PR 2): the answer rules, the
// question→session match, the "needs you" mark, the card's rendering for single
// choice, --multi and "Other", the panel's keep-across-updates contract, the
// card leaving (with a notice) as soon as it is answered, and the 409 path
// where another client answered first.

import { test } from "node:test";
import assert from "node:assert/strict";

import { ApiError } from "./api.js";
import { installFakeDom, type FakeElement } from "./fakedom.js";
import { buildAnswer, QuestionPanel, questionCard, type QuestionCardActions } from "./question_card.js";
import { QuestionSlot } from "./question_slot.js";
import {
  answerWords,
  markOpenQuestions,
  matchQuestions,
  questionRepos,
  questionSummary,
  type AnswerInput,
  type QuestionEntry,
  type QuestionView,
} from "./questions.js";
import { QuestionsSync } from "./questions_sync.js";
import { attentionReason, hasAttention, operatorKind } from "./status.js";
import { filterSessions, defaultFilter, kindCounts } from "./filter.js";
import { Liveness, type SessionData } from "./types.js";

const fake = (el: HTMLElement): FakeElement => el as unknown as FakeElement;

function view(over: Partial<QuestionView> = {}): QuestionView {
  return {
    id: "q1",
    repo_id: "abc123",
    from: "worker",
    to: "human",
    created_at: "2026-12-16T10:00:00Z",
    question: "Which database should I use?\nIt matters for the migration.",
    header: "Database",
    options: [
      { label: "Postgres", description: "The one we run in prod" },
      { label: "SQLite" },
    ],
    multi: false,
    allow_other: true,
    state: "open",
    answer: null,
    ...over,
  };
}

function session(over: Partial<SessionData> = {}): SessionData {
  return {
    id: "s-worker",
    title: "worker",
    branch: "b",
    liveness: Liveness.Ready,
    worktree: { repo_path: "/repo/a" },
    ...over,
  } as SessionData;
}

function entry(v: QuestionView = view(), sessionId = "s-worker"): QuestionEntry {
  return { sessionId, view: v };
}

function recorder(result: string | null = null) {
  const calls: AnswerInput[] = [];
  const actions: QuestionCardActions = {
    answer: (_e, input) => {
      calls.push(input);
      return Promise.resolve(result);
    },
  };
  return { calls, actions };
}

const flush = () => new Promise<void>((r) => setImmediate(r));

// --- the answer rules ---------------------------------------------------------

test("buildAnswer follows the daemon's rules for an answer that fits", () => {
  const single = view();
  assert.deepEqual(buildAnswer(single, ["Postgres"], ""), { choices: ["Postgres"], text: "" });
  assert.deepEqual(buildAnswer(single, [], "  MySQL  "), { choices: [], text: "MySQL" });
  assert.ok("error" in buildAnswer(single, ["Postgres"], "MySQL"), "single choice takes one choice OR the text");
  assert.ok("error" in buildAnswer(single, [], ""), "an answer says something");
  assert.ok("error" in buildAnswer(view({ allow_other: false }), [], "MySQL"), "free text needs allow_other");
  assert.deepEqual(buildAnswer(view({ multi: true }), ["Postgres", "SQLite"], "also Redis"),
    { choices: ["Postgres", "SQLite"], text: "also Redis" });
  assert.deepEqual(buildAnswer(single, ["Nope", "SQLite"], ""), { choices: ["SQLite"], text: "" }, "only listed labels are sent");
});

test("questionSummary is the header, else the first line", () => {
  assert.equal(questionSummary(view()), "Database");
  assert.equal(questionSummary(view({ header: "" })), "Which database should I use?");
});

// --- matching and the needs-you mark ----------------------------------------------

test("a question lands on the asking session of its own project, never a same-titled one elsewhere", () => {
  const a = session();
  const b = session({ id: "s-other", worktree: { repo_path: "/repo/b" } });
  const archived = session({ id: "s-arch", title: "old", liveness: Liveness.Archived });
  const byRepo = new Map([
    ["/repo/a", [view(), view({ id: "q-human", from: "human" }), view({ id: "q-peer", to: "reviewer" }), view({ id: "q-old", from: "old" })]],
  ]);
  const out = matchQuestions([a, b, archived], byRepo);
  assert.deepEqual(out.map((e) => [e.view.id, e.sessionId]), [["q1", "s-worker"]]);
  assert.deepEqual(questionRepos([a, b, archived]), ["/repo/a", "/repo/b"]);
});

test("a question stamped with its asker's session id lands on that session, not on a later holder of the title (#8668)", () => {
  const renamed = session({ id: "s-first", title: "worker-1" });
  const holder = session({ id: "s-second" }); // titled "worker" now
  const byRepo = new Map([["/repo/a", [view({ from_session_id: "s-first" }), view({ id: "q-legacy" })]]]);
  const out = matchQuestions([renamed, holder], byRepo);
  assert.deepEqual(out.map((e) => [e.view.id, e.sessionId]), [["q1", "s-first"], ["q-legacy", "s-second"]]);
});

test("an open question marks its session as needing the user on every surface", () => {
  const s = session();
  const [marked] = markOpenQuestions([s], [entry()]);
  assert.equal(marked.open_question?.id, "q1");
  assert.equal(hasAttention(marked), true);
  assert.equal(operatorKind(marked), "attention");
  assert.equal(attentionReason(marked), "Database");
  assert.equal(kindCounts([marked]).attention, 1);
  assert.deepEqual(filterSessions([marked], { ...defaultFilter(), attention: false }), [], "the filter hides it with Needs attention");
  // The agent's own reason wins when it gave one.
  assert.equal(attentionReason({ ...marked, attention: { reason: "look", set_at: "t" } }), "look");
  // An unchanged mark keeps the row object; an answered question drops the mark.
  assert.equal(markOpenQuestions([marked], [entry()])[0], marked);
  const cleared = markOpenQuestions([marked], [])[0];
  assert.equal(cleared.open_question, undefined);
  assert.equal(hasAttention(cleared), false);
  // A dead row does not read as needing the user.
  assert.equal(hasAttention({ ...marked, liveness: Liveness.Dead }), false);
});

// --- the card -----------------------------------------------------------------

test("a single-choice card shows the chip, the question, each option with its description, and Other", async () => {
  const { restore } = installFakeDom();
  try {
    const rec = recorder();
    const card = fake(questionCard(entry(), rec.actions));
    assert.equal(card.querySelector(".af-question-chip")?.textContent, "Database");
    assert.equal(card.querySelector(".af-question-text")?.textContent, view().question);
    const buttons = card.querySelectorAll("button.af-question-option");
    assert.deepEqual(buttons.map((b) => b.querySelector(".af-question-option-label")?.textContent), ["Postgres", "SQLite"]);
    assert.equal(buttons[0].querySelector(".af-question-option-desc")?.textContent, "The one we run in prod");
    assert.equal(buttons[1].querySelector(".af-question-option-desc"), null);
    assert.ok(card.querySelector("input.af-question-other"), "allow_other shows the free-text field");
    assert.equal(card.querySelectorAll("input.af-question-box").length, 0);

    buttons[1].click();
    await flush();
    assert.deepEqual(rec.calls, [{ choices: ["SQLite"], text: "" }], "one click answers a single-choice question");
  } finally {
    restore();
  }
});

test("Other sends the free text; an empty Other is refused on the card", async () => {
  const { restore } = installFakeDom();
  try {
    const rec = recorder();
    const card = fake(questionCard(entry(), rec.actions));
    const send = card.querySelector(".af-question-submit")!;
    assert.equal(send.textContent, "Send");
    send.click();
    await flush();
    assert.deepEqual(rec.calls, []);
    const err = card.querySelector(".af-question-error")!;
    assert.equal(err.hidden, false);
    assert.equal(err.textContent, "Pick an option.");

    card.querySelector("input.af-question-other")!.value = "DynamoDB";
    send.click();
    await flush();
    assert.deepEqual(rec.calls, [{ choices: [], text: "DynamoDB" }]);
  } finally {
    restore();
  }
});

test("without allow_other there is no free-text field", () => {
  const { restore } = installFakeDom();
  try {
    const card = fake(questionCard(entry(view({ allow_other: false })), recorder().actions));
    assert.equal(card.querySelector("input.af-question-other"), null);
    assert.equal(card.querySelector(".af-question-submit"), null, "single choice without Other needs no Submit");
  } finally {
    restore();
  }
});

test("a --multi card takes checkboxes and Submit", async () => {
  const { restore } = installFakeDom();
  try {
    const rec = recorder();
    const card = fake(questionCard(entry(view({ multi: true, allow_other: false })), rec.actions));
    const boxes = card.querySelectorAll("input.af-question-box");
    assert.equal(boxes.length, 2);
    assert.ok(boxes.every((b) => b.type === "checkbox"));
    assert.equal(card.querySelectorAll("button.af-question-option").length, 0);
    const submit = card.querySelector(".af-question-submit")!;
    assert.equal(submit.textContent, "Submit");
    submit.click();
    await flush();
    assert.deepEqual(rec.calls, [], "nothing ticked is refused locally");
    assert.equal(card.querySelector(".af-question-error")?.textContent, "Pick at least one option.");
    boxes[0].checked = true;
    boxes[1].checked = true;
    submit.click();
    await flush();
    assert.deepEqual(rec.calls, [{ choices: ["Postgres", "SQLite"], text: "" }]);
  } finally {
    restore();
  }
});

test("a failed answer re-enables the card and says why", async () => {
  const { restore } = installFakeDom();
  try {
    const rec = recorder("cannot reach the daemon");
    const card = fake(questionCard(entry(), rec.actions));
    const btn = card.querySelectorAll("button.af-question-option")[0];
    btn.click();
    assert.equal(btn.disabled, true, "controls disable while the answer is in flight");
    assert.equal(card.querySelector(".af-question-sending")?.textContent, "Sending…");
    await flush();
    assert.equal(btn.disabled, false);
    assert.equal(card.querySelector(".af-question-error")?.textContent, "cannot reach the daemon");
  } finally {
    restore();
  }
});

test("answerWords is the choices, then the quoted free text", () => {
  const answer = (choices: string[], text?: string) =>
    view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices, text } });
  assert.equal(answerWords(answer(["Postgres"], "with pgvector")), "Postgres · “with pgvector”");
  assert.equal(answerWords(answer(["Postgres", "SQLite"])), "Postgres · SQLite");
  assert.equal(answerWords(answer([], "  DynamoDB ")), "“DynamoDB”");
  assert.equal(answerWords(view()), "", "an open question has no answer to say");
});

test("the panel keeps a card across updates and drops it when its question leaves", () => {
  const { restore } = installFakeDom();
  try {
    const panel = new QuestionPanel(document.createElement("div"), recorder().actions);
    const el = fake(panel.el);
    el.hidden = true;
    assert.equal(el.hidden, true);
    panel.update([entry()]);
    assert.equal(el.hidden, false);
    const first = el.querySelector(".af-question")!;
    first.querySelector("input.af-question-other")!.value = "half-typed";
    panel.update([entry()]);
    assert.equal(el.querySelector(".af-question"), first, "an unrelated update keeps the card and what was typed");
    assert.equal(first.querySelector("input.af-question-other")!.value, "half-typed");
    panel.update([entry(), entry(view({ id: "q2", created_at: "2026-12-16T11:00:00Z" }))]);
    assert.deepEqual(el.querySelectorAll(".af-question").map((c) => c.dataset.questionId), ["q1", "q2"]);
    assert.equal(el.querySelector(".af-question"), first, "a new question leaves the others' cards alone");
    panel.update([entry(view({ id: "q2", created_at: "2026-12-16T11:00:00Z" }))]);
    assert.deepEqual(el.querySelectorAll(".af-question").map((c) => c.dataset.questionId), ["q2"], "an answered question's card goes at once");
    assert.equal(el.hidden, false);
    panel.update([]);
    assert.equal(el.querySelectorAll(".af-question").length, 0);
    assert.equal(el.hidden, true);
  } finally {
    restore();
  }
});

// --- the sync: reads, answers, and 409 ------------------------------------------------

function harness(opts: {
  token?: () => string | null;
  list?: (repo: string) => Promise<QuestionView[]>;
  answer?: () => Promise<QuestionView>;
  get?: () => Promise<QuestionView>;
} = {}) {
  let sessions: SessionData[] = [session()];
  const commits: QuestionEntry[][] = [];
  const notices: string[] = [];
  const timers: (() => void)[] = [];
  const sync = new QuestionsSync({
    readToken: opts.token ?? (() => ""),
    sessions: () => sessions,
    commit: (q, s) => {
      commits.push(q);
      sessions = s;
    },
    notice: (m) => notices.push(m),
    list: (repo) => (opts.list ?? (() => Promise.resolve([view()])))(repo),
    answer: () => (opts.answer ?? (() => Promise.reject(new Error("no"))))(),
    get: () => (opts.get ?? (() => Promise.reject(new Error("no"))))(),
    setTimer: (fn) => timers.push(fn),
  });
  return { sync, commits, notices, timers, rows: () => sessions };
}

test("a read marks the asking session and yields its card", async () => {
  const h = harness();
  await h.sync.refresh();
  assert.deepEqual(h.commits.at(-1)?.map((e) => e.view.id), ["q1"]);
  assert.equal(h.rows()[0].open_question?.id, "q1");
});

test("answering removes the card at once, clears the mark and says what was answered", async () => {
  const answered = view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices: ["Postgres"], text: "with pgvector" } });
  const h = harness({ answer: () => Promise.resolve(answered) });
  await h.sync.refresh();
  assert.equal(await h.sync.answer(entry(), { choices: ["Postgres"], text: "with pgvector" }), null);
  assert.deepEqual(h.commits.at(-1), [], "the answered card is gone — and with the last card, the panel");
  assert.equal(h.rows()[0].open_question, undefined, "an answered question no longer flags the session");
  assert.deepEqual(h.notices, ["Answered 'worker' · Postgres · “with pgvector”"]);
  assert.equal(h.timers.length, 1, "a re-read is scheduled for the next open question");
});

test("answering one of two questions keeps the other card", async () => {
  const second = view({ id: "q2", created_at: "2026-12-16T11:00:00Z" });
  const answered = view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices: ["SQLite"] } });
  const h = harness({ list: () => Promise.resolve([view(), second]), answer: () => Promise.resolve(answered) });
  await h.sync.refresh();
  assert.equal(await h.sync.answer(entry(), { choices: ["SQLite"], text: "" }), null);
  assert.deepEqual(h.commits.at(-1)?.map((e) => e.view.id), ["q2"]);
  assert.equal(h.rows()[0].open_question?.id, "q2", "the session still needs the user for the other one");
});

test("a 409 removes the card and names the standing answer instead of an error", async () => {
  const standing = view({ state: "answered", answer: { id: "a0", from: "human", created_at: "t", choices: ["SQLite"] } });
  const h = harness({
    answer: () => Promise.reject(new ApiError(409, "already answered")),
    get: () => Promise.resolve(standing),
  });
  await h.sync.refresh();
  assert.equal(await h.sync.answer(entry(), { choices: ["Postgres"], text: "" }), null);
  assert.deepEqual(h.commits.at(-1), [], "the card goes, as for this page's own answer");
  assert.deepEqual(h.notices, ["'worker' was already answered · SQLite"], "the first answer stands and is what the notice names");
});

test("a 409 whose readback fails leaves the card open with the error", async () => {
  const h = harness({
    answer: () => Promise.reject(new ApiError(409, "already answered")),
    get: () => Promise.reject(new Error("blip")),
  });
  await h.sync.refresh();
  const before = h.commits.length;
  assert.match(await h.sync.answer(entry(), { choices: ["Postgres"], text: "" }) ?? "", /^Already answered, but the answer could not be read/);
  assert.equal(h.commits.length, before, "nothing removed");
  assert.deepEqual(h.notices, []);
});

test("any other refusal comes back as the card's error, and the card stays", async () => {
  const h = harness({ answer: () => Promise.reject(new ApiError(400, "every choice must be one of the labels")) });
  await h.sync.refresh();
  const before = h.commits.length;
  assert.equal(await h.sync.answer(entry(), { choices: ["x"], text: "" }), "every choice must be one of the labels");
  assert.equal(h.commits.length, before);
  assert.deepEqual(h.notices, []);
});

test("a failed read keeps the project's last questions", async () => {
  let fail = false;
  const h = harness({ list: () => (fail ? Promise.reject(new Error("blip")) : Promise.resolve([view()])) });
  await h.sync.refresh();
  fail = true;
  await h.sync.refresh();
  assert.deepEqual(h.commits.at(-1)?.map((e) => e.view.id), ["q1"]);
});

test("an attention change schedules one debounced read", () => {
  const h = harness();
  h.sync.noteSessions([session({ attention: { set_at: "t1" } })]);
  h.sync.noteSessions([session({ attention: { set_at: "t2" } })]);
  assert.equal(h.timers.length, 1, "a burst costs one read");
  h.timers[0]();
  h.sync.noteSessions([session({ attention: { set_at: "t2" } })]);
  assert.equal(h.timers.length, 1, "no change, no read");
  h.sync.noteSessions([session()]);
  assert.equal(h.timers.length, 2);
});

test("an answered question does not come back from a read that started before it", async () => {
  let release: (v: QuestionView[]) => void = () => {};
  let slow = false;
  const answered = view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices: ["Postgres"] } });
  const h = harness({
    list: () => (slow ? new Promise((r) => (release = r)) : Promise.resolve([view()])),
    answer: () => Promise.resolve(answered),
  });
  await h.sync.refresh();
  slow = true;
  const inFlight = h.sync.refresh();
  await h.sync.answer(entry(), { choices: ["Postgres"], text: "" });
  release([view()]); // the stale listing still says open
  await inFlight;
  assert.deepEqual(h.commits.at(-1), [], "the stale listing must not resurrect the answered question");
  assert.equal(h.rows()[0].open_question, undefined, "nor its needs-you flag");
});

test("an answer that completes after a reconnect commits nothing (Codex P2, #8522)", async () => {
  let resolve: (v: QuestionView) => void = () => {};
  const answered = view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices: ["Postgres"] } });
  const h = harness({ answer: () => new Promise((r) => (resolve = r)) });
  await h.sync.refresh();
  const pending = h.sync.answer(entry(), { choices: ["Postgres"], text: "" });
  h.sync.reset(); // sign-out + reconnect with the same token
  const before = h.commits.length;
  resolve(answered);
  assert.notEqual(await pending, null, "the stale completion reports, not success");
  assert.equal(h.commits.length, before, "nothing is committed into the new connection");
  assert.deepEqual(h.notices, [], "and nothing is announced");
  await h.sync.refresh();
  assert.deepEqual(h.commits.at(-1)?.map((e) => e.view.state), ["open"], "the old answer is not kept");
});

test("a 409 readback that lands after a reconnect commits nothing", async () => {
  let resolve: (v: QuestionView) => void = () => {};
  const standing = view({ state: "answered", answer: { id: "a0", from: "human", created_at: "t", choices: ["SQLite"] } });
  const h = harness({
    answer: () => Promise.reject(new ApiError(409, "already answered")),
    get: () => new Promise((r) => (resolve = r)),
  });
  await h.sync.refresh();
  const pending = h.sync.answer(entry(), { choices: ["Postgres"], text: "" });
  await flush();
  h.sync.reset();
  const before = h.commits.length;
  resolve(standing);
  assert.notEqual(await pending, null);
  assert.equal(h.commits.length, before);
  assert.deepEqual(h.notices, []);
});

test("an answer under a different token commits nothing", async () => {
  let tok: string | null = "a";
  let resolve: (v: QuestionView) => void = () => {};
  const h = harness({ token: () => tok, answer: () => new Promise((r) => (resolve = r)) });
  await h.sync.refresh();
  const pending = h.sync.answer(entry(), { choices: ["Postgres"], text: "" });
  tok = "b";
  const before = h.commits.length;
  resolve(view({ state: "answered", answer: { id: "a1", from: "human", created_at: "t", choices: ["Postgres"] } }));
  assert.notEqual(await pending, null);
  assert.equal(h.commits.length, before);
  assert.deepEqual(h.notices, []);
});

test("the slot loads the card chunk only once a question is on screen, then shows the latest", async () => {
  const { restore } = installFakeDom();
  try {
    let loads = 0;
    let finish: () => void = () => {};
    const slot = new QuestionSlot(recorder().actions, () => {
      loads++;
      return new Promise((r) => (finish = () => r({ QuestionPanel } as never)));
    });
    const el = fake(slot.el);
    const main = fake(document.createElement("div"));
    const head = fake(document.createElement("div"));
    const host = fake(document.createElement("div"));
    main.append(head, host);
    slot.mountBefore(host as unknown as HTMLElement);
    slot.update([]);
    assert.equal(loads, 0, "no question, no fetch");
    assert.equal(el.parentNode, null, "no question, no panel in the DOM — the head stays the host's previous sibling (#8523)");
    assert.equal(host.previousElementSibling, head);
    slot.update([entry()]);
    slot.update([entry(), entry(view({ id: "q2", created_at: "2026-12-16T11:00:00Z" }))]);
    assert.equal(loads, 1, "one fetch however many updates arrive while it loads");
    assert.equal(el.hidden, true);
    assert.equal(el.parentNode, null, "still loading: nothing to show, so nothing mounted");
    finish();
    await flush();
    assert.equal(el.hidden, false);
    assert.deepEqual(el.querySelectorAll(".af-question").map((c) => c.dataset.questionId), ["q1", "q2"], "the newest entries, not the first");
    assert.equal(host.previousElementSibling, el, "a showing card sits directly above the terminal");
    assert.equal(el.previousElementSibling, head);
    slot.update([]);
    assert.equal(el.parentNode, null, "the panel leaves the DOM when its last card goes");
    assert.equal(host.previousElementSibling, head);
    // Another element landing before the host (the archive warning) keeps the
    // card directly above the terminal on the next update.
    const warning = fake(document.createElement("div"));
    slot.update([entry()]);
    main.insertBefore(warning, host);
    slot.update([entry()]);
    assert.deepEqual(main.children, [head, warning, el, host]);
  } finally {
    restore();
  }
});
