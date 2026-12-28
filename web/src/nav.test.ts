// Tests for the keyboard/focus state machine (#1693): the TUI-style nav-vs-attach
// model that makes j/k ALWAYS navigate the rail. These pin the exact transitions
// the play-test exercises — nav mode moves the selection, Enter attaches, a focused
// terminal sends every key to the agent (Escape included, as its interrupt) with
// ctrl+] the sole keyboard detach, and a modal owns the keyboard — with no DOM and
// no daemon, exactly as sessions.test.ts pins the list reducer.

import { test } from "node:test";
import assert from "node:assert/strict";

import { KEY_BINDINGS, type NavContext, cycleView, decideKey, nextSelection } from "./nav.js";


const IDS = ["a", "b", "c"];

function ctx(over: Partial<NavContext> = {}): NavContext {
  return {
    focus: "rail",
    modalOpen: false,
    view: "sessions",
    orderedIds: IDS,
    selectedId: "b",
    tabCount: 1,
    activeTab: 0,
    newTabKinds: ["shell", "vscode"],
    tabClosable: true,
    ...over,
  };
}

test("nextSelection: j/k move within the list and clamp at the ends", () => {
  assert.equal(nextSelection(IDS, "b", 1), "c");
  assert.equal(nextSelection(IDS, "b", -1), "a");
  assert.equal(nextSelection(IDS, "c", 1), "c", "clamped at the bottom");
  assert.equal(nextSelection(IDS, "a", -1), "a", "clamped at the top");
});

test("nextSelection: from no selection, down lands first and up lands last", () => {
  assert.equal(nextSelection(IDS, null, 1), "a");
  assert.equal(nextSelection(IDS, null, -1), "c");
  assert.equal(nextSelection([], null, 1), null, "empty list has nothing to select");
});

test("nav mode: j/k and arrows move the selection", () => {
  assert.deepEqual(decideKey("j", ctx()), { kind: "select", id: "c" });
  assert.deepEqual(decideKey("ArrowDown", ctx()), { kind: "select", id: "c" });
  assert.deepEqual(decideKey("k", ctx()), { kind: "select", id: "a" });
  assert.deepEqual(decideKey("ArrowUp", ctx()), { kind: "select", id: "a" });
});

test("nav mode: an unrelated key is not ours (passes through)", () => {
  assert.deepEqual(decideKey("x", ctx()), { kind: "none" });
  assert.deepEqual(decideKey("Escape", ctx()), { kind: "none" }, "Escape does nothing in nav mode");
});

test("nav mode: Enter on a selection attaches; Enter with none selected is a no-op", () => {
  assert.deepEqual(decideKey("Enter", ctx({ selectedId: "b" })), { kind: "attach" });
  assert.deepEqual(decideKey("Enter", ctx({ selectedId: null })), { kind: "none" });
});

test("terminal mode: every key reaches the agent, Escape included; only ctrl+] returns to the rail", () => {
  const t = ctx({ focus: "terminal" });
  assert.deepEqual(decideKey("j", t), { kind: "none" }, "j reaches the agent, does NOT navigate");
  assert.deepEqual(decideKey("ArrowDown", t), { kind: "none" });
  assert.deepEqual(decideKey("Enter", t), { kind: "none" }, "Enter reaches the agent");
  assert.deepEqual(decideKey("x", t), { kind: "none" });
  // #2517: Escape is the agent's INTERRUPT key, so it forwards like any other key
  // rather than detaching — the whole point of the fix.
  assert.deepEqual(decideKey("Escape", t), { kind: "none" }, "Escape forwards to the agent as its interrupt");
  // ctrl+] is the sole keyboard detach, mirroring the TUI's tea.KeyCtrlCloseBracket.
  assert.deepEqual(decideKey("]", t, { ctrl: true }), { kind: "toRail" }, "ctrl+] detaches back to the rail");
  // A BARE "]" still forwards — the agent needs it; only the ctrl chord detaches.
  assert.deepEqual(decideKey("]", t), { kind: "none" }, "a bare ] reaches the agent");
  // AltGr guard (#2517 review P2): on Windows AltGr is delivered as ctrl+alt, and "]"
  // is an AltGr key on many EU layouts (German AltGr+9, Spanish, French, …). An
  // AltGr-typed "]" must FORWARD to the agent, never be mistaken for the detach chord.
  assert.deepEqual(
    decideKey("]", t, { ctrl: true, alt: true }),
    { kind: "none" },
    "ctrl+alt (AltGr on Windows) ] forwards to the agent, it is not the detach chord",
  );
  assert.deepEqual(
    decideKey("]", t, { ctrl: true, altGraph: true }),
    { kind: "none" },
    "an AltGraph-signalled ] (Chromium/Linux) forwards too",
  );
});

