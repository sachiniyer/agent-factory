// The rail as a tree (#8899): nesting by shown_under, folding, roll-up, the
// fold store and the "Move under…" list, without a DOM.

import { test } from "node:test";
import assert from "node:assert/strict";

import { ancestorsOf, foldOutlived, type FoldInput, heldFolds, loadTreeOpen, moveTargets, persistTreeOpen, sessionTree, treeParents } from "./session_tree.js";
import { Liveness, type SessionData } from "./types.js";

function s(id: string, under = "", over: Partial<SessionData> = {}): SessionData {
  return { id, title: id, branch: "b", liveness: Liveness.Ready, shown_under: under, ...over };
}
const archived = (id: string, under = "") => s(id, under, { liveness: Liveness.Archived });
const asking = (id: string, under = "") => s(id, under, { attention: { reason: "look", set_at: "2026-12-27T00:00:00Z" } });

function fold(over: Partial<FoldInput> = {}): FoldInput {
  return { open: new Set(), folded: new Set(), selectedId: null, revealAll: false, ...over };
}
/** "id@depth" for each drawn row, plus "+below" when folded with rows below. */
function drawn(list: SessionData[], f: FoldInput = fold()): string[] {
  return sessionTree(list, f).map((r) => `${r.session.id}@${r.depth}${!r.open && r.below > 0 ? `+${r.below}` : ""}`);
}

test("rows nest under the row shown_under names, siblings in list order", () => {
  const list = [s("a"), s("b"), s("a2", "a"), s("a1", "a"), s("b1", "b")];
  const open = fold({ open: new Set(["a", "b"]) });
  assert.deepEqual(drawn(list, open), ["a@0", "a2@1", "a1@1", "b@0", "b1@1"]);
});

test("children are folded by default and the folded row counts every row below", () => {
  const list = [s("a"), s("a1", "a"), s("a11", "a1"), s("a12", "a1"), s("b")];
  assert.deepEqual(drawn(list), ["a@0+3", "b@0"]);
  assert.deepEqual(drawn(list, fold({ open: new Set(["a"]) })), ["a@0", "a1@1+2", "b@0"]);
});

test("a shown_under that names no row in the list puts the row at the top layer", () => {
  const list = [s("a"), s("orphan", "gone"), s("self", "self")];
  assert.deepEqual(drawn(list), ["a@0", "orphan@0", "self@0"]);
});

test("a loop goes to the top layer and nothing is drawn twice or lost", () => {
  const list = [s("x", "y"), s("y", "x"), s("z", "x")];
  const rows = drawn(list, fold({ open: new Set(["x", "y"]) }));
  assert.deepEqual(rows, ["x@0", "z@1", "y@0"]);
  assert.deepEqual(ancestorsOf(treeParents(list), "z"), ["x"]);
});

test("archived rows stay flat in their own group, never parents", () => {
  // A stale shown_under naming an archived row must not hide a live one in the
  // archived group; and an archived row's own shown_under is ignored.
  const list = [s("live", "old"), archived("old"), archived("old2", "live")];
  assert.deepEqual(drawn(list, fold({ open: new Set(["live", "old"]) })), ["live@0", "old@0", "old2@0"]);
});

test("a child of an archived row shows under the ancestor the daemon names", () => {
  // The daemon resolves past the archived parent: grandchild.shown_under = root.
  const list = [s("root"), s("grandchild", "root"), archived("parent", "root")];
  assert.deepEqual(drawn(list, fold({ open: new Set(["root"]) })), ["root@0", "grandchild@1", "parent@0"]);
});

test("deep nesting keeps one depth step per level", () => {
  const list = [s("l0")];
  for (let i = 1; i <= 8; i++) list.push(s(`l${i}`, `l${i - 1}`));
  const all = new Set(list.map((r) => r.id ?? ""));
  assert.deepEqual(sessionTree(list, fold({ open: all })).map((r) => r.depth), [0, 1, 2, 3, 4, 5, 6, 7, 8]);
  assert.equal(sessionTree(list, fold())[0].below, 8);
});

test("the selected session opens the rows above it, leaving the stored state alone", () => {
  const list = [s("a"), s("a1", "a"), s("a11", "a1"), s("a12", "a1"), s("b"), s("b1", "b")];
  const f = fold({ selectedId: "a11" });
  assert.deepEqual(drawn(list, f), ["a@0", "a1@1", "a11@2", "a12@2", "b@0+1"]);
  assert.equal(f.open.size, 0);
});

test("a row folded while the selection is under it stays folded", () => {
  const list = [s("a"), s("a1", "a")];
  assert.deepEqual(drawn(list, fold({ selectedId: "a1", folded: new Set(["a"]) })), ["a@0+1"]);
});

test("a narrowed status filter opens every row so no match hides in a fold", () => {
  const list = [s("a"), s("a1", "a"), s("a11", "a1")];
  assert.deepEqual(drawn(list, fold({ revealAll: true })), ["a@0", "a1@1", "a11@2"]);
  // A filter that drops the parent leaves the match at the top layer.
  assert.deepEqual(drawn([s("a11", "a1")], fold()), ["a11@0"]);
});

test("a folded row rolls up a session below that needs the person, at any depth", () => {
  const list = [s("a"), s("a1", "a"), asking("a11", "a1"), s("b"), s("b1", "b")];
  const rows = sessionTree(list, fold());
  assert.deepEqual(rows.map((r) => [r.session.id, r.belowNeedsYou]), [["a", true], ["b", false]]);
});

test("moveTargets offers the project's live sessions but itself and those below it", () => {
  const list = [s("a"), s("a1", "a"), s("a11", "a1"), s("b"), archived("old")];
  assert.deepEqual(moveTargets(list, "a1").map((r) => r.id), ["a", "b"]);
  assert.deepEqual(moveTargets(list, "b").map((r) => r.id), ["a", "a1", "a11"]);
});

function withStorage(seed: Record<string, string> = {}): Map<string, string> {
  const store = new Map(Object.entries(seed));
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: (k: string) => store.get(k) ?? null, setItem: (k: string, v: string) => { store.set(k, v); } },
  });
  return store;
}

test("the fold store keeps opened ids per device and drops ids that are gone", () => {
  const store = withStorage();
  assert.deepEqual(loadTreeOpen(), []);
  assert.deepEqual(persistTreeOpen(["a", "gone", "b"], [s("a"), s("b")]), ["a", "b"]);
  assert.deepEqual(loadTreeOpen(), ["a", "b"]);
  store.set("af-tree-open", "{not json");
  assert.deepEqual(loadTreeOpen(), []);
  store.set("af-tree-open", JSON.stringify(["a", 3, null]));
  assert.deepEqual(loadTreeOpen(), ["a"]);
});

test("a fold held against the selection applies only while that selection lasts (#8906)", () => {
  const held = { selectedId: "a1", ids: ["a"] };
  assert.deepEqual(heldFolds(held, "a1"), ["a"]);
  assert.deepEqual(heldFolds(held, "b"), []);
  assert.deepEqual(heldFolds(undefined, null), []);
});

test("moving the selection away forgets a held fold, so coming back does not fold again (#8906)", () => {
  let held: { selectedId: string | null; ids: readonly string[] } | undefined = { selectedId: "a1", ids: ["a"] };
  const select = (id: string) => { if (foldOutlived(held, id)) held = undefined; return id; };
  assert.equal(foldOutlived(held, "a1"), false);
  select("b");
  const back = select("a1");
  assert.deepEqual(heldFolds(held, back), []);
});
