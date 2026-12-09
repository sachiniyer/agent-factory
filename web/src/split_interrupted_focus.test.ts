// Pins the deselect→reselect focus resume (#8053): when a setSession(null)
// teardown interrupted a keyboard-attached terminal and the SAME session is
// re-shown, the rebuilt pane gets the keyboard back rather than leaving DOM
// focus parked on document.body while store.focus still reads "terminal".
// The trigger is the transient unopenable flap — a fenced row can still
// deselect for an op's duration (a restore on an unreachable or swap-owned
// row, a respawn, a teardown): syncSplit deselects, the next roster event
// re-shows, and the different-session branch rebuilt an xterm nothing ever
// focused. (The live-session restore #8053 originally hit this stays bound
// now.) The disposed terminal's blur is suppressed, so without the
// interruptedTermFocus record nothing knew the keyboard had been interrupted.
//
// These stage SplitView's private state directly, the same way
// split_focus.test.ts and split_reconcile_focus.test.ts do — the real
// setSession path needs a DOM, an xterm and a live WS (the reEngage outcome is
// the same code reEngageFocusAfterRebuild already exercises), and the
// end-to-end behavior is pinned by the Playwright selftest.

import { test } from "node:test";
import assert from "node:assert/strict";
import { register } from "node:module";

import type { SplitCallbacks, SplitView as SplitViewType } from "./split.js";

// split.ts → terminal.ts → xterm's stylesheet + UMD bundle, neither of which plain
// node can load (esbuild resolves them at bundle time). Stub them out, then import
// the module dynamically so the hook is registered first (split_focus.test.ts
// precedent).
register("./browser_stub_loader.mjs", import.meta.url);
const { SplitView } = (await import("./split.js")) as { SplitView: typeof SplitViewType };
const { resetIds, singleLeaf, splitLeaf, leaves } = await import("./layout.js");

/** The private state the interrupted-focus record and reEngageFocusedPane read/write. */
type SplitViewInternals = {
  sessionId: string | null;
  focusedId: string | null;
  termHoldsFocus: boolean;
  tree: unknown;
  panes: Map<string, unknown>;
  interruptedTermFocus: { sessionId: string; leafId: string | null } | null;
  captureInterruptedTermFocus: () => void;
  takeInterruptedTermFocus: (sessionId: string) => { leafId: string | null } | null;
  reselectFocusedLeaf: (interrupted: { leafId: string | null } | null) => string | null;
  reEngageFocusedPane: () => void;
};

function recordCallbacks(): { cb: SplitCallbacks; calls: boolean[] } {
  const calls: boolean[] = [];
  return {
    calls,
    cb: {
      onStatus: () => {},
      onFocusChange: (f: boolean): void => {
        calls.push(f);
      },
      onLayout: () => {},
    },
  };
}

function makeView(): { view: SplitViewType; internals: SplitViewInternals; calls: boolean[] } {
  const { cb, calls } = recordCallbacks();
  const view = new SplitView(null as unknown as HTMLElement, cb);
  return { view, internals: view as unknown as SplitViewInternals, calls };
}

/** A pane with just the surface refocus()/blur() touch: focus and blur counters on
 *  its terminal (null for a web/VS Code pane, which carries no term). */
function fakePane(hasTerm: boolean): { pane: unknown; focused: () => number; blurred: () => number } {
  let focusCount = 0;
  let blurCount = 0;
  const pane = {
    container: { classList: { toggle: (): void => {} } },
    status: "open",
    term: hasTerm
      ? {
          focus: (): void => {
            focusCount++;
          },
          blur: (): void => {
            blurCount++;
          },
        }
      : null,
  };
  return { pane, focused: () => focusCount, blurred: () => blurCount };
}

// --- captureInterruptedTermFocus: what a deselect records ----------------------

test("a deselect while keyboard-attached records the session and pane it interrupted", () => {
  const { internals } = makeView();
  internals.sessionId = "session-a";
  internals.focusedId = "leaf-2";
  internals.termHoldsFocus = true;
  internals.captureInterruptedTermFocus();
  assert.deepEqual(internals.interruptedTermFocus, { sessionId: "session-a", leafId: "leaf-2" });
});

test("a deselect of a rail-mode view records nothing — there is no keyboard to resume", () => {
  // The operator had detached (Ctrl+] → blur corrector cleared termHoldsFocus), so
  // re-showing the session must NOT re-attach them to a rebuilt terminal.
  const { internals } = makeView();
  internals.sessionId = "session-a";
  internals.focusedId = "leaf-1";
  internals.termHoldsFocus = false;
  internals.captureInterruptedTermFocus();
  assert.equal(internals.interruptedTermFocus, null);
});

test("a deselect of an empty view records nothing", () => {
  const { internals } = makeView();
  internals.sessionId = null;
  internals.termHoldsFocus = true;
  internals.captureInterruptedTermFocus();
  assert.equal(internals.interruptedTermFocus, null);
});

