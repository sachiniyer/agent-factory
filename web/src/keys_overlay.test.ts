// Tests for the `?` keys overlay (#8270). Two layers:
//
//  1. DOM/legend tests run keysOverlay() against the fake DOM and pin the
//     contract the issue asks for: the overlay renders every key decideKey
//     handles (both read nav.ts's KEY_BINDINGS, so this test is the drift
//     tripwire), grouped and in <kbd>s, inside an accessible dialog, and `?`
//     toggles it closed.
//  2. Wiring tests run index.ts's real onKeydown/openModal/closeModal —
//     extracted with the typescript AST, same technique as
//     modal_invoker.test.ts — against the REAL keysOverlay and decideKey, to
//     prove `?` opens the overlay in nav mode, restores focus on close, and
//     reaches a focused terminal as a typed character instead of opening.

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";

import { FakeEvent, installFakeDom, type FakeElement } from "./fakedom.js";
import { appbarControls } from "./components.js";
import { keysOverlay } from "./keys_overlay.js";
import { KEY_BINDINGS, KEY_GROUPS, decideKey } from "./nav.js";
import { keysOpenButton } from "./ui.js";

const fakeEl = (el: HTMLElement): FakeElement => el as unknown as FakeElement;

// ---------------------------------------------------------------------------
// Layer 1: the legend itself.
// ---------------------------------------------------------------------------

test("the overlay is an accessible dialog with one footer action", () => {
  const { doc, restore } = installFakeDom();
  try {
    const handle = keysOverlay(() => {});
    const el = fakeEl(handle.el);
    doc.body.append(el);
    const card = el.querySelector(".af-modal-card")!;
    assert.ok(card, "modalChrome card");
    // h() assigns role as the reflected property; the fakedom models it as an
    // own prop, so read it back the way it was set.
    assert.equal((card as unknown as { role: string }).role, "dialog");
    assert.equal(card.getAttribute("aria-modal"), "true");
    assert.equal(card.getAttribute("aria-label"), "Keyboard shortcuts");
    assert.equal(card.tabIndex, -1, "focusable but out of the tab order");
    const buttons = card.querySelectorAll("button");
    assert.equal(buttons.length, 2, "modalChrome's cancel + confirm pair");
    const [cancel, close] = buttons;
    assert.equal(cancel.hidden, true, "a static legend hides the redundant Cancel");
    assert.equal(close.hidden, false);
    assert.equal(close.textContent, "Close");
  } finally {
    restore();
  }
});

test("every key decideKey handles appears in the overlay — and nothing else does", () => {
  const { doc, restore } = installFakeDom();
  try {
    const handle = keysOverlay(() => {});
    const el = fakeEl(handle.el);
    doc.body.append(el);
    // The render contract: rows render grouped in KEY_GROUPS order (the overlay
    // groups the table; table order itself is dispatch precedence). Each
    // binding contributes its `display` labels when set (the 1–9 range), else
    // one label per chord. The rendered kbd list must equal exactly that — no
    // binding left out, no invented key.
    const grouped = KEY_GROUPS.flatMap((group) =>
      KEY_BINDINGS.filter((binding) => binding.group === group.id));
    const expected = grouped.flatMap(
      (binding) => binding.display ?? binding.chords.map((chord) => chord.label ?? chord.key),
    );
    const rendered = el.querySelectorAll("kbd").map((k) => k.textContent);
    assert.deepEqual(rendered, expected);
    // Every row keeps its description, so the legend stays a legend.
    const descriptions = el.querySelectorAll(".af-keys-desc").map((d) => d.textContent);
    assert.deepEqual(descriptions, grouped.map((binding) => binding.description));
    // Groups render in KEY_GROUPS order with their titles.
    const titles = el.querySelectorAll(".af-keys-group-title").map((t) => t.textContent);
    assert.deepEqual(titles, KEY_GROUPS.map((group) => group.title));
    // Copy rules: ` · ` separators between chords, and never "...".
    for (const sep of el.querySelectorAll(".af-keys-sep")) {
      assert.equal(sep.textContent, "·");
      assert.equal(sep.getAttribute("aria-hidden"), "true");
    }
    assert.ok(!el.textContent.includes("..."), "copy uses …, never three dots");
  } finally {
    restore();
  }
});

test("? pressed inside the overlay cancels it; other keys pass through", () => {
  const { doc, restore } = installFakeDom();
  try {
    let cancels = 0;
    const handle = keysOverlay(() => cancels++);
    const el = fakeEl(handle.el);
    doc.body.append(el);
    const card = el.querySelector(".af-modal-card")!;
    const other = new FakeEvent("keydown", { key: "x" });
    card.dispatchEvent(other);
    assert.equal(cancels, 0);
    assert.equal(other.defaultPrevented, false, "a plain key still types");
    const question = new FakeEvent("keydown", { key: "?" });
    card.dispatchEvent(question);
    assert.equal(cancels, 1, "? toggles the overlay closed");
    assert.equal(question.defaultPrevented, true);
    assert.equal(question.stopped, true, "the handled ? must not leak past the overlay");
  } finally {
    restore();
  }
});

