// The rail tree's controls (#8899): the fold button, a nested row, the
// "Move under…" action and its request, on a minimal DOM.

import { test } from "node:test";
import assert from "node:assert/strict";

import { AppShell, focusRestoreSelector, foldButton, rowControlStops, sessionRow } from "./ui.js";
import { canMove, reparentSession } from "./reparent_modal.js";
import type { TreeRow } from "./session_tree.js";
import { Liveness, type SessionData } from "./types.js";

class El extends EventTarget {
  children: El[] = [];
  className = "";
  textContent = "";
  onclick: ((e: Event) => void) | null = null;
  dataset: Record<string, string> = {};
  attrs = new Map<string, string>();
  props = new Map<string, string>();
  style = {
    setProperty: (k: string, v: string) => { this.props.set(k, v); },
    removeProperty: (k: string) => { this.props.delete(k); },
  };
  constructor(readonly tagName = "div") { super(); }
  append(...children: (El | string)[]) {
    for (const child of children) {
      if (typeof child === "string") this.textContent += child;
      else this.children.push(child);
    }
  }
  replaceChildren() { this.children = []; this.textContent = ""; }
  setAttribute(k: string, v: string) { this.attrs.set(k, v); }
  getAttribute(k: string) { return this.attrs.get(k) ?? null; }
  removeAttribute(k: string) { this.attrs.delete(k); }
  click() { this.onclick?.(new Event("click")); this.dispatchEvent(new Event("click")); }
  find(cls: string): El | undefined {
    for (const c of this.children) {
      if (c.className.split(" ").includes(cls)) return c;
      const deep = c.find(cls);
      if (deep) return deep;
    }
    return undefined;
  }
}
Object.assign(globalThis, {
  document: Object.assign(new EventTarget(), {
    createElement: (tag: string) => new El(tag),
    createElementNS: (_ns: string, tag: string) => new El(tag),
  }),
});

const sess = (over: Partial<SessionData> = {}): SessionData =>
  ({ id: "lead", title: "lead", branch: "b", liveness: Liveness.Ready, lifecycle_action: "archive", ...over });
const tree = (over: Partial<TreeRow> = {}): TreeRow =>
  ({ session: sess(), depth: 0, below: 3, open: false, belowNeedsYou: false, ...over });

test("a folded row's control is a button that says what is below and opens it", () => {
  const calls: boolean[] = [];
  const btn = foldButton("lead", tree(), (open) => calls.push(open)) as unknown as El;
  assert.equal(btn.tagName, "button");
  assert.equal(btn.getAttribute("aria-expanded"), "false");
  assert.equal(btn.getAttribute("aria-label"), "Show 3 sessions under lead");
  assert.equal(btn.find("af-row-fold-count")?.textContent, "3");
  assert.equal(btn.find("af-dot-attention"), undefined);
  btn.dispatchEvent(new Event("click"));
  assert.deepEqual(calls, [true]);
});

test("a folded row shows the needs-you mark when a session below needs the person", () => {
  const btn = foldButton("lead", tree({ below: 1, belowNeedsYou: true }), () => {}) as unknown as El;
  assert.ok(btn.find("af-dot-attention"));
  assert.equal(btn.getAttribute("aria-label"), "Show 1 session under lead · one needs you");
});

test("an open row's control folds and carries no count or mark", () => {
  const calls: boolean[] = [];
  const btn = foldButton("lead", tree({ open: true, belowNeedsYou: true }), (open) => calls.push(open)) as unknown as El;
  assert.equal(btn.getAttribute("aria-expanded"), "true");
  assert.equal(btn.getAttribute("aria-label"), "Fold 3 sessions under lead");
  assert.equal(btn.find("af-row-fold-count"), undefined);
  assert.equal(btn.find("af-dot-attention"), undefined);
  btn.dispatchEvent(new Event("click"));
  assert.deepEqual(calls, [false]);
});

test("a nested row is indented by its depth and a tap on the row still opens it", () => {
  const opened: string[] = [];
  const row = sessionRow(sess({ id: "w", title: "w" }), false, (id) => opened.push(id),
    () => new El() as unknown as HTMLElement, undefined,
    { row: tree({ depth: 2, below: 0 }), toggle: () => {} }) as unknown as El;
  assert.equal(row.props.get("--af-depth"), "2");
  assert.equal(row.find("af-row-fold"), undefined, "a row with nothing below has no fold control");
  row.click();
  assert.deepEqual(opened, ["w"]);
  // Reused at the top layer, the indent goes.
  sessionRow(sess({ id: "w", title: "w" }), false, () => {}, () => new El() as unknown as HTMLElement,
    row as unknown as HTMLElement, { row: tree({ depth: 0, below: 0 }), toggle: () => {} });
  assert.equal(row.props.has("--af-depth"), false);
});

