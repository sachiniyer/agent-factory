// #8954: a pane's find bar taking the keyboard makes that pane the focused one,
// and while a find box has the keyboard voice input has no terminal to type
// into. A click on the bar never reaches the pane-focus mousedown, so without
// this pane A's box could hold the keyboard while dictation went to pane B.

import { test } from "node:test";
import assert from "node:assert/strict";
import { register } from "node:module";

import type { SplitCallbacks, SplitView as SplitViewType } from "./split.js";

register("./browser_stub_loader.mjs", import.meta.url);
const { SplitView } = (await import("./split.js")) as { SplitView: typeof SplitViewType };

interface FakeTerm { voiceTarget: object; findFocused: boolean; findHasFocus(): boolean }
type Internals = {
  panes: Map<string, { container: { classList: { toggle(): void } }; term: FakeTerm }>;
  focusedId: string | null;
};

function fakeTerm(): FakeTerm {
  const t: FakeTerm = { voiceTarget: {}, findFocused: false, findHasFocus: () => t.findFocused };
  return t;
}

function stage() {
  const cb: SplitCallbacks = { onStatus: () => {}, onFocusChange: () => {}, onLayout: () => {} };
  const view = new SplitView(null as unknown as HTMLElement, cb);
  const internals = view as unknown as Internals;
  const a = fakeTerm();
  const b = fakeTerm();
  const container = { classList: { toggle: () => {} } };
  internals.panes.set("A", { container, term: a });
  internals.panes.set("B", { container, term: b });
  internals.focusedId = "B";
  return { view, internals, a, b };
}

test("focusing pane A's find box makes A the focused pane, and dictation has no target", () => {
  const { view, internals, a, b } = stage();
  assert.equal(view.focusedVoiceTarget(), b.voiceTarget, "before: dictation goes to B, the focused pane");
  a.findFocused = true;
  view.onFindFocus("A", true);
  assert.equal(internals.focusedId, "A");
  assert.equal(view.focusedVoiceTarget(), null, "never B's terminal while A's box has the keyboard");
});

test("the find box losing the keyboard keeps its pane focused and gives dictation its terminal back", () => {
  const { view, internals, a } = stage();
  a.findFocused = true;
  view.onFindFocus("A", true);
  a.findFocused = false;
  view.onFindFocus("A", false);
  assert.equal(internals.focusedId, "A");
  assert.equal(view.focusedVoiceTarget(), a.voiceTarget);
});

test("a find bar on a pane that is gone moves nothing", () => {
  const { view, internals } = stage();
  view.onFindFocus("gone", true);
  assert.equal(internals.focusedId, "B");
});
