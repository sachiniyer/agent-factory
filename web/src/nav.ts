// The keyboard/focus state machine for the web client (#1693). It mirrors the
// TUI's explicit nav-vs-attach modes so j/k ALWAYS navigate the rail — instead of
// the pre-#1693 behavior, which inferred "who owns the keyboard" purely from DOM
// focus and so silently handed j/k to the agent the moment a terminal was clicked,
// with no keyboard way back to the rail.
//
// The model is two keyboard modes plus the modal overlay:
//   - "rail" (the default): j/k / arrows move the selection; Enter attaches the
//     selected session and hands the keyboard to its terminal.
//   - "terminal": keys flow to the agent — Escape included, since it is the agents'
//     interrupt key (#2517). ctrl+] is the ONE keyboard hatch back to rail navigation
//     (blur the terminal), matching the TUI's tea.KeyCtrlCloseBracket detach.
//   - a modal, when open, owns the keyboard: only Escape (to cancel) is meaningful.
//
// This is kept pure — a (key, context) → action decision with no DOM and no I/O —
// so the exact transitions are unit-tested (nav.test.ts) independently of the
// event wiring in index.ts, exactly as the session-list reducer (sessions.ts) is.

/** Which pane owns the keyboard. The rail is the default; the terminal takes over
 *  on attach (Enter / click) and hands back on ctrl+] (or any non-keyboard exit —
 *  clicking the rail, the mobile drawer). Escape is NOT a detach: it forwards to the
 *  agent as its interrupt (#2517). */
export type KeyboardFocus = "rail" | "terminal";

/** The app's top-level view: the live sessions rail+terminal, or the tasks
 *  (scheduled automations) pane. Both are SCOPED to the selected project (redesign
 *  PR2): the old top-level Projects view is gone — its project list folded into the
 *  top-right project switcher (the switcher is how you change project now). It is a
 *  HIGHER-level switch than keyboard focus — it selects which surface the body shows
 *  — so it composes with the nav-vs-terminal model rather than replacing it. */
export type View = "sessions" | "tasks" | "config";

/** The view cycle order for the [ / ] view-switch keys, left-to-right the same as
 *  the appbar's view tabs. */
export const VIEWS: readonly View[] = ["sessions", "tasks", "config"];

/** The view `delta` steps from `current`, wrapping around the cycle (so ] past the
 *  last view returns to the first, and [ before the first wraps to the last). */
export function cycleView(current: View, delta: 1 | -1): View {
  const i = VIEWS.indexOf(current);
  const n = VIEWS.length;
  return VIEWS[(i + delta + n) % n];
}

/** The state the key decision reads: the current mode, whether a modal is up, the
 *  rail order + selection needed to compute the next selected row, and the selected
 *  session's tab shape for the nav-mode tab keys (#1592 Phase 5 PR7). */
export interface NavContext {
  focus: KeyboardFocus;
  modalOpen: boolean;
  /** The current top-level view. The rail-mode session keys (Enter/attach, j/k,
   *  1-9/t/w) apply only in the "sessions" view — the tasks view is a mouse/button-
   *  driven list surface — while the [ / ] view-switch keys apply in EVERY view's
   *  rail mode. */
  view: View;
  /** The rail's session ids in DISPLAY order (the same order the DOM shows). */
  orderedIds: string[];
  selectedId: string | null;
  /** The selected session's tab count (≥1: at least the agent tab). Bounds the
   *  1-9 tab-switch keys so a digit past the last tab is a no-op. */
  tabCount: number;
  /** The selected session's active tab index (0 = agent). `w` refuses to close
   *  tab 0, and the 1-9 keys no-op on the already-active tab. */
  activeTab: number;
  /** The tab kinds this session may gain right now — the daemon's per-kind
   *  answer, not a backend-type guess (#3060). Gates `t` (terminal) and `T` (VS Code). */
  newTabKinds: readonly string[];
  /** Whether the SELECTED tab can be closed. Deliberately separate from
   *  newTabKinds: CloseTab has no backend gate at all (it refuses only the agent
   *  tab), so a web tab that already exists on an off-box session is closable even
   *  though that session may create nothing new. Tying the × to the create rule
   *  stranded exactly those tabs — visible in the bar with no way to remove them
   *  from the UI (#3060). */
  tabClosable: boolean;
}

/** What a keydown resolves to. Anything other than "none" is a handled key the
 *  caller should preventDefault (and stop from reaching the agent/form). */