test("rail mode: ctrl+] is inert, never a view cycle (#2517 review P3)", () => {
  // After detaching with ctrl+], a habitual second press in rail mode must NOT fall
  // through to the [ / ] view cycle and lose the rail. A bare ] still cycles.
  assert.deepEqual(decideKey("]", ctx(), { ctrl: true }), { kind: "none" }, "ctrl+] in rail is inert");
  assert.deepEqual(decideKey("]", ctx()), { kind: "switchView", view: "tasks" }, "a bare ] still cycles the view");
});

test("modal mode: the modal owns the keyboard — only Escape (to cancel) is ours", () => {
  const m = ctx({ modalOpen: true });
  assert.deepEqual(decideKey("Escape", m), { kind: "closeModal" });
  assert.deepEqual(decideKey("j", m), { kind: "none" }, "j types into the form, not the rail");
  assert.deepEqual(decideKey("Enter", m), { kind: "none" }, "Enter is the form's own submit");
});

test("modal precedence: a modal over a focused terminal still routes Escape to the modal", () => {
  const both = ctx({ modalOpen: true, focus: "terminal" });
  assert.deepEqual(decideKey("Escape", both), { kind: "closeModal" }, "modal wins over terminal");
});

test("nav mode: 1-9 switch to an existing tab of the selected session", () => {
  const three = ctx({ tabCount: 3, activeTab: 0 });
  assert.deepEqual(decideKey("2", three), { kind: "switchTab", index: 1 });
  assert.deepEqual(decideKey("3", three), { kind: "switchTab", index: 2 });
  // A digit past the last tab is a no-op (passes through).
  assert.deepEqual(decideKey("4", three), { kind: "none" }, "no 4th tab to switch to");
  // The already-active tab is a no-op (no needless terminal rebuild).
  assert.deepEqual(decideKey("1", three), { kind: "none" }, "already on tab 1");
  // With no selection there is nothing to switch.
  assert.deepEqual(decideKey("2", ctx({ selectedId: null, tabCount: 3 })), { kind: "none" });
});

test("nav mode: t creates a tab; w closes the active non-agent tab", () => {
  // t opens a terminal, mirroring TUI `t` → AddShellTab; T opens VS Code.
  assert.deepEqual(decideKey("t", ctx()), { kind: "newTab", tabKind: "shell" });
  assert.deepEqual(decideKey("T", ctx()), { kind: "newTab", tabKind: "vscode" });
  // Caps Lock flips the reported case; Shift, not case, picks the kind.
  assert.deepEqual(decideKey("T", ctx(), { shift: false }), { kind: "newTab", tabKind: "shell" });
  assert.deepEqual(decideKey("t", ctx(), { shift: true }), { kind: "newTab", tabKind: "vscode" });
  // Ctrl/Cmd+Shift+T stays the browser's reopen-closed-tab.
  assert.deepEqual(decideKey("T", ctx(), { shift: true, ctrl: true }), { kind: "none" });
  assert.deepEqual(decideKey("T", ctx(), { shift: true, meta: true }), { kind: "none" });
  // Shift+Alt+T focuses Chrome's toolbar on Windows and Linux.
  assert.deepEqual(decideKey("T", ctx(), { shift: true, alt: true }), { kind: "none" });
  // w on the agent tab (index 0) is refused — kill the session instead.
  assert.deepEqual(decideKey("w", ctx({ activeTab: 0 })), { kind: "none" }, "agent tab is unclosable");
  // w on a non-agent tab closes it.
  assert.deepEqual(decideKey("w", ctx({ tabCount: 2, activeTab: 1 })), { kind: "closeTab" });
});

