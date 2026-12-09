// Pins the "focused pane's status becomes the header status" invariant on the
// OUT-OF-BAND focus re-points that bypass focusPane(): applyTabDrop, closePane,
// and reconcile's successor pick all re-point `focusedId` directly, and without an
// explicit publish the store keeps the PREVIOUS pane's status — e.g. a stale
// "reconnecting" + retryAt long after focus moved to a healthy pane — so the
// "Reconnecting…" chip and `main[data-term-status]` describe the wrong pane.
//
// The fix: every direct `focusedId` re-point calls publishFocusedStatus(), the
// shared helper focusPane() uses. These stage the pane map directly
// (split_close_focus.test.ts / split_tabdrop.test.ts precedent); the end-to-end
// behavior through a real xterm is pinned by the Playwright selftest.

import { test } from "node:test";
import assert from "node:assert/strict";
import { register } from "node:module";

import type { DragPayload } from "./layout.js";
import type { SplitCallbacks, SplitView as SplitViewType } from "./split.js";
import { TabKind } from "./types.js";

register("./browser_stub_loader.mjs", import.meta.url);
const { SplitView } = (await import("./split.js")) as { SplitView: typeof SplitViewType };

type TerminalStatus = "connecting" | "open" | "reconnecting" | "exited";

/** The private state applyTabDrop / closePane / focusPane / publishFocusedStatus
 *  read and write. Mirrors SplitView's field shape; the cast is confined here so
 *  the tests below read as ordinary calls (split_focus.test.ts precedent). */
type SplitViewInternals = {
  panes: Map<string, unknown>;
  tree: unknown;
  focusedId: string | null;
  tabKinds: number[];
  tabRealIds: string[];
  cb: SplitCallbacks;
  publishFocusedStatus: () => void;
  closePane: (id: string) => void;
  focusPane: (id: string) => void;
  setFocusedTab: (tab: number) => void;
  applyTabDrop: (pane: unknown, drag: DragPayload, x: number, y: number) => boolean;
};

/** A pane stand-in carrying just what publishFocusedStatus reads (status, retryAt),
 *  what focus()/blur() need (term), and what applyFocusClass needs (container).
 *  Mirrors fakePane() in split_close_focus.test.ts. */
function stagedPane(status: TerminalStatus, retryAt?: number): unknown {
  return {
    status,
    retryAt,
    container: { classList: { toggle: (): void => {} } },
    term: { focus: (): void => {}, blur: (): void => {} },
  };
}

/** Captures every onStatus call so a test can assert WHICH pane's status was
 *  published, and with what retryAt. */
function capturingCallbacks(): {
  cb: SplitCallbacks;
  statuses: Array<{ status: TerminalStatus; retryAt?: number }>;
} {
  const statuses: Array<{ status: TerminalStatus; retryAt?: number }> = [];
  return {
    statuses,
    cb: {
      onStatus: (status: TerminalStatus, retryAt?: number): void => {
        statuses.push({ status, retryAt });
      },
      onFocusChange: (): void => {},
      onLayout: (): void => {},
    },
  };
}

/** A pane stand-in whose zero-size rect zones "center" for any point —
 *  zoneAt's degenerate-rect guard answers center before the bands run. Mirrors
 *  centerPane() in split_tabdrop.test.ts. */
function centerPane(leafId: string): unknown {
  return {
    leafId,
    container: {
      getBoundingClientRect: () => ({ width: 0, height: 0, left: 0, top: 0, right: 0, bottom: 0 }),
    },
  };
}

/** Stages a 2-pane split [A(tab 0) | B(tab 1)] with the given pane statuses and
 *  focus on `focused`. tabRealIds ["a","b"] let resolveDragTab resolve a drag
 *  payload. No sessionId, so commit()'s reconcile no-ops and the ONLY thing that
 *  can publish status is publishFocusedStatus — exactly the no-rebuild condition
 *  the bug hides in. */
async function stageTwoPanes(
  aStatus: TerminalStatus,
  bStatus: TerminalStatus,
  bRetryAt: number | undefined,
  focused: "A" | "B",
): Promise<{
  view: SplitViewType;
  in_: SplitViewInternals;
  A: string;
  B: string;
  statuses: Array<{ status: TerminalStatus; retryAt?: number }>;
}> {
  const { leaves, resetIds, singleLeaf, splitLeaf } = await import("./layout.js");
  resetIds();
  const one = singleLeaf(0);
  const tree = splitLeaf(one, one.id, "right", 1);
  const [A, B] = leaves(tree).map((l) => l.id);
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.tree = tree;
  in_.tabRealIds = ["a", "b"];
  in_.panes.set(A, stagedPane(aStatus, aStatus === "reconnecting" ? 12_000 : undefined));
  in_.panes.set(B, stagedPane(bStatus, bRetryAt));
  in_.focusedId = focused === "A" ? A : B;
  return { view, in_, A, B, statuses };
}

// --- applyTabDrop: center-dropping a tab onto an unfocused pane publishes its status