export type NavAction =
  | { kind: "none" }
  | { kind: "closeModal" }
  | { kind: "openKeys" }
  | { kind: "select"; id: string }
  | { kind: "fold"; open: boolean }
  | { kind: "attach" }
  | { kind: "toRail" }
  | { kind: "switchTab"; index: number }
  | { kind: "newTab"; tabKind: "shell" | "vscode" }
  | { kind: "closeTab" }
  | { kind: "switchView"; view: View }
  | { kind: "cyclePane"; delta: 1 | -1 }
  | { kind: "closePane" };

/** Modifier flags the keybinds read. Alt gates the split-pane chords; Ctrl gates
 *  the ctrl+] detach. altGraph is `getModifierState("AltGraph")`: it excludes an
 *  AltGr-produced "]" (an AltGr key on many EU layouts) from the detach chord, since
 *  Chromium on Linux signals AltGr this way rather than via ctrlKey. Ctrl, Meta and Alt
 *  keep t/T off browser chords; Shift only picks the t/T tab kind. */
export interface KeyMods {
  alt?: boolean;
  ctrl?: boolean;
  altGraph?: boolean;
  /** Picks the t/T tab kind; Caps Lock flips the key's case but not this. */
  shift?: boolean;
  /** Only keeps t/T off browser chords such as Cmd+Shift+T. */
  meta?: boolean;
}

/** The next selected id after moving `delta` rows, clamped to the ends. From no
 *  selection, a downward move lands on the first row and an upward move on the last
 *  — matching the pre-#1693 rail nav (index.ts) this replaces. */
export function nextSelection(orderedIds: string[], selectedId: string | null, delta: 1 | -1): string | null {
  if (orderedIds.length === 0) {
    return null;
  }
  const cur = selectedId ? orderedIds.indexOf(selectedId) : -1;
  let next: number;
  if (cur === -1) {
    next = delta > 0 ? 0 : orderedIds.length - 1;
  } else {
    next = Math.min(Math.max(cur + delta, 0), orderedIds.length - 1);
  }
  return orderedIds[next] ?? null;
}

/** The overlay's binding groups, in the order the `?` keys overlay shows them.
 *  `id` is what each KeyBinding files under; `title` is the section heading. */
export type KeyGroup = "navigation" | "attach" | "tabs" | "panes";

export const KEY_GROUPS: readonly { id: KeyGroup; title: string }[] = [
  { id: "navigation", title: "Navigation" },
  { id: "attach", title: "Attach and detach" },
  { id: "tabs", title: "Tabs" },
  { id: "panes", title: "Panes" },
];

/** One chord of a binding: a KeyboardEvent.key plus the modifier state it needs.
 *  `mods` lists only the flags the chord CONSTRAINS — each must equal the named
 *  state; an unlisted flag is unconstrained (so `{ key: "t", mods: { ctrl:
 *  false } }` matches t and Shift+t, never Ctrl+t). `label` is what the overlay
 *  renders inside its kbd; without it the key itself is rendered. */
export interface KeyChord {
  key: string;
  mods?: KeyMods;
  label?: string;
}

/** One row of the keyboard model: the chords that fire it, the context it fires
 *  in (`when`), the action it resolves to, and the group + description the `?`
 *  keys overlay renders it under. This is the SINGLE table both surfaces read
 *  (#8270): decideKey dispatches on it — first matching row wins, so row order
 *  IS precedence — and keys_overlay.ts renders it, so the legend cannot drift
 *  from the real dispatch the way a hand-written copy could (the same role
 *  keys/keys.go's specs table plays for the TUI). */
export interface KeyBinding {
  group: KeyGroup;
  chords: KeyChord[];
  /** Kbd labels the overlay renders INSTEAD of one kbd per chord — for a row
   *  like 1–9, whose nine chords read better as a single range. */
  display?: string[];
  description: string;
  when(ctx: NavContext): boolean;
  action(chord: KeyChord, ctx: NavContext, mods: KeyMods): NavAction;
}

// The `when` helpers spell the mode gates a binding lives under. An open modal
// owns the keyboard: every row but Escape's starts `!ctx.modalOpen`, so a
// keystroke with a modal up reaches no row but hers — the same short-circuit
// the pre-table decideKey had as its first branch.
const anyFocus = (ctx: NavContext): boolean => !ctx.modalOpen;
const onRail = (ctx: NavContext): boolean => !ctx.modalOpen && ctx.focus === "rail";
const onRailSessions = (ctx: NavContext): boolean => onRail(ctx) && ctx.view === "sessions";
const onRailSessionsSelected = (ctx: NavContext): boolean => onRailSessions(ctx) && ctx.selectedId !== null;

/** The canonical binding table, in decideKey's precedence order — which also
 *  fixes each group's display order in the overlay. Two orderings are
 *  load-bearing: the Alt pane chords precede the bare j/k/w rows (an Alt+j must
 *  resolve to the pane cycle, never a rail move), and the ctrl+] detach chord
 *  precedes the bare ] view cycle (the chord must never switch a view). */
