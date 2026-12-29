import { test } from "node:test";
import assert from "node:assert/strict";
import * as components from "./components.js";

// Small eventful DOM for component units; real geometry is asserted by the recorder.
class Element extends EventTarget {
  children: Element[] = [];
  parentNode: Element | null = null;
  get nextSibling(): Element | null { return this.parentNode?.children[this.parentNode.children.indexOf(this) + 1] ?? null; }
  insertBefore(child: Element, next: Element | null) {
    if (child.parentNode) child.parentNode.children = child.parentNode.children.filter(el => el !== child);
    child.parentNode = this;
    const at = next ? this.children.indexOf(next) : -1;
    this.children.splice(at < 0 ? this.children.length : at, 0, child);
  }
  className = "";
  hidden = false;
  title = "";
  textContent = "";
  attrs = new Map<string, string>();
  constructor(readonly tagName = "div") { super(); }
  append(...children: (Element | string)[]) {
    for (const child of children) {
      if (typeof child === "string") this.textContent += child;
      else this.insertBefore(child, null);
    }
  }
  replaceChildren(...children: (Element | string)[]) { this.children = []; this.textContent = ""; this.append(...children); }
  setAttribute(key: string, value: string) { this.attrs.set(key, value); }
  getAttribute(key: string) { return this.attrs.get(key) ?? null; }
  contains(node: Element): boolean { return node === this || this.children.some(child => child.contains(node)); }
  focus() { doc.activeElement = this; }
  blur() { if (doc.activeElement === this) doc.activeElement = null; }
  click() { this.dispatchEvent(new Event("click")); }
}
const doc = Object.assign(new EventTarget(), {
  activeElement: null as Element | null,
  createElement: (tag: string) => new Element(tag),
  createElementNS: (_ns: string, tag: string) => new Element(tag),
});
const classOf = (el: Element) => el.getAttribute("class") ?? el.className;
// What CSS would compute for an element; the narrow attention bell (#8930) is the one that varies.
let narrowBellShown = false;
Object.assign(globalThis, {
  document: doc,
  getComputedStyle: (el: Element) => ({ display: classOf(el).includes("af-term-attention-narrow") && !narrowBellShown ? "none" : "inline-block" }),
});
function media(width: number) {
  return Object.assign(new EventTarget(), { matches: width <= 768 }) as unknown as MediaQueryList;
}
function controls(width: number) {
  const theme = new Element();
  theme.append("Light · Dark · System");
  const disconnect = new Element("button");
  disconnect.append("Disconnect");
  const query = media(width);
  const create = components.appbarControls;
  assert.equal(typeof create, "function", "app controls must reuse a responsive disclosure component");
  return { menu: create([theme, disconnect] as unknown as HTMLElement[], query), query, theme, disconnect };
}

test("phone header at 360 folds secondary controls; desktop renders the same controls inline", () => {
  for (const width of [360, 1440]) {
    const { menu, theme, disconnect } = controls(width);
    assert.equal(menu.trigger.hidden, width > 768);
    assert.equal(menu.panel.hidden, width <= 768);
    assert.ok((menu.panel as unknown as Element).contains(theme));
    assert.ok((menu.panel as unknown as Element).contains(disconnect));
    menu.close();
    assert.equal(menu.panel.hidden, width <= 768, "desktop controls stay exposed when another menu opens");
    menu.dispose();
  }
});