test("applyTabDrop: center-dropping a tab onto an unfocused OPEN pane publishes 'open' (#4500 review)", async () => {
  // The #4500 scenario: A is "reconnecting" (troubled) and holds focus; B is "open"
  // (healthy). Dropping tab b on the center of the UNFOCUSED pane B already showing
  // it moves focus to B — the store must now publish B's "open", not keep A's stale
  // "reconnecting" + retryAt.
  const { in_, A, B, statuses } = await stageTwoPanes("reconnecting", "open", undefined, "A");
  const changed = in_.applyTabDrop(centerPane(B), { id: "b", index: 1, tabs: ["a", "b"] }, 0, 0);
  assert.equal(changed, true, "focus moved, so the drop is a real transition");
  assert.equal(in_.focusedId, B, "focus moved to the pane the drop landed on");
  assert.deepEqual(
    statuses,
    [{ status: "open", retryAt: undefined }],
    "B's 'open' status is published — the store must not keep A's stale 'reconnecting'",
  );
  void A;
});

test("applyTabDrop: center-dropping onto an unfocused RECONNECTING pane publishes 'reconnecting' + retryAt", async () => {
  // The symmetric case: B is the troubled one. Focus moves to B on the drop, so the
  // store must publish B's "reconnecting" + its retryAt — not keep A's "open".
  const { in_, A, B, statuses } = await stageTwoPanes("open", "reconnecting", 34_000, "A");
  in_.applyTabDrop(centerPane(B), { id: "b", index: 1, tabs: ["a", "b"] }, 0, 0);
  assert.equal(in_.focusedId, B);
  assert.deepEqual(
    statuses,
    [{ status: "reconnecting", retryAt: 34_000 }],
    "B's 'reconnecting' + retryAt is published",
  );
  void A;
});

// --- closePane: closing the focused pane publishes the successor's status

test("closePane: closing the focused 'reconnecting' pane publishes the successor's 'open' status", async () => {
  // A is "reconnecting" and holds focus; closing A moves focus to the sibling B
  // ("open"). The store must publish B's "open" — not keep A's now-meaningless
  // "reconnecting" + stale retryAt.
  const { in_, A, B, statuses } = await stageTwoPanes("reconnecting", "open", undefined, "A");
  in_.closePane(A);
  assert.equal(in_.focusedId, B, "focus moved to the sibling successor");
  assert.deepEqual(
    statuses,
    [{ status: "open", retryAt: undefined }],
    "the successor's 'open' status is published — the store must not keep the closed pane's 'reconnecting'",
  );
});

test("closePane: closing the focused 'open' pane publishes the successor's 'reconnecting' + retryAt", async () => {
  // The symmetric case: focus is on the healthy A and moves to the troubled B.
  const { in_, A, B, statuses } = await stageTwoPanes("open", "reconnecting", 56_000, "A");
  in_.closePane(A);
  assert.equal(in_.focusedId, B);
  assert.deepEqual(
    statuses,
    [{ status: "reconnecting", retryAt: 56_000 }],
    "the successor's 'reconnecting' + retryAt is published",
  );
});

test("closePane: closing a NON-focused pane does not re-publish status", async () => {
  // Focus stays on A when an unrelated pane B is closed — the heldFocus branch
  // (and its publishFocusedStatus) is skipped, so no status is published at all.
  const { in_, A, B, statuses } = await stageTwoPanes("reconnecting", "open", undefined, "A");
  in_.closePane(B);
  assert.equal(in_.focusedId, A, "focus stays on A");
  assert.deepEqual(statuses, [], "no status publish — the focused pane did not change");
});

// --- publishFocusedStatus: the shared helper (used by focusPane + all re-point sites)

test("publishFocusedStatus: publishes the focused pane's 'reconnecting' status with retryAt", async () => {
  const { resetIds, singleLeaf } = await import("./layout.js");
  resetIds();
  const leaf = singleLeaf(0);
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.tree = leaf;
  in_.panes.set(leaf.id, stagedPane("reconnecting", 78_000));
  in_.focusedId = leaf.id;
  in_.publishFocusedStatus();
  assert.deepEqual(statuses, [{ status: "reconnecting", retryAt: 78_000 }]);
});

test("publishFocusedStatus: 'open' status is published with undefined retryAt", async () => {
  const { resetIds, singleLeaf } = await import("./layout.js");
  resetIds();
  const leaf = singleLeaf(0);
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.tree = leaf;
  in_.panes.set(leaf.id, stagedPane("open"));
  in_.focusedId = leaf.id;
  in_.publishFocusedStatus();
  assert.deepEqual(statuses, [{ status: "open", retryAt: undefined }]);
});

test("publishFocusedStatus: no-op when no pane is focused (focusedId null)", async () => {
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.panes.set("leaf-1", stagedPane("open"));
  in_.focusedId = null;
  in_.publishFocusedStatus();
  assert.deepEqual(statuses, [], "nothing is published when focusedId is null");
  void view;
});