export const KEY_BINDINGS: readonly KeyBinding[] = [
  // Split-pane keys (feat: drag-and-drop split tabs): an Alt chord over the
  // j/k/w movement vocabulary so they read as "same motion, on PANES not the
  // rail". They fire in EITHER focus mode — a split is only meaningful while
  // attached, and in terminal mode a bare j/k/w must still reach the agent; the
  // Alt guard is what keeps them from leaking there. They are consumed even
  // with no selection / outside the sessions view: a pane action with no panes
  // is a no-op, never a rail navigation.
  {
    group: "panes",
    chords: [
      { key: "j", mods: { alt: true }, label: "Alt+j" },
      { key: "k", mods: { alt: true }, label: "Alt+k" },
    ],
    description: "Cycle pane focus",
    when: anyFocus,
    action: (chord, ctx) =>
      ctx.view === "sessions" && ctx.selectedId
        ? { kind: "cyclePane", delta: chord.key === "j" ? 1 : -1 }
        : { kind: "none" },
  },
  {
    group: "panes",
    chords: [{ key: "w", mods: { alt: true }, label: "Alt+w" }],
    description: "Close the focused pane",
    when: anyFocus,
    action: (_chord, ctx) =>
      ctx.view === "sessions" && ctx.selectedId ? { kind: "closePane" } : { kind: "none" },
  },
  // ctrl+] is the terminal-detach chord (#2517), mirroring the TUI's
  // tea.KeyCtrlCloseBracket (app/interactive.go). It is guarded against
  // Alt/AltGr: on Windows AltGr arrives as ctrl+alt, and "]" is an AltGr key on
  // many EU layouts (German AltGr+9, Spanish, French, Italian, …), so a "]"
  // typed via AltGr must NOT be read as the chord — it has to reach the agent.
  // Both altKey and the AltGraph modifier are excluded (Chromium on Linux
  // signals AltGr through the latter, not ctrlKey), matching clipboard.ts's
  // Ctrl-chord guard. Ordered before the bare ] view cycle so a habitual repeat
  // after detaching is inert, not a view switch; its toRail is a no-op when
  // already on the rail.
  {
    group: "attach",
    chords: [{ key: "]", mods: { ctrl: true, alt: false, altGraph: false }, label: "Ctrl+]" }],
    description: "Detach the terminal and return to the rail",
    when: anyFocus,
    action: (_chord, ctx) => (ctx.focus === "terminal" ? { kind: "toRail" } : { kind: "none" }),
  },
  // Rail navigation (the default): j/k and the arrows move the selection. These
  // are the SESSIONS view's model, like the tab keys below — the tasks view is
  // a mouse/button-driven list surface, so they pass through there.
  {
    group: "navigation",
    chords: [
      { key: "j" },
      { key: "k" },
      { key: "ArrowDown", label: "↓" },
      { key: "ArrowUp", label: "↑" },
    ],
    description: "Move the rail selection",
    when: onRailSessions,
    action: (chord, ctx) => {
      const next = nextSelection(
        ctx.orderedIds,
        ctx.selectedId,
        chord.key === "j" || chord.key === "ArrowDown" ? 1 : -1,
      );
      return next ? { kind: "select", id: next } : { kind: "none" };
    },
  },
  // The rail is a tree (#8899): → shows the rows under the selected row, ← folds
  // them. A row with nothing below ignores both.
  {
    group: "navigation",
    chords: [
      { key: "ArrowRight", label: "→" },
      { key: "ArrowLeft", label: "←" },
    ],
    description: "Show or fold the sessions under the selected one",
    when: onRailSessionsSelected,
    action: (chord) => ({ kind: "fold", open: chord.key === "ArrowRight" }),
  },
  // View switching: [ / ] cycle the top-level view. Rail-mode ONLY — a modal
  // owns the keyboard (every other row's when starts there) and a focused
  // terminal forwards them to the agent — shared across every view, unlike the
  // session keys above and below.
  {
    group: "navigation",
    chords: [{ key: "[" }, { key: "]" }],
    description: "Cycle the Sessions · Tasks · Config views",
    when: onRail,
    action: (chord, ctx) => ({ kind: "switchView", view: cycleView(ctx.view, chord.key === "]" ? 1 : -1) }),
  },
  // `?` opens the keys overlay (#8270) — the web's analogue of the TUI's `?`
  // help (KeyHelp). Rail mode only: a focused terminal must receive a typed `?`
  // for the agent (shells need it), and a modal owns the keyboard.
  {
    group: "navigation",
    chords: [{ key: "?" }],
    description: "Show or close these keys",
    when: onRail,
    action: () => ({ kind: "openKeys" }),
  },
  // Escape closes an open modal — the modal owns the keyboard while open, so it
  // is the one row gated ON a modal rather than around it. In rail mode with
  // nothing open Escape is a pass-through; attached, it is the agents'
  // INTERRUPT key (#2517) and forwards like every other key.
  {
    group: "navigation",
    chords: [{ key: "Escape" }],
    description: "Close a modal or menu",
    when: (ctx) => ctx.modalOpen,
    action: () => ({ kind: "closeModal" }),
  },
  // Enter attaches the current selection to the terminal and hands it the
  // keyboard.
  {
    group: "attach",
    chords: [{ key: "Enter" }],
    description: "Attach the selected session",
    when: onRailSessions,
    action: (_chord, ctx) => (ctx.selectedId ? { kind: "attach" } : { kind: "none" }),
  },
  // Tab management, mirroring the TUI's nav-mode tab keys (#930 t/w/1-9). Rail
  // mode + a selected session only: in terminal mode these reach the agent (a
  // shell needs t/w/digits), exactly like the TUI forwards everything while
  // interactive.
  {
    group: "tabs",
    chords: ["1", "2", "3", "4", "5", "6", "7", "8", "9"].map((key) => ({ key })),
    display: ["1–9"],
    description: "Select a tab",
    when: onRailSessionsSelected,
    // A digit past the last tab or onto the already-active tab is a no-op.
    action: (chord, ctx) => {
      const index = Number(chord.key) - 1;
      return index < ctx.tabCount && index !== ctx.activeTab ? { kind: "switchTab", index } : { kind: "none" };
    },
  },
  // t opens a terminal tab, T a VS Code tab; creation uses the daemon's
  // per-kind verdict. The mod guards keep browser chords: Ctrl/Cmd+Shift+T
  // reopens a closed tab; Shift+Alt+T focuses Chrome's toolbar.
  {
    group: "tabs",
    chords: [
      { key: "t", mods: { ctrl: false, meta: false, alt: false } },
      { key: "T", mods: { ctrl: false, meta: false, alt: false } },
    ],
    description: "New terminal tab · new VS Code tab",
    when: onRailSessionsSelected,
    // Caps Lock flips the reported case; Shift, not case, picks the kind.
    action: (chord, ctx, mods) => {
      const tabKind = (mods.shift ?? chord.key === "T") ? "vscode" : "shell";
      return ctx.newTabKinds.includes(tabKind) ? { kind: "newTab", tabKind } : { kind: "none" };
    },
  },
  // w closes the active non-agent tab — never the agent tab, and only when the
  // daemon's CloseTab allows it (a live, unarchived session).
  {
    group: "tabs",
    chords: [{ key: "w" }],
    description: "Close the active tab",
    when: onRailSessionsSelected,
    action: (_chord, ctx) => (ctx.tabClosable && ctx.activeTab > 0 ? { kind: "closeTab" } : { kind: "none" }),
  },
];