test("the ? close listener is removed when the overlay closes", () => {
  const { doc, restore } = installFakeDom();
  try {
    let cancels = 0;
    const handle = keysOverlay(() => cancels++);
    const el = fakeEl(handle.el);
    doc.body.append(el);
    const card = el.querySelector(".af-modal-card")!;
    handle.close();
    card.dispatchEvent(new FakeEvent("keydown", { key: "?" }));
    assert.equal(cancels, 0, "a detached overlay cannot fire its cancel again");
  } finally {
    restore();
  }
});

test("the Keys appbar button is desktop-only: absent at 375px so the ⋯ disclosure stays empty", () => {
  const { restore } = installFakeDom();
  try {
    // The appbar's own breakpoint, faked at a phone width — the #2458/#2227
    // selftest specs assert the ⋯ trigger is hidden whenever the menu is empty.
    const query = Object.assign(new EventTarget(), { matches: true }) as unknown as MediaQueryList;
    const keys = keysOpenButton(query, () => {});
    const menu = appbarControls([keys.el], query);
    assert.equal(keys.el.hidden, true, "375px: a phone has no `?` — the button is absent");
    assert.equal(menu.trigger.hidden, true,
      "with its only item hidden the ⋯ trigger stays away, keeping the menu empty");
    Object.assign(query, { matches: false });
    query.dispatchEvent(new Event("change"));
    assert.equal(keys.el.hidden, false, "desktop renders the button inline");
    assert.equal(menu.trigger.hidden, true, "desktop shows controls inline, never the trigger");
    Object.assign(query, { matches: true });
    query.dispatchEvent(new Event("change"));
    assert.equal(keys.el.hidden, true, "shrinking back to a phone width removes it again");
    assert.equal(menu.trigger.hidden, true);
    menu.dispose();
    keys.dispose();
  } finally {
    restore();
  }
});

// ---------------------------------------------------------------------------
// Layer 2: the real wiring — onKeydown / openModal / closeModal from index.ts.
// ---------------------------------------------------------------------------

interface Harness {
  app: {
    onKeydown(e: unknown): void;
    openKeysOverlay(): void;
    closeModal(): void;
  };
  doc: ReturnType<typeof installFakeDom>["doc"];
  modalHost: FakeElement;
  rail: FakeElement;
  termHost: FakeElement;
  restore(): void;
  focusRailCalls: number;
}

// A fakedom element gets the two things the fake DOM does not model but
// openModal's canFocus() probes: getClientRects and the :disabled selector.
function realFocusable(el: FakeElement): FakeElement {
  (el as unknown as Record<string, unknown>).getClientRects = () => [{}];
  const orig = el.matches.bind(el);
  (el as unknown as Record<string, unknown>).matches = (selector: string) =>
    selector === ":disabled" ? false : orig(selector);
  return el;
}

function keyEvent(key: string, target: unknown) {
  return {
    key, target, code: key, repeat: false,
    altKey: false, ctrlKey: false, metaKey: false, shiftKey: false,
    getModifierState: () => false,
    defaultPrevented: false, stopped: false,
    preventDefault() { (this as { defaultPrevented: boolean }).defaultPrevented = true; },
    stopPropagation() { (this as { stopped: boolean }).stopped = true; },
  };
}

/** Builds the vm harness: real index.ts functions, real keysOverlay/decideKey,
 *  fake DOM, stub store/seams. `state` and `selected` are per-test. */