test("publishFocusedStatus: no-op when the focused pane is absent from the map", async () => {
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.focusedId = "ghost";
  in_.publishFocusedStatus();
  assert.deepEqual(statuses, [], "nothing is published when the focused pane does not exist");
  void view;
});

// --- focusPane: the established path must still publish (regression guard) ----

test("focusPane: a real focus change publishes the newly focused pane's status", async () => {
  const { in_, A, B, statuses } = await stageTwoPanes("reconnecting", "open", undefined, "A");
  in_.focusPane(B);
  assert.equal(in_.focusedId, B);
  assert.deepEqual(
    statuses,
    [{ status: "open", retryAt: undefined }],
    "focusPane publishes the newly focused pane's status — the invariant it established",
  );
  void A;
});

test("focusPane: re-focusing the pane that already holds focus does not re-publish", async () => {
  // focusPane early-returns when focusedId already equals the leaf — a redundant
  // publish would be harmless, but the early return is the contract that keeps
  // layoutGeneration honest (a no-op focus move must not invalidate an in-flight
  // close). Pin both halves: no status published AND no generation bump.
  const { view, in_, A, statuses } = await stageTwoPanes("reconnecting", "open", undefined, "A");
  const before = view.layoutGeneration();
  in_.focusPane(A);
  assert.equal(view.layoutGeneration(), before, "a no-op focus move must not bump the generation");
  assert.deepEqual(statuses, [], "re-focusing the already-focused pane publishes nothing");
});

// --- setFocusedTab: a tab click that re-points focus WITHOUT rebuilding the tree
//
// showTab re-points focusedId directly (it does not go through focusPane), and the
// unchanged-tree branch — clicking an already-mounted Docs tab in a proposal view
// keeps the tree but moves focus to the Docs leaf — leaves reconcile with nothing
// to rebuild, so without an explicit publish the store keeps the PREVIOUS pane's
// status (a stuck "reconnecting" + stale retryAt on a healthy Docs pane).

/** Stages the proposal view [Agent(tab 0) | Docs(tab 1)] with the given pane statuses
 *  and focus on `focused`. tabKinds marks tab 0 Agent and tab 1 Docs so docs_autosplit
 *  recognizes the proposal view; the tabRealIds let setFocusedTab index them. No
 *  sessionId, so commit()'s reconcile no-ops and the ONLY thing that can publish
 *  status is publishFocusedStatus. */
async function stageProposalView(
  agentStatus: TerminalStatus,
  docsStatus: TerminalStatus,
  docsRetryAt: number | undefined,
  focused: "agent" | "docs",
): Promise<{
  view: SplitViewType;
  in_: SplitViewInternals;
  agent: string;
  docs: string;
  statuses: Array<{ status: TerminalStatus; retryAt?: number }>;
}> {
  const { leaves, resetIds, singleLeaf, splitLeaf } = await import("./layout.js");
  resetIds();
  const agentLeaf = singleLeaf(0);
  const tree = splitLeaf(agentLeaf, agentLeaf.id, "right", 1);
  const [agent, docs] = leaves(tree).map((l) => l.id);
  const { cb, statuses } = capturingCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const in_ = view as unknown as SplitViewInternals;
  in_.tree = tree;
  in_.tabKinds = [TabKind.Agent, TabKind.Docs];
  in_.tabRealIds = ["a", "b"];
  in_.panes.set(agent, stagedPane(agentStatus, agentStatus === "reconnecting" ? 12_000 : undefined));
  in_.panes.set(docs, stagedPane(docsStatus, docsRetryAt));
  in_.focusedId = focused === "agent" ? agent : docs;
  return { view, in_, agent, docs, statuses };
}

test("setFocusedTab: clicking an already-mounted Docs tab publishes the Docs pane's status", async () => {
  // The proposal view is already Agent | Docs; focus is on the reconnecting Agent
  // pane. Clicking the mounted Docs tab leaves the tree unchanged and re-points
  // focus to the Docs leaf — so the store must publish the Docs "open" status, not
  // keep the Agent pane's stale "reconnecting" + retryAt.
  const { in_, agent, docs, statuses } = await stageProposalView("reconnecting", "open", undefined, "agent");
  in_.setFocusedTab(1);
  assert.equal(in_.focusedId, docs, "focus moved to the Docs leaf");
  assert.deepEqual(
    statuses,
    [{ status: "open", retryAt: undefined }],
    "the Docs leaf's 'open' status is published — the store must not keep the Agent pane's stale 'reconnecting'",
  );
  void agent;
});

test("setFocusedTab: clicking the tab the focused leaf already shows does not re-publish", async () => {
  // Focus is already on the Docs leaf and the Docs tab is clicked: showTab returns
  // the same focus, so publishFocusedStatus must not fire (a no-op tab click must
  // not churn the header status).
  const { in_, docs, statuses } = await stageProposalView("reconnecting", "open", undefined, "docs");
  in_.setFocusedTab(1);
  assert.equal(in_.focusedId, docs, "focus stays on the Docs leaf");
  assert.deepEqual(statuses, [], "clicking the tab the focused pane already shows publishes nothing");
});