test("phone overflow has native keyboard activation and Escape returns focus to its trigger", () => {
  const { menu, query } = controls(360);
  assert.equal((menu.trigger as unknown as Element).tagName, "button");
  menu.trigger.click(); // Native Enter/Space dispatch click on a button.
  assert.equal(menu.panel.hidden, false);
  assert.equal(menu.trigger.getAttribute("aria-expanded"), "true");
  const escape = Object.assign(new Event("keydown", { cancelable: true }), { key: "Escape" });
  menu.el.dispatchEvent(escape);
  assert.equal(menu.panel.hidden, true);
  assert.equal(doc.activeElement, menu.trigger);
  assert.equal(escape.defaultPrevented, true);
  menu.open();
  Object.assign(query, { matches: false });
  query.dispatchEvent(new Event("change"));
  assert.equal(menu.trigger.hidden, true);
  assert.equal(menu.panel.hidden, false);
  const desktopControl = (menu.panel as unknown as Element).children[1];
  desktopControl.focus();
  menu.el.dispatchEvent(Object.assign(new Event("keydown"), { key: "Escape" }));
  assert.equal(doc.activeElement, desktopControl, "desktop Escape must not focus a hidden trigger");
  Object.assign(query, { matches: true });
  query.dispatchEvent(new Event("change"));
  assert.equal(menu.panel.hidden, true, "returning to phone closes the overflow");
  menu.dispose();
});