test("a row with rows below carries the fold control", () => {
  const row = sessionRow(sess(), false, () => {}, () => new El() as unknown as HTMLElement, undefined,
    { row: tree(), toggle: () => {} }) as unknown as El;
  assert.ok(row.find("af-row-fold"));
});

function actionButtons(session: SessionData, reparent?: (s: SessionData) => void): El[] {
  const shell = {
    actions: { reparent, archive() {}, restore() {}, kill() {} },
    pendingRestores: null,
    runRailExit: (run: () => void) => run(),
    appControls: { dismiss() {} },
    patchLifecycleButton: () => {},
  };
  const build = (AppShell.prototype as unknown as {
    sessionActionButtons: (s: SessionData, surface: "rail" | "head") => El[];
  }).sessionActionButtons;
  return build.call(shell, session, "rail");
}

test("the action menu offers Move under… for a live session and opens it", () => {
  const moved: string[] = [];
  const buttons = actionButtons(sess({ can_kill: true }), (s) => moved.push(s.title));
  const move = buttons.find((b) => b.textContent === "Move under…");
  assert.ok(move);
  assert.equal(move.getAttribute("aria-label"), "Move “lead” under another session");
  move.dispatchEvent(new Event("click"));
  assert.deepEqual(moved, ["lead"]);
});

test("an archived session's menu has no Move under…", () => {
  const buttons = actionButtons(sess({ liveness: Liveness.Archived, lifecycle_action: "restore" }), () => {});
  assert.equal(buttons.find((b) => b.textContent === "Move under…"), undefined);
});

test("the move sends exactly one of parent_id or top, and returns the moved row", async () => {
  const sent: unknown[] = [];
  const prior = globalThis.fetch;
  globalThis.fetch = (async (_url: string, init: { body: string }) => {
    sent.push(JSON.parse(init.body));
    return new Response(JSON.stringify({ data: { instance: { id: "w", title: "worker" } } }), { status: 200 });
  }) as unknown as typeof fetch;
  try {
    const who = { id: "w", title: "worker" };
    assert.equal((await reparentSession(who, "lead-id", "")).id, "w");
    await reparentSession(who, "", "");
  } finally {
    globalThis.fetch = prior;
  }
  assert.deepEqual(sent, [
    { id: "w", title: "worker", repo_id: "", parent_id: "lead-id" },
    { id: "w", title: "worker", repo_id: "", top: true },
  ]);
});

test("Move can always be pressed, the shown place included, except while a move is in flight", () => {
  // Under an archived parent the row shows elsewhere than it sits, so the
  // preselected choice is a real move (#8906 review P3).
  assert.equal(canMove(false), true);
  assert.equal(canMove(true), false, "a pending move holds the dialog");
});

test("fold buttons rove with their row, like the actions trigger (#8906)", () => {
  const fold = { tabIndex: 0 }, more = { tabIndex: 0 };
  const row = { querySelectorAll: (sel: string) => (sel.includes(".af-row-fold") ? [more, fold] : [more]) };
  rowControlStops(row as unknown as ParentNode, false);
  assert.deepEqual([fold.tabIndex, more.tabIndex], [-1, -1], "an unselected row's controls leave the Tab order");
  rowControlStops(row as unknown as ParentNode, true);
  assert.deepEqual([fold.tabIndex, more.tabIndex], [0, 0], "the selected row's controls are stops");
});

test("a focused fold button is found again though its label flips (#8906)", () => {
  (globalThis as { CSS?: unknown }).CSS ??= { escape: (v: string) => v.replace(/["\\]/g, "\\$&") };
  const el = (cls: string, label: string | null) => ({
    classList: { contains: (c: string) => cls.split(" ").includes(c) },
    getAttribute: (k: string) => (k === "aria-label" ? label : null),
  }) as unknown as Element;
  assert.equal(focusRestoreSelector(el("af-ghost af-row-fold", "Show 3 sessions under lead")), ".af-row-fold");
  assert.equal(focusRestoreSelector(el("af-rail-action", "Archive session “lead”")), '[aria-label="Archive session “lead”"]');
  assert.equal(focusRestoreSelector(el("x", null)), null);
  assert.equal(focusRestoreSelector(null), null);
});