test("split panes: Alt+j/k cycle pane focus, Alt+w closes the focused pane", () => {
  // The Alt chord fires in BOTH modes — a split is only meaningful while attached, and
  // a bare j/k/w must still reach the agent in terminal mode.
  assert.deepEqual(decideKey("j", ctx(), { alt: true }), { kind: "cyclePane", delta: 1 });
  assert.deepEqual(decideKey("k", ctx(), { alt: true }), { kind: "cyclePane", delta: -1 });
  assert.deepEqual(decideKey("w", ctx(), { alt: true }), { kind: "closePane" });
  assert.deepEqual(
    decideKey("j", ctx({ focus: "terminal" }), { alt: true }),
    { kind: "cyclePane", delta: 1 },
    "the Alt chord works while attached, unlike a bare j",
  );
});

test("split panes: the Alt chord needs a selection in the sessions view, and yields to a modal", () => {
  // No selection → nothing to split.
  assert.deepEqual(decideKey("j", ctx({ selectedId: null }), { alt: true }), { kind: "none" });
  // Another view has no panes.
  assert.deepEqual(decideKey("j", ctx({ view: "tasks" }), { alt: true }), { kind: "none" });
  // A modal still owns the keyboard.
  assert.deepEqual(decideKey("w", ctx({ modalOpen: true }), { alt: true }), { kind: "none" });
  // Without Alt these stay their normal rail actions (no accidental pane ops).
  assert.deepEqual(decideKey("j", ctx()), { kind: "select", id: "c" });
});

test("nav mode: a session that can create nothing can still CLOSE what it has (#3060)", () => {
  // Creating and closing are different daemon rules and are now different gates.
  // CreateTab consults Capabilities.RefuseTabKind; CloseTab consults nothing but
  // "is this the agent tab". Tying the × to the create rule stranded agent-created
  // web tabs in an off-box session's bar with no way to remove them.
  const remote = ctx({ newTabKinds: [], tabClosable: true, tabCount: 2, activeTab: 0 });
  assert.deepEqual(decideKey("t", remote), { kind: "none" }, "no kind is creatable here, so no new tab");
  assert.deepEqual(
    decideKey("w", ctx({ newTabKinds: [], tabClosable: true, tabCount: 2, activeTab: 1 })),
    { kind: "closeTab" },
    "but an existing tab is closable — the daemon's CloseTab has no backend gate",
  );
  // The agent tab is still never closable, whatever the session.
  assert.deepEqual(decideKey("w", ctx({ newTabKinds: [], tabClosable: true, tabCount: 2, activeTab: 0 })), {
    kind: "none",
  });
  // And an archived session refuses closes at the daemon, so the key stays inert.
  assert.deepEqual(
    decideKey("w", ctx({ newTabKinds: [], tabClosable: false, tabCount: 2, activeTab: 1 })),
    { kind: "none" },
    "archived: the daemon refuses CloseTab, so the affordance must not be offered",
  );
  // Switching among the fixed tabs of a remote session is still fine.
  assert.deepEqual(decideKey("2", remote), { kind: "switchTab", index: 1 });
});

test("terminal mode: tab keys reach the agent, not the tab bar", () => {
  const t = ctx({ focus: "terminal", tabCount: 3, activeTab: 0 });
  assert.deepEqual(decideKey("2", t), { kind: "none" }, "a digit reaches the shell, not the tab bar");
  assert.deepEqual(decideKey("t", t), { kind: "none" }, "t reaches the agent");
  assert.deepEqual(decideKey("w", ctx({ focus: "terminal", tabCount: 2, activeTab: 1 })), { kind: "none" });
});