function harness(state: Record<string, unknown>, selected: unknown): Harness {
  const { doc, restore } = installFakeDom();
  const source = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  const ast = ts.createSourceFile("index.ts", source, ts.ScriptTarget.Latest, true);
  const names = new Set([
    "onKeydown", "openKeysOverlay", "openModal", "closeModal",
    "closeOverlays", "mountOverlay", "captureModalInvoker", "isNativeControl",
  ]);
  const handlers = ast.statements
    .filter((node) => ts.isFunctionDeclaration(node) && names.has(node.name?.text ?? ""))
    .map((node) => node.getText(ast))
    .join("\n");

  const modalHost = doc.createElement("div");
  doc.body.append(modalHost);
  const rail = realFocusable(doc.createElement("div"));
  rail.className = "af-rail";
  const root = doc.createElement("div");
  root.append(rail);
  doc.body.append(root);
  const termHost = doc.createElement("div");
  doc.body.append(termHost);

  const harnessObj: Harness = {
    app: null as unknown as Harness["app"],
    doc, modalHost, rail, termHost, restore,
    focusRailCalls: 0,
  };

  const context = {
    document: doc,
    CSS: { escape: (s: string) => s.replace(/["\\]/g, "\\$&") },
    getComputedStyle: () => ({ visibility: "visible" }),
    root, modalHost, termHost,
    keysOverlay, decideKey,
    store: { get: () => state },
    tabShortcutRepeat: { swallow: () => false, arm() {} },
    selectedSessionData: () => selected,
    isOpenableSession: () => true,
    filterSessions: (rows: unknown[]) => rows,
    orderedSessions: (rows: unknown[]) => rows,
    scopeToProject: (rows: unknown[]) => rows,
    sessionTabs: () => [{}],
    offeredNewTabKinds: () => [],
    canCloseTabs: () => true,
    closeConfigAssistant() {}, closeAccountLogin() {},
    focusRail() { harnessObj.focusRailCalls++; },
    moveSelection() {}, focusTerminal() {}, switchTab() {},
    createSessionTab() {}, closeSessionTab() {}, switchView() {},
    shell: null, splitView: { cyclePane() {}, closeFocusedPane() {} },
  };
  const code = ts.transpileModule(
    `let modal = null, restoreModalFocus = null, stopModalProjectionWatch = null, modalGeneration = 0;\n` +
      `let configAssistant = null, accountLogin = null;\n${handlers}`,
    { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None } },
  ).outputText;
  runInNewContext(code, context);
  harnessObj.app = context as unknown as Harness["app"];
  return harnessObj;
}

const RAIL_STATE = {
  phase: "app", focus: "rail", view: "sessions",
  sessions: [], selectedId: null, selectedProject: null,
  statusFilter: null, activeTab: 0,
};

test("? in nav mode opens the real overlay, focuses it, and ? closes it restoring the invoker", () => {
  const h = harness({ ...RAIL_STATE }, null);
  try {
    const { app, doc, modalHost } = h;
    // The invoker: a focused appbar control, e.g. the Keys button itself.
    const invoker = realFocusable(doc.createElement("button"));
    invoker.setAttribute("aria-label", "Keyboard shortcuts");
    doc.body.append(invoker);
    invoker.focus();

    const open = keyEvent("?", h.rail);
    app.onKeydown(open);
    assert.equal(open.defaultPrevented, true, "a handled nav key is ours");
    const backdrop = modalHost.firstElementChild as FakeElement;
    assert.ok(backdrop, "the overlay mounted into modalHost");
    const card = backdrop.querySelector(".af-modal-card")!;
    assert.equal(doc.activeElement, card, "focusCard puts focus inside the dialog");

    // While the overlay owns the keyboard, decideKey answers none for `?` — the
    // toggle is the overlay's own listener, so a typed ? in any OTHER modal's
    // field still works.
    const inside = keyEvent("?", card);
    app.onKeydown(inside);
    assert.equal(inside.defaultPrevented, false, "decideKey must not double-toggle the overlay");
    assert.equal(modalHost.firstElementChild, backdrop, "decideKey's none left it open");

    card.dispatchEvent(new FakeEvent("keydown", { key: "?" }));
    assert.equal(backdrop.isConnected, false, "the overlay detached");
    assert.equal(modalHost.firstElementChild, null);
    assert.equal(doc.activeElement, invoker, "focus returned to the control that was focused at open");
  } finally {
    h.restore();
  }
});

test("Escape closes the overlay through decideKey and falls back to the rail", () => {
  const h = harness({ ...RAIL_STATE }, null);
  try {
    const { app, doc, modalHost, rail } = h;
    // Focus rests on <body> — no invoker to return to, so the rail fallback runs.
    const open = keyEvent("?", rail);
    app.onKeydown(open);
    const backdrop = modalHost.firstElementChild as FakeElement;
    const card = backdrop.querySelector(".af-modal-card")!;
    assert.equal(doc.activeElement, card);

    const escape = keyEvent("Escape", card);
    app.onKeydown(escape);
    assert.equal(escape.defaultPrevented, true);
    assert.equal(backdrop.isConnected, false);
    assert.equal(doc.activeElement, rail, "with no invoker the rail takes focus");
    assert.equal(rail.tabIndex, -1);
    assert.equal(h.focusRailCalls, 1);
  } finally {
    h.restore();
  }
});

test("? with a focused terminal reaches the terminal — the overlay never opens", () => {
  const session = { id: "s" };
  const h = harness(
    { ...RAIL_STATE, focus: "terminal", sessions: [session], selectedId: "s" },
    session,
  );
  try {
    const { app, doc, modalHost, termHost } = h;
    // The xterm helper textarea inside termHost is terminal focus.
    const textarea = doc.createElement("textarea");
    termHost.append(textarea);
    const press = keyEvent("?", textarea);
    app.onKeydown(press);
    assert.equal(press.defaultPrevented, false, "unhandled: the event continues to xterm");
    assert.equal(press.stopped, false);
    assert.equal(modalHost.firstElementChild, null, "no overlay mounted");
  } finally {
    h.restore();
  }
});

test("? on a focused native control stays with the control, like every nav key", () => {
  const h = harness({ ...RAIL_STATE }, null);
  try {
    const { app, doc, modalHost } = h;
    const button = doc.createElement("button");
    doc.body.append(button);
    button.focus();
    const press = keyEvent("?", button);
    app.onKeydown(press);
    assert.equal(press.defaultPrevented, false);
    assert.equal(modalHost.firstElementChild, null,
      "native controls own their keys — the same gate that keeps Enter off buttons");
  } finally {
    h.restore();
  }
});
