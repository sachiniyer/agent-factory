import assert from "node:assert/strict";
import { test } from "node:test";
import { FakeEvent, installFakeDom, type FakeElement } from "./fakedom.js";

// #8927: the phone's Add photo button opens the system picker inside the tap
// and hands the chosen images to the terminal focused at that tap. The picker
// is the paste sheet's own (pickImages), so both keep the same input.

type Pick = FakeElement & { accept?: string; multiple?: boolean; files?: File[]; capture?: string };

function inputs(body: FakeElement): Pick[] {
  return body.childNodes.filter((n) => (n as FakeElement).tagName === "INPUT") as Pick[];
}

test("pickImages opens a hidden, in-page picker synchronously, keeping multiple and the four types", async () => {
  const dom = installFakeDom();
  try {
    const { pickImages, IMAGE_ACCEPT } = await import("./terminal-keybar.js");
    const clicks: Pick[] = [];
    const realCreate = dom.doc.createElement.bind(dom.doc);
    dom.doc.createElement = (tag: string) => {
      const el = realCreate(tag);
      el.addEventListener("click", () => clicks.push(el as Pick));
      return el;
    };
    const picked: File[][] = [];
    pickImages((files) => picked.push(files));
    const [input] = inputs(dom.doc.body);
    assert.ok(input, "the input is in the page (Safari drops a detached input's change)");
    assert.deepEqual(clicks, [input], "clicked inside the call, so the tap still counts as the gesture");
    assert.equal(input.type, "file");
    assert.equal(input.accept, IMAGE_ACCEPT);
    assert.equal(IMAGE_ACCEPT, "image/png,image/jpeg,image/gif,image/webp");
    assert.equal(input.multiple, true);
    assert.equal(input.hidden, true);
    assert.equal(input.capture, undefined, "no capture: iOS offers library, camera and files itself");
    assert.equal(input.hasAttribute("capture"), false);

    const a = new File(["a"], "a.png", { type: "image/png" });
    const b = new File(["b"], "b.jpg", { type: "image/jpeg" });
    input.files = [a, b];
    input.dispatchEvent(new FakeEvent("change"));
    assert.deepEqual(picked, [[a, b]]);
    assert.equal(inputs(dom.doc.body).length, 0, "taken out once it answers");
  } finally {
    dom.restore();
  }
});

test("cancelling the picker calls nothing, and a later pick replaces a stale input", async () => {
  const dom = installFakeDom();
  try {
    const { pickImages } = await import("./terminal-keybar.js");
    let calls = 0;
    pickImages(() => { calls += 1; });
    const [first] = inputs(dom.doc.body);
    first.dispatchEvent(new FakeEvent("cancel"));
    assert.equal(inputs(dom.doc.body).length, 0, "cancel takes it out");

    // A browser without the cancel event leaves the input behind: the next pick clears it.
    pickImages(() => { calls += 1; });
    pickImages(() => { calls += 1; });
    assert.equal(inputs(dom.doc.body).length, 1, "one picker input at a time");

    // Some browsers answer a cancel with a change that holds no files.
    const [last] = inputs(dom.doc.body);
    last.files = [];
    last.dispatchEvent(new FakeEvent("change"));
    assert.equal(calls, 0);
  } finally {
    dom.restore();
  }
});

test("Add photo is a static, sentence-case icon button bound to the terminal focused at the tap", async () => {
  const dom = installFakeDom();
  try {
    const { photoButton, PHOTO_NO_TERMINAL } = await import("./components.js");
    const sent: string[] = [];
    let focused: ((files: File[]) => void) | null = (files) => sent.push(`first:${files.length}`);
    const button = photoButton(() => focused) as unknown as FakeElement;
    assert.equal(button.getAttribute("aria-label"), "Add photo");
    assert.equal(button.title, "Add photo");
    assert.ok(button.classList.contains("af-term-photo"));
    const down = new FakeEvent("mousedown");
    button.dispatchEvent(down);
    assert.equal(down.defaultPrevented, true, "a press does not take the keyboard from the terminal");

    button.click();
    const [input] = inputs(dom.doc.body);
    assert.ok(input, "one tap opens the picker");
    // The focus moves while the picker is open: the images still go to the tab of the tap.
    focused = (files) => sent.push(`second:${files.length}`);
    input.files = [new File(["a"], "a.png", { type: "image/png" })];
    input.dispatchEvent(new FakeEvent("change"));
    assert.deepEqual(sent, ["first:1"]);

    focused = null;
    // flashNotice appends with appendChild, which the fake body lacks.
    Object.assign(dom.doc.body, { appendChild: (n: FakeElement) => dom.doc.body.append(n) });
    button.click();
    assert.equal(inputs(dom.doc.body).length, 0, "no terminal: no picker");
    const notice = dom.doc.body.childNodes.find((n) => (n as FakeElement).classList?.contains("af-copy-hint")) as FakeElement | undefined;
    assert.equal(notice?.textContent, PHOTO_NO_TERMINAL, "and never silently");
  } finally {
    dom.restore();
  }
});

test("New VS Code tab has a session-actions entry for the phone, with the header button's action (#8927)", async () => {
  const dom = installFakeDom();
  try {
    const { terminalChrome } = await import("./components.js");
    const kinds: string[] = [];
    const noop = () => {};
    const chrome = terminalChrome({ title: "s", copyLink: noop, handoff: noop, proposal: noop, retry: noop, markDelivered: noop, clearAttention: noop, newTab: (kind) => kinds.push(kind) });
    const entry = chrome.newVSCodeEntry as unknown as FakeElement;
    assert.equal(entry.textContent, "New VS Code tab");
    assert.equal(entry.hidden, true, "hidden until VS Code is offered, like the header button");
    assert.ok((chrome.menu.panel as unknown as FakeElement).contains(entry), "in the session actions the phone's app menu carries");
    entry.click();
    assert.deepEqual(kinds, ["vscode"]);
    chrome.dispose();
  } finally {
    dom.restore();
  }
});