// --- view switching (redesign PR2: sessions ⇄ tasks; Projects folded away) --

test("cycleView: ] advances and [ reverses, wrapping the sessions/tasks/config cycle", () => {
  assert.equal(cycleView("sessions", 1), "tasks");
  assert.equal(cycleView("tasks", 1), "config");
  assert.equal(cycleView("config", 1), "sessions", "] past the last view wraps to the first");
  assert.equal(cycleView("sessions", -1), "config", "[ before the first view wraps to the last");
  assert.equal(cycleView("config", -1), "tasks");
  assert.equal(cycleView("tasks", -1), "sessions");
});

test("view switch: ] / [ cycle the top-level view in rail mode of any view", () => {
  assert.deepEqual(decideKey("]", ctx({ view: "sessions" })), { kind: "switchView", view: "tasks" });
  assert.deepEqual(decideKey("[", ctx({ view: "sessions" })), { kind: "switchView", view: "config" });
  assert.deepEqual(decideKey("]", ctx({ view: "tasks" })), { kind: "switchView", view: "config" });
  assert.deepEqual(decideKey("[", ctx({ view: "tasks" })), { kind: "switchView", view: "sessions" });
  assert.deepEqual(decideKey("]", ctx({ view: "config" })), { kind: "switchView", view: "sessions" });
  assert.deepEqual(decideKey("[", ctx({ view: "config" })), { kind: "switchView", view: "tasks" });
});

test("view switch: a focused terminal / an open modal own the keyboard — [ and ] fall through", () => {
  // Terminal mode forwards everything but the ctrl+] detach to the agent, so a bare
  // [ / ] reach the shell (a shell needs brackets) rather than switching views.
  assert.deepEqual(decideKey("]", ctx({ focus: "terminal" })), { kind: "none" });
  assert.deepEqual(decideKey("[", ctx({ focus: "terminal" })), { kind: "none" });
  // A modal owns the keyboard: brackets type into the form, they don't switch views.
  assert.deepEqual(decideKey("]", ctx({ modalOpen: true })), { kind: "none" });
});

test("non-sessions views: the session keys pass through, only view switching is ours", () => {
  // The tasks view is a mouse/button-driven list surface: j/k/Enter and the tab keys
  // are NOT ours (they'd have no terminal to act on), but ] / [ still switch views.
  const tasksView = ctx({ view: "tasks", tabCount: 3, activeTab: 0 });
  assert.deepEqual(decideKey("j", tasksView), { kind: "none" }, "j is not a tasks-view key");
  assert.deepEqual(decideKey("Enter", tasksView), { kind: "none" }, "Enter attaches only in the sessions view");
  assert.deepEqual(decideKey("t", tasksView), { kind: "none" }, "no tab management outside the sessions view");
  assert.deepEqual(decideKey("2", tasksView), { kind: "none" });
  assert.deepEqual(decideKey("]", tasksView), { kind: "switchView", view: "config" });
  assert.deepEqual(decideKey("[", tasksView), { kind: "switchView", view: "sessions" });

  // The config view is the same kind of surface: a mouse/keyboard form, not a
  // terminal. Its own text fields are real DOM inputs, so the shell's key model
  // does not need to reserve anything for them here.
  const configView = ctx({ view: "config", tabCount: 3, activeTab: 0 });
  assert.deepEqual(decideKey("j", configView), { kind: "none" }, "j is not a config-view key");
  assert.deepEqual(decideKey("Enter", configView), { kind: "none" }, "Enter attaches only in the sessions view");
  assert.deepEqual(decideKey("t", configView), { kind: "none" }, "no tab management outside the sessions view");
  assert.deepEqual(decideKey("]", configView), { kind: "switchView", view: "sessions" });
});