test("a repeat deselect during the same unbound gap does not forget the interruption", () => {
  // syncSplit runs setSession on EVERY store change, so the unopenable window
  // can produce a second setSession(null) before the row re-opens. That call
  // has nothing attached; clobbering the record would strand the keyboard.
  const { internals } = makeView();
  internals.interruptedTermFocus = { sessionId: "session-a", leafId: "leaf-2" };
  internals.sessionId = null;
  internals.termHoldsFocus = false;
  internals.captureInterruptedTermFocus();
  assert.deepEqual(internals.interruptedTermFocus, { sessionId: "session-a", leafId: "leaf-2" });
});

// --- takeInterruptedTermFocus: the consume contract ----------------------------

test("re-showing the interrupted session returns the record and clears it", () => {
  const { internals } = makeView();
  internals.interruptedTermFocus = { sessionId: "session-a", leafId: "leaf-2" };
  assert.deepEqual(internals.takeInterruptedTermFocus("session-a"), { leafId: "leaf-2" });
  assert.equal(internals.interruptedTermFocus, null, "consumption is unconditional");
});

test("an explicit detach during the gap cancels the pending resume", () => {
  // Ctrl+] → focusRail() → splitView.blur(): the operator chose rail nav while
  // deselected, but DOM focus never leaves document.body — so focusParkedOnBody
  // alone cannot tell the detach from the flap. blur() must drop the record.
  const { internals } = makeView();
  internals.interruptedTermFocus = { sessionId: "session-a", leafId: "leaf-2" };
  (internals as unknown as { blur: () => void }).blur();
  assert.equal(internals.interruptedTermFocus, null, "a later user choice wins over the pending handoff");
  assert.equal(internals.takeInterruptedTermFocus("session-a"), null);
});

test("showing a DIFFERENT session returns null and still clears the record", () => {
  // A stale record must never arm an unrelated later show: if session-a was
  // interrupted but session-b is what comes up, nothing is resumed.
  const { internals } = makeView();
  internals.interruptedTermFocus = { sessionId: "session-a", leafId: "leaf-2" };
  assert.equal(internals.takeInterruptedTermFocus("session-b"), null);
  assert.equal(internals.interruptedTermFocus, null);
});

// --- reselectFocusedLeaf: which pane the re-show focuses -----------------------

test("the re-show focuses the pane the keyboard was in, not the tree's first leaf", () => {
  // The #8053 multi-pane hazard: leaves()[0] is tab 0's pane, so focusing it
  // would route the resumed keystrokes into a DIFFERENT tab's PTY than the one
  // the operator was typing in.
  const { internals } = makeView();
  resetIds();
  const root = singleLeaf(0);
  const tree = splitLeaf(root, root.id, "right", 1);
  const ids = leaves(tree).map((l) => l.id);
  internals.tree = tree;
  const focused = internals.reselectFocusedLeaf({ leafId: ids[1] as string });
  assert.equal(focused, ids[1]);
});

test("the re-show falls back to the first leaf when the interrupted pane is gone", () => {
  // The roster moved during the gap (the tab that pane was bound to closed), so
  // the interrupted leaf is no longer in the tree — the first leaf takes focus.
  const { internals } = makeView();
  resetIds();
  const tree = singleLeaf(0);
  internals.tree = tree;
  const focused = internals.reselectFocusedLeaf({ leafId: "leaf-gone" });
  assert.equal(focused, tree.id);
});

test("an uninterrupted show focuses the first leaf as before", () => {
  const { internals } = makeView();
  resetIds();
  const root = singleLeaf(0);
  const tree = splitLeaf(root, root.id, "right", 1);
  internals.tree = tree;
  assert.equal(internals.reselectFocusedLeaf(null), leaves(tree)[0]?.id);
});

// --- reEngageFocusedPane: the resume's outcome --------------------------------

test("a re-shown focused TERMINAL pane gets the keyboard back via refocus", () => {
  // The end state the #8053 fix needs: the rebuilt AttachTerminal's textarea
  // takes DOM focus, so typed input reaches the new pane's PTY again.
  const { internals, calls } = makeView();
  const pane = fakePane(true);
  internals.panes.set("leaf-1", pane.pane);
  internals.focusedId = "leaf-1";
  internals.reEngageFocusedPane();
  assert.equal(pane.focused(), 1, "the rebuilt terminal must receive focus()");
  assert.deepEqual(calls, [], "the textarea's own focus listener re-confirms store.focus");
});

test("a re-shown focused WEB pane reports the loss so store.focus lands on rail", () => {
  // The interrupted pane re-showed on a web/VS Code tab (the roster moved the
  // leaf onto an iframe kind): no terminal exists to hand the keyboard to, and
  // the suppressed blur never armed onPaneFocus's corrector — report the loss
  // here, exactly as reEngageFocusAfterRebuild does for a rebuilt web pane.
  const { internals, calls } = makeView();
  const pane = fakePane(false);
  internals.panes.set("leaf-1", pane.pane);
  internals.focusedId = "leaf-1";
  internals.termHoldsFocus = true;
  internals.reEngageFocusedPane();
  assert.equal(pane.focused(), 0, "a web pane has no term to focus");
  assert.deepEqual(calls, [false], "the focus loss is reported so store.focus becomes \"rail\"");
  assert.equal(internals.termHoldsFocus, false, "the keyboard-attached mirror is cleared");
});