/** Whether one chord matches a keydown: the key itself plus every modifier the
 *  chord lists, where a listed `false` requires the flag unheld. Unlisted
 *  flags are unconstrained. */
function chordMatches(chord: KeyChord, key: string, mods: KeyMods): boolean {
  if (chord.key !== key) {
    return false;
  }
  const need = chord.mods;
  if (!need) {
    return true;
  }
  return (
    (need.alt === undefined || (mods.alt === true) === need.alt) &&
    (need.ctrl === undefined || (mods.ctrl === true) === need.ctrl) &&
    (need.altGraph === undefined || (mods.altGraph === true) === need.altGraph) &&
    (need.shift === undefined || (mods.shift === true) === need.shift) &&
    (need.meta === undefined || (mods.meta === true) === need.meta)
  );
}

/** Resolves one keydown against the current mode. Pure: it never touches the DOM or
 *  the store — the caller (index.ts onKeydown) performs the effect for the returned
 *  action. Precedence is modal → terminal → rail, so an open modal and a focused
 *  terminal never leak keys to the rail: it walks KEY_BINDINGS — the same table the
 *  `?` overlay renders (#8270) — and the FIRST row whose context gate and chord both
 *  match wins. A matched row returning "none" is still consumed at its place in the
 *  order (ctrl+] on the rail is inert, never a view cycle); an unmatched key falls
 *  through to "none", which forwards to the agent or the focused form. */
export function decideKey(key: string, ctx: NavContext, mods: KeyMods = {}): NavAction {
  for (const binding of KEY_BINDINGS) {
    if (!binding.when(ctx)) {
      continue;
    }
    const chord = binding.chords.find((c) => chordMatches(c, key, mods));
    if (chord) {
      return binding.action(chord, ctx, mods);
    }
  }
  return { kind: "none" };
}