test("t opens a terminal tab and T a VS Code tab, each only when offered", () => {
  const vscodeOnly = ctx({ newTabKinds: ["vscode"] });
  assert.deepEqual(decideKey("t", vscodeOnly), { kind: "none" }, "t must not fire when no terminal is offered");
  assert.deepEqual(decideKey("T", vscodeOnly), { kind: "newTab", tabKind: "vscode" });

  const shellOnly = ctx({ newTabKinds: ["shell"] });
  assert.deepEqual(decideKey("t", shellOnly), { kind: "newTab", tabKind: "shell" });
  assert.deepEqual(decideKey("T", shellOnly), { kind: "none" }, "T must not fire when VS Code is not offered");
});

// --- the `?` keys overlay (#8270) -------------------------------------------

test("nav mode: ? opens the keys overlay, in every view's rail mode", () => {
  assert.deepEqual(decideKey("?", ctx()), { kind: "openKeys" });
  // The overlay documents keys for every surface, so `?` works from the tasks
  // and config rails too — like the [ / ] view cycle, not the sessions keys.
  assert.deepEqual(decideKey("?", ctx({ view: "tasks" })), { kind: "openKeys" });
  assert.deepEqual(decideKey("?", ctx({ view: "config" })), { kind: "openKeys" });
  assert.deepEqual(decideKey("?", ctx({ selectedId: null })), { kind: "openKeys" }, "no selection still opens it");
});

test("terminal mode: ? reaches the agent — the overlay never steals a typed character", () => {
  // The whole point of the nav-only gate: a focused terminal owns the keyboard,
  // and a `?` is a real character shells and agents need.
  assert.deepEqual(decideKey("?", ctx({ focus: "terminal" })), { kind: "none" });
});

test("modal mode: ? types into the form — the open modal owns the keyboard", () => {
  assert.deepEqual(decideKey("?", ctx({ modalOpen: true })), { kind: "none" });
  // While the overlay itself is the open modal, Escape still closes it — the
  // `?` toggle-off is the overlay's own keydown listener, not a binding.
  assert.deepEqual(decideKey("Escape", ctx({ modalOpen: true })), { kind: "closeModal" });
});

test("the binding table is decideKey's whole model: every listed chord fires somewhere", () => {
  // KEY_BINDINGS is the single source BOTH decideKey and the `?` overlay read.
  // A chord no context could fire would be dead legend — probe each one in
  // every mode it could plausibly live in and demand a real action once.
  const contexts: NavContext[] = [
    ctx({ tabCount: 9, activeTab: 9 }), // rail · sessions · selected · tabs galore
    ctx({ selectedId: null }), // rail · nothing selected
    ctx({ view: "tasks" }), // rail · another view
    ctx({ focus: "terminal" }), // attached
    ctx({ modalOpen: true }), // a modal owns the keyboard
  ];
  for (const binding of KEY_BINDINGS) {
    for (const chord of binding.chords) {
      const fired = contexts.some((c) => decideKey(chord.key, c, chord.mods ?? {}).kind !== "none");
      assert.ok(fired, `chord ${chord.mods?.alt ? "Alt+" : ""}${chord.mods?.ctrl ? "ctrl+" : ""}${chord.key} ("${binding.description}") resolves to none in every context — a dead row in the table`);
    }
  }
});

test("→ and ← fold and unfold the selected rail row (#8899), and stay the agent's when attached", () => {
  assert.deepEqual(decideKey("ArrowRight", ctx()), { kind: "fold", open: true });
  assert.deepEqual(decideKey("ArrowLeft", ctx()), { kind: "fold", open: false });
  assert.deepEqual(decideKey("ArrowLeft", ctx({ selectedId: null })), { kind: "none" });
  assert.deepEqual(decideKey("ArrowRight", ctx({ focus: "terminal" })), { kind: "none" });
  assert.deepEqual(decideKey("ArrowRight", ctx({ modalOpen: true })), { kind: "none" });
  assert.deepEqual(decideKey("ArrowRight", ctx({ view: "tasks" })), { kind: "none" });
});
