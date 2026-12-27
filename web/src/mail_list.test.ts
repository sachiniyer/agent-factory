// Tests for the read-only "Mail from agents" list (#8235): what it leaves out,
// its order, the read it sends (ListMail as the human, never CheckMail, no
// limit), its fencing of stale reads, untrusted bodies, the three one-line
// states, and the top-bar button's keyboard contract.

import { test } from "node:test";
import assert from "node:assert/strict";

import { ApiError } from "./api.js";
import { terminalChrome } from "./components.js";
import { FakeEvent, installFakeDom, type FakeElement } from "./fakedom.js";
import { agentMail, MAIL_EMPTY, MAIL_FAILED, MAIL_UNSUPPORTED, MailList, mailContent, readHumanMail, type MailMessage } from "./mail_list.js";
import { AppShell } from "./ui.js";

const fake = (el: HTMLElement): FakeElement => el as unknown as FakeElement;
const flush = () => new Promise((r) => setTimeout(r, 0));

function msg(id: string, over: Partial<MailMessage> = {}): MailMessage {
  return { id, from: "worker", to: "human", type: "message", subject: `subject ${id}`, body: `body ${id}`, created_at: "2026-12-27T10:00:00Z", ...over };
}

test("the list leaves out the daemon's notices and questions, and keeps a failed an agent sent", () => {
  const shown = agentMail([
    msg("ended", { from: "daemon", type: "failed", subject: "session w ended without reporting", reply_to: "d1" }),
    msg("idle", { from: "daemon", type: "status", subject: "session w is idle without reporting done" }),
    msg("question", { type: "question" }),
    msg("own", { from: "human" }),
    msg("m", { type: "message" }),
    msg("s", { type: "status" }),
    msg("d", { type: "done" }),
    msg("f", { type: "failed", subject: "session w ended without reporting" }),
    msg("b", { type: "blocked" }),
  ]);
  assert.deepEqual(shown.map((m) => m.id).sort(), ["b", "d", "f", "m", "s"]);
});

test("newest first; equal instants keep the daemon's order reversed", () => {
  const shown = agentMail([
    msg("old", { created_at: "2026-12-25T10:00:00Z" }),
    msg("tie-a", { created_at: "2026-12-27T10:00:00Z" }),
    msg("tie-b", { created_at: "2026-12-27T10:00:00Z" }),
    msg("mid", { created_at: "2026-12-26T10:00:00Z" }),
  ]);
  assert.deepEqual(shown.map((m) => m.id), ["tie-b", "tie-a", "mid", "old"]);
});

test("the read is ListMail as the human for the project, with no limit and no session", async () => {
  const calls: { url: string; body: unknown }[] = [];
  const orig = globalThis.fetch;
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    calls.push({ url, body: JSON.parse(String(init.body)) });
    return new Response(JSON.stringify({ data: { messages: [msg("m")] } }), { status: 200 });
  }) as typeof fetch;
  try {
    const got = await readHumanMail("/repo/a", "tok");
    assert.deepEqual(got.map((m) => m.id), ["m"]);
    assert.deepEqual(calls, [{ url: "/v1/ListMail", body: { repo_path: "/repo/a" } }], "never CheckMail, never a limit applied before the filter");
  } finally {
    globalThis.fetch = orig;
  }
});

test("a body is text, never markup", () => {
  const { restore } = installFakeDom();
  try {
    const body = `<img src=x onerror="alert(1)"><script>alert(2)</script>`;
    const [, list] = mailContent({ messages: [msg("x", { subject: "<b>hi</b>", body })] });
    const el = fake(list);
    assert.equal(el.querySelectorAll("img").length + el.querySelectorAll("script").length + el.querySelectorAll("b").length, 0);
    assert.equal(el.querySelector(".af-mail-body")!.textContent, body);
    assert.equal(el.querySelector(".af-mail-subject")!.textContent, "<b>hi</b>");
    assert.match(el.querySelector(".af-mail-meta")!.textContent, /^worker · message · /);
  } finally {
    restore();
  }
});

test("empty, failed and older-daemon reads each say one sentence", () => {
  const { restore } = installFakeDom();
  try {
    const text = (els: HTMLElement[]) => fake(els[1]).textContent;
    assert.equal(text(mailContent({ messages: [msg("n", { from: "daemon", type: "failed" })] })), MAIL_EMPTY, "only notices left out reads as empty");
    assert.equal(text(mailContent({ error: new ApiError(0, "cannot reach the daemon") })), MAIL_FAILED);
    assert.equal(text(mailContent({ error: new ApiError(500, "boom", "", true) })), MAIL_FAILED);
    assert.equal(text(mailContent({ error: new ApiError(404, `unknown route "/v1/ListMail"`, "", true) })), MAIL_UNSUPPORTED);
  } finally {
    restore();
  }
});