test("truncated session title retains the complete name for pointer and accessible text", () => {
  const title = "Review the focused-session header across all phone widths";
  const chrome = components.terminalChrome({ title, copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
  assert.equal(chrome.title.title, title, "ellipsis must have a full-name route");
  assert.equal(chrome.title.textContent, title);
  assert.equal(chrome.title.getAttribute("aria-label"), title);
  chrome.dispose();
});

test("session-first composition moves all secondary controls into one menu and restores desktop order", () => {
  const compose = components.sessionFirstComposition;
  assert.equal(typeof compose, "function");
  const header = new Element();
  const head = new Element();
  const panel = new Element();
  const title = new Element();
  const keyboard = new Element();
  const controls = ["Switch project", "Sessions · Tasks · Config", "Light · Dark · System", "Disconnect", "Actions", "Session tabs"].map(label => {
    const el = new Element(); el.textContent = label; return el;
  });
  head.append(title, keyboard);
  header.append(...controls);
  const composition = compose([[title, header], [keyboard, header], ...controls.map(el => [el, panel])] as unknown as [HTMLElement, HTMLElement][]);
  composition.setActive(false);
  assert.deepEqual(header.children, controls, "desktop keeps controls inline");
  composition.setActive(true);
  assert.deepEqual(panel.children, controls, "360px has every secondary control in the disclosure");
  assert.deepEqual(header.children, [title, keyboard]);
  composition.setActive(false);
  assert.deepEqual(header.children, controls);
  assert.deepEqual(head.children, [title, keyboard]);
});

test("session-first applies to selected terminals at phone widths, regardless of drawer visibility or keyboard ownership", () => {
  for (const width of [360, 390, 430, 768, 1440]) {
    for (const kind of [0, 1, 2, 3, 4, null]) {
      assert.equal(components.isSessionFirst(width <= 768, "sessions", kind), width <= 768 && kind !== null && kind <= 2);
      for (const view of ["tasks", "config"]) assert.equal(components.isSessionFirst(width <= 768, view, kind), false);
    }
  }
});

for (const dismissal of ["Escape", "toggle", "outside"]) {
  test(`explicit phone ${dismissal} clears carried session state, responsive closes do not`, () => {
    const session = components.actionsDisclosure();
    const query = media(1280);
    const outer = components.appbarControls([], query, () => {}, () => session.close());
    session.open();
    Object.assign(query, { matches: true });
    query.dispatchEvent(new Event("change"));
    assert.equal(session.trigger.getAttribute("aria-expanded"), "true", "resize is not a user dismissal");
    outer.open();
    outer.close();
    assert.equal(session.trigger.getAttribute("aria-expanded"), "true", "picker return must preserve user-opened state");
    outer.trigger.click(); // Native Enter/Space activation emits click without mousedown.
    if (dismissal === "Escape") outer.el.dispatchEvent(Object.assign(new Event("keydown"), { key: "Escape" }));
    else if (dismissal === "toggle") outer.trigger.click();
    else doc.dispatchEvent(new Event("mousedown"));
    assert.equal(outer.trigger.getAttribute("aria-expanded"), "false");
    assert.equal(session.trigger.getAttribute("aria-expanded"), "false");
    Object.assign(query, { matches: false });
    query.dispatchEvent(new Event("change"));
    assert.equal(session.trigger.getAttribute("aria-expanded"), "false", "dismissed state must not return on desktop");
    outer.dispose();
    session.dispose();
  });
}

test("phone panel actions can dismiss carried session state", () => {
  const session = components.actionsDisclosure();
  const outer = components.appbarControls([], media(360), () => {}, () => session.close());
  session.open();
  outer.open();
  outer.dismiss();
  assert.equal(outer.trigger.getAttribute("aria-expanded"), "false");
  assert.equal(session.trigger.getAttribute("aria-expanded"), "false");
  outer.dispose();
  session.dispose();
});

test("hiding the last phone control moves focus out before the menu hides", () => {
  const callbacks: (() => void)[] = [];
  const saved = (globalThis as { MutationObserver?: unknown }).MutationObserver;
  Object.assign(globalThis, { MutationObserver: class { constructor(cb: () => void) { callbacks.push(cb); } observe() {} disconnect() {} } });
  try {
    const install = new Element("button");
    const switcher = new Element("button");
    const menu = components.appbarControls([install] as unknown as HTMLElement[], media(360), () => {}, () => {}, () => switcher as unknown as HTMLElement);
    menu.open();
    install.focus();
    install.hidden = true;
    for (const cb of callbacks) cb();
    assert.equal(menu.trigger.hidden, true);
    assert.equal(doc.activeElement, switcher, "focus must land on a visible app-bar control");
    menu.dispose();
  } finally {
    Object.assign(globalThis, { MutationObserver: saved });
  }
});

test("the second click of a double-click does not create a second tab", () => {
  const kinds: string[] = [];
  const chrome = components.terminalChrome({ title: "s", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab(kind) { kinds.push(kind); } });
  const click = (detail: number) => Object.assign(new Event("click"), { detail });
  chrome.newTerminal.dispatchEvent(click(1));
  chrome.newTerminal.dispatchEvent(click(2));
  chrome.newVSCode.dispatchEvent(click(0));
  assert.deepEqual(kinds, ["shell", "vscode"], "keyboard activation reports detail 0 and must still create");
  chrome.dispose();
});

test("the second press of a double-click does not take focus from the new terminal", () => {
  const chrome = components.terminalChrome({ title: "s", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
  const press = (detail: number) => Object.assign(new Event("mousedown", { cancelable: true }), { detail });
  const first = press(1);
  chrome.newTerminal.dispatchEvent(first);
  assert.equal(first.defaultPrevented, false);
  const second = press(2);
  chrome.newTerminal.dispatchEvent(second);
  assert.equal(second.defaultPrevented, true, "a prevented mousedown leaves focus where the first create put it");
  chrome.dispose();
});

test("attention chip shows only while the agent asks, and only its × dismisses it", () => {
  let dismissed = 0;
  const chip = components.attentionChip(() => { dismissed++; });
  const el = chip.el as unknown as Element;
  assert.equal(el.hidden, true, "no request, no chip");
  chip.patch(true, "Pick A or B");
  assert.equal(el.hidden, false);
  assert.equal((chip.dismiss as unknown as Element).getAttribute("aria-label"), "Dismiss attention request", "360px and wider: one press dismisses, and says so");
  assert.equal(el.title, "Needs attention: Pick A or B");
  el.click();
  assert.equal(dismissed, 0, "a click on the chip body is not a dismissal");
  (chip.dismiss as unknown as Element).click();
  assert.equal(dismissed, 1);
  chip.patch(false, "");
  assert.equal(el.hidden, true);
});

test("below 360px the attention chip's first tap shows the reason, and only a second tap dismisses (#8930)", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const notices: string[] = [];
  Object.assign(doc, { body: { appendChild: (n: Element) => { notices.push(n.textContent); } } });
  narrowBellShown = true;
  try {
    let dismissed = 0;
    const chip = components.attentionChip(() => { dismissed++; });
    const dismiss = chip.dismiss as unknown as Element;
    const bells = dismiss.children.filter((c) => classOf(c).includes("af-term-attention-narrow"));
    assert.equal(bells.length, 1, "the button carries the bell the narrow chip shows in place of the ×");
    assert.ok(classOf(bells[0]).includes("af-term-attention-bell"), "the same blinking bell, with its reduced-motion fallback");
    chip.patch(true, "Pick A or B");
    assert.equal(dismiss.getAttribute("aria-label"), components.ATTENTION_SHOW, "its name says the press shows the request");
    dismiss.click();
    assert.equal(dismissed, 0, "one tap does not throw the request away");
    assert.equal(dismiss.getAttribute("aria-label"), "Dismiss attention request", "armed, its name says the next press dismisses");
    assert.deepEqual(notices, [`Needs attention: Pick A or B · ${components.ATTENTION_PRESS_AGAIN}`], "it shows the reason first");
    dismiss.click();
    assert.equal(dismissed, 1, "the second tap dismisses");

    // The second tap must follow while the reason is still on screen.
    chip.patch(true, "Again");
    dismiss.click();
    t.mock.timers.tick(2500);
    dismiss.click();
    assert.equal(dismissed, 1, "after the notice is gone, a tap shows the reason again");
    assert.equal(notices.length, 3);
    // A new reason re-arms: it has not been shown yet.
    chip.patch(true, "Something else");
    dismiss.click();
    assert.equal(dismissed, 1, "a reason that changed after the first tap is shown before dismissing");
    assert.equal(notices.at(-1), `Needs attention: Something else · ${components.ATTENTION_PRESS_AGAIN}`);
    dismiss.click();
    assert.equal(dismissed, 2);
    assert.equal(dismiss.getAttribute("aria-label"), components.ATTENTION_SHOW, "disarmed by the dismissal");

    // A request without a reason keeps the same title, so only hiding disarms it.
    chip.patch(true, "");
    dismiss.click();
    chip.patch(false, "");
    chip.patch(true, "");
    dismiss.click();
    assert.equal(dismissed, 2, "a chip that hid and came back shows its request again first");
    assert.equal(notices.at(-1), `Needs attention · ${components.ATTENTION_PRESS_AGAIN}`);
  } finally {
    narrowBellShown = false;
    Object.assign(doc, { body: undefined });
  }
});

test("the row's New VS Code button and its phone menu entry show and hide together (#8930)", () => {
  const chrome = components.terminalChrome({ title: "s", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
  const row = chrome.newVSCode as unknown as Element;
  const entry = chrome.newVSCodeEntry as unknown as Element;
  for (const kinds of [["shell", "vscode"], ["shell"], [], ["vscode"]]) {
    chrome.offerNewTabs(kinds);
    const offered = kinds.includes("vscode");
    assert.equal(row.hidden, !offered, `row button for ${JSON.stringify(kinds)}`);
    assert.equal(entry.hidden, !offered, `menu entry for ${JSON.stringify(kinds)}`);
    assert.equal((chrome.newTerminal as unknown as Element).hidden, !kinds.includes("shell"));
  }
  chrome.dispose();
});

test("the session header carries the attention chip, hidden until a request exists", () => {
  const chrome = components.terminalChrome({ title: "s", copyLink() {}, handoff() {}, proposal() {}, retry() {}, markDelivered() {}, clearAttention() {}, newTab() {} });
  assert.ok((chrome.head as unknown as Element).children.includes(chrome.attention.el as unknown as Element));
  assert.equal((chrome.attention.el as unknown as Element).hidden, true);
  chrome.dispose();
});