test("a stale read commits nothing: a newer read wins, and a closed list stays as it was", async () => {
  const { restore } = installFakeDom();
  try {
    const pending: ((m: MailMessage[]) => void)[] = [];
    const panel = document.createElement("div");
    const list = new MailList(panel, { read: () => new Promise((r) => pending.push(r)) });
    let open = true;
    const first = list.open("/repo/a", "tok", () => open);
    const second = list.open("/repo/a", "tok", () => open);
    pending[1]([msg("new")]);
    await second;
    pending[0]([msg("old")]);
    await first;
    const ids = () => fake(panel).querySelectorAll("details").map((d) => d.dataset.mailId);
    assert.deepEqual(ids(), ["new"], "the earlier read landing late is dropped");

    const third = list.open("/repo/a", "tok", () => open);
    open = false;
    pending[2]([msg("late")]);
    await third;
    assert.equal(fake(panel).textContent.includes("late"), false, "a read landing after close is dropped");
  } finally {
    restore();
  }
});

function mailShell(load: (open: (m: typeof import("./mail_list.js")) => void, still: () => boolean, failed: () => void) => void) {
  const header = document.createElement("div");
  const appControls = { el: document.createElement("div") };
  header.append(appControls.el);
  const proto = AppShell.prototype as unknown as Record<string, (...a: unknown[]) => void>;
  let token: string | null = "tok";
  const shell = {
    header, appControls, mailRepo: "/repo/a",
    terminalChrome: null as ReturnType<typeof terminalChrome> | null,
    actions: { readToken: () => token },
  };
  const select = () => {
    shell.terminalChrome?.dispose();
    const chrome = terminalChrome({ title: "worker", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
    shell.terminalChrome = chrome;
    proto.mountMail.call(shell, chrome, load);
    return chrome;
  };
  return { shell, select, setToken: (t: string | null) => (token = t) };
}

test("the button reads each time it opens, and Esc closes the list and returns the focus to it", async () => {
  const { restore } = installFakeDom();
  try {
    let reads = 0;
    const read = async () => { reads++; return [msg(`m${reads}`)]; };
    class Stub extends MailList { constructor(p: HTMLElement) { super(p, { read }); } }
    const mod = { MailList: Stub } as unknown as typeof import("./mail_list.js");
    const ui = mailShell((open) => open(mod));
    const chrome = ui.select();
    const button = fake(chrome.mail.trigger);
    assert.equal(button.getAttribute("aria-label"), "Mail from agents");
    assert.equal(fake(chrome.mail.el).parentNode, fake(ui.shell.header), "it sits in the top bar");
    assert.equal(reads, 0, "nothing reads until it opens");

    button.click();
    await flush();
    assert.equal(reads, 1);
    assert.equal(fake(chrome.mail.panel).hidden, false);
    assert.deepEqual(fake(chrome.mail.panel).querySelectorAll("details").map((d) => d.dataset.mailId), ["m1"]);

    const esc = new FakeEvent("keydown", { key: "Escape" });
    chrome.answeredEscape(esc as unknown as KeyboardEvent);
    assert.equal(fake(chrome.mail.panel).hidden, true, "Esc closes it");
    assert.equal(esc.stopped, true, "and goes no further");
    assert.equal(document.activeElement, chrome.mail.trigger as unknown, "the focus returns to the button");

    button.click();
    await flush();
    assert.equal(reads, 2, "reopening reads again");
    assert.deepEqual(fake(chrome.mail.panel).querySelectorAll("details").map((d) => d.dataset.mailId), ["m2"]);
  } finally {
    restore();
  }
});

test("a read that lands after the session or token changed is dropped", async () => {
  const { restore } = installFakeDom();
  try {
    let release: (m: MailMessage[]) => void = () => {};
    const read = () => new Promise<MailMessage[]>((r) => (release = r));
    class Stub extends MailList { constructor(p: HTMLElement) { super(p, { read }); } }
    const mod = { MailList: Stub } as unknown as typeof import("./mail_list.js");
    const ui = mailShell((open) => open(mod));
    const chrome = ui.select();
    fake(chrome.mail.trigger).click();
    ui.setToken("other");
    release([msg("stale")]);
    await flush();
    assert.equal(fake(chrome.mail.panel).textContent.includes("stale"), false);
  } finally {
    restore();
  }
});
