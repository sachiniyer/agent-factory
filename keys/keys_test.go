package keys

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// resetAfter restores the default maps when the test finishes, since
// ApplyOverrides mutates package globals.
func resetAfter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
}

// TestDefaultMapsMatchApprovedKeymap pins the generated defaults to the
// approved ergonomic keymap (#1027). Old defaults are intentionally absent;
// users who want them can restore them through [keys].
func TestDefaultMapsMatchApprovedKeymap(t *testing.T) {
	defaultStrings := map[string]KeyName{
		"up":     KeyUp,
		"k":      KeyUp,
		"down":   KeyDown,
		"j":      KeyDown,
		"ctrl+u": KeyShiftUp,
		"ctrl+d": KeyShiftDown,
		"enter":  KeyEnter,
		"o":      KeyAttach,
		"n":      KeyNew,
		"D":      KeyKill,
		"a":      KeyArchive,
		"r":      KeyRestore,
		"c":      KeyLimitRetry,
		"F":      KeyHandoff,
		// !: the TUI's attention-dismiss verb (#8449 TP-1) — the glyph itself is
		// the mark the row paints while the request stands.
		"!":         KeyDismissAttention,
		"z":         KeyFold,
		"M":         KeyMoveUnder,
		"q":         KeyQuit,
		"E":         KeyErrorDetails,
		"tab":       KeyTab,
		"shift+tab": KeyShiftTab,
		"t":         KeyNewTab,
		"w":         KeyCloseTab,
		// #3021: the unbounded jump-to-tab prompt. The digits reach the first nine
		// tabs and nothing caps tab creation, so past nine the fastest path to a tab
		// vanished — which is why the bar read as a nine-tab limit.
		"g": KeyJumpTabPrompt,
		// R: the TUI's tab-rename verb — the #1904/#1813 capability the web and
		// CLI already expose. Capital like the other mutating verbs (D, S, F).
		"R":      KeyRenameTab,
		"<":      KeyMoveTabLeft,
		">":      KeyMoveTabRight,
		"?":      KeyHelp,
		"s":      KeyOpenPane,
		"S":      KeySplitPane,
		"x":      KeyHidePane,
		"m":      KeyTaskList,
		"/":      KeySearch,
		"f":      KeyFilterRail,
		"i":      KeyAnswerQuestion,
		"I":      KeyAnsweredQuestions,
		"p":      KeyProposal,
		"e":      KeyHooks,
		"C":      KeyConfigAgent,
		",":      KeyConfigEditor,
		"ctrl+p": KeySwitchProject,
		"h":      KeyLeft,
		"left":   KeyLeft,
		"l":      KeyRight,
		"right":  KeyRight,
		"]":      KeyNextSection,
		"[":      KeyPrevSection,
	}
	if len(GlobalKeyStringsMap) != len(defaultStrings) {
		t.Fatalf("GlobalKeyStringsMap has %d entries, want %d", len(GlobalKeyStringsMap), len(defaultStrings))
	}
	for k, want := range defaultStrings {
		if got, ok := GlobalKeyStringsMap[k]; !ok || got != want {
			t.Fatalf("GlobalKeyStringsMap[%q] = %v (present=%v), want %v", k, got, ok, want)
		}
	}

	helpChecks := map[KeyName]string{
		KeyUp:                "↑/k",
		KeyDown:              "↓/j",
		KeyShiftUp:           "ctrl+u",
		KeyShiftDown:         "ctrl+d",
		KeyArchive:           "a",
		KeyRestore:           "r",
		KeyTaskList:          "m",
		KeyHooks:             "e",
		KeyEnter:             "↵",
		KeyManageAutomations: "↵",
		// "1-9/g": the digits AND the unbounded prompt, same chip width (#3021).
		KeyJumpTab:         "1-9/g",
		KeyJumpTabPrompt:   "g",
		KeySubmitName:      "enter",
		KeyChangeProgram:   "tab",
		KeyCancelName:      "esc",
		KeyExitInteractive: "ctrl+]",
		KeyLeft:            "h/←",
		KeyRight:           "l/→",
		KeyPanePrev:        "←",
		KeyPaneNext:        "→",
		KeyQuit:            "q",
		KeyErrorDetails:    "E",
		KeySwitchProject:   "ctrl+p",
	}
	for name, want := range helpChecks {
		if got := GlobalKeyBindings[name].Help().Key; got != want {
			t.Fatalf("help label for %v = %q, want %q", name, got, want)
		}
	}
	if len(GlobalKeyBindings) != len(specs) {
		t.Fatalf("GlobalKeyBindings has %d entries, want one per spec (%d)", len(GlobalKeyBindings), len(specs))
	}
}

func TestOldErgonomicReplacementsAreNotBoundByDefault(t *testing.T) {
	oldDefaults := map[string]KeyName{
		"A":          KeyArchive,
		"H":          KeyHooks,
		"shift+up":   KeyShiftUp,
		"shift+down": KeyShiftDown,
	}
	for k, action := range oldDefaults {
		if got, ok := GlobalKeyStringsMap[k]; ok {
			t.Fatalf("old default %q must not be bound by default; got %v, want absent from %v", k, got, action)
		}
	}
	if got := GlobalKeyStringsMap["D"]; got != KeyKill {
		t.Fatalf("kill safety key D must remain bound; got %v", got)
	}
	if _, gotLowerD := GlobalKeyStringsMap["d"]; gotLowerD {
		t.Fatal("lower-case d must not kill sessions by default")
	}
	if _, bound := GlobalKeyStringsMap["N"]; bound {
		t.Fatal("retired new remote shortcut must not have a default binding")
	}
	if got := GlobalKeyStringsMap["S"]; got != KeySplitPane {
		t.Fatalf("S is now the approved split-pane default; got %v", got)
	}
}

func TestOldDefaultsCanBePinnedViaOverrides(t *testing.T) {
	resetAfter(t)
	err := ApplyOverrides(map[string][]string{
		"archive":     {"A"},
		"tasks":       {"S"},
		"split_pane":  {"alt+s"},
		"hooks":       {"H"},
		"scroll_up":   {"shift+up"},
		"scroll_down": {"shift+down"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	pinned := map[string]KeyName{
		"A":          KeyArchive,
		"S":          KeyTaskList,
		"alt+s":      KeySplitPane,
		"H":          KeyHooks,
		"shift+up":   KeyShiftUp,
		"shift+down": KeyShiftDown,
	}
	for k, want := range pinned {
		if got, ok := GlobalKeyStringsMap[k]; !ok || got != want {
			t.Fatalf("pinned old key %q = %v (present=%v), want %v", k, got, ok, want)
		}
	}
	for _, k := range []string{"a", "m", "y", "e", "ctrl+u", "ctrl+d"} {
		if _, still := GlobalKeyStringsMap[k]; still {
			t.Fatalf("override must replace the ergonomic default; %q is still bound", k)
		}
	}
	if got := GlobalKeyBindings[KeyArchive].Help().Key; got != "A" {
		t.Fatalf("pinned archive help label = %q, want A", got)
	}
	if got := GlobalKeyBindings[KeyShiftUp].Help().Key; got != "⇧↑" {
		t.Fatalf("pinned scroll-up help label = %q, want ⇧↑", got)
	}
}

func TestApplyOverridesRebindsDispatchAndHelp(t *testing.T) {
	resetAfter(t)
	err := ApplyOverrides(map[string][]string{
		"quit": {"Q"},
		"up":   {"u", "ctrl+g"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	if got := GlobalKeyStringsMap["Q"]; got != KeyQuit {
		t.Fatalf("Q should dispatch KeyQuit, got %v", got)
	}
	if _, still := GlobalKeyStringsMap["q"]; still {
		t.Fatalf("an override replaces the default binding entirely; q must be unbound")
	}
	if got := GlobalKeyStringsMap["ctrl+g"]; got != KeyUp {
		t.Fatalf("ctrl+g should dispatch KeyUp, got %v", got)
	}
	if _, still := GlobalKeyStringsMap["k"]; still {
		t.Fatalf("k must be unbound after the up override")
	}

	if got := GlobalKeyBindings[KeyQuit].Help().Key; got != "Q" {
		t.Fatalf("help label must reflect the rebind, got %q", got)
	}
	if got := GlobalKeyBindings[KeyUp].Help().Key; got != "u/ctrl+g" {
		t.Fatalf("multi-key help label = %q, want u/ctrl+g", got)
	}
	// Unlisted actions keep their defaults.
	if got := GlobalKeyStringsMap["D"]; got != KeyKill {
		t.Fatalf("unlisted actions must keep defaults; D = %v", got)
	}
}

func TestApplyOverridesNormalizesMultiModifierOverrides(t *testing.T) {
	resetAfter(t)

	runtimeKey := tea.KeyMsg{Type: tea.KeyCtrlShiftUp, Alt: true}.String()
	if runtimeKey != "alt+ctrl+shift+up" {
		t.Fatalf("Bubble Tea changed Ctrl+Alt+Shift+Up spelling to %q", runtimeKey)
	}

	err := ApplyOverrides(map[string][]string{
		"up": {"shift+ctrl+alt+up"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	if got, ok := GlobalKeyStringsMap[runtimeKey]; !ok || got != KeyUp {
		t.Fatalf("%q should dispatch KeyUp, got %v (present=%v)", runtimeKey, got, ok)
	}
	if _, dead := GlobalKeyStringsMap["shift+ctrl+alt+up"]; dead {
		t.Fatalf("non-canonical override spelling must not be stored in the runtime dispatch map")
	}
	if got := GlobalKeyBindings[KeyUp].Help().Key; got != runtimeKey {
		t.Fatalf("help label = %q, want normalized %q", got, runtimeKey)
	}

	infos, err := EffectiveBindings(map[string][]string{
		"up": {"shift+ctrl+up"},
	})
	if err != nil {
		t.Fatalf("EffectiveBindings: %v", err)
	}
	for _, info := range infos {
		if info.Action == "up" {
			if len(info.Keys) != 1 || info.Keys[0] != "ctrl+shift+up" {
				t.Fatalf("EffectiveBindings up keys = %v, want [ctrl+shift+up]", info.Keys)
			}
			return
		}
	}
	t.Fatal("EffectiveBindings omitted the up action")
}

func TestApplyOverridesNormalizesSpaceOverridesToRuntimeKeys(t *testing.T) {
	resetAfter(t)

	spaceKey := tea.KeyMsg{Type: tea.KeySpace}.String()
	ctrlSpaceKey := tea.KeyMsg{Type: tea.KeyCtrlAt}.String()
	if spaceKey != " " {
		t.Fatalf("Bubble Tea changed Space spelling to %q", spaceKey)
	}
	if ctrlSpaceKey != "ctrl+@" {
		t.Fatalf("Bubble Tea changed Ctrl+Space spelling to %q", ctrlSpaceKey)
	}

	err := ApplyOverrides(map[string][]string{
		"quit": {"space"},
		"up":   {"ctrl+space"},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	if got, ok := GlobalKeyStringsMap[spaceKey]; !ok || got != KeyQuit {
		t.Fatalf("%q should dispatch KeyQuit, got %v (present=%v)", spaceKey, got, ok)
	}
	if got, ok := GlobalKeyStringsMap[ctrlSpaceKey]; !ok || got != KeyUp {
		t.Fatalf("%q should dispatch KeyUp, got %v (present=%v)", ctrlSpaceKey, got, ok)
	}
	for _, dead := range []string{"space", "ctrl+space"} {
		if _, ok := GlobalKeyStringsMap[dead]; ok {
			t.Fatalf("non-runtime override spelling %q must not be stored in the dispatch map", dead)
		}
	}
	if got := GlobalKeyBindings[KeyQuit].Help().Key; got != "space" {
		t.Fatalf("space help label = %q, want space", got)
	}
	if got := GlobalKeyBindings[KeyUp].Help().Key; got != "ctrl+space" {
		t.Fatalf("ctrl+space help label = %q, want ctrl+space", got)
	}
}

func TestValidateOverridesErrors(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string][]string
		wantErr   string
	}{
		{"unknown action", map[string][]string{"warp": {"z"}}, "unknown action"},
		{"unknown action with empty key list", map[string][]string{"warp": {}}, "unknown action"},
		{"invalid key string", map[string][]string{"quit": {"space bar"}}, "not a valid key"},
		{"reserved enter", map[string][]string{"quit": {"enter"}}, "reserved"},
		{"reserved tab-jump digit", map[string][]string{"quit": {"3"}}, "reserved"},
		{"reserved interactive exit", map[string][]string{"quit": {"ctrl+]"}}, "reserved"},
		// A user binding vs a DEFAULT is no longer a conflict — the default yields
		// (#1461); those cases are covered by TestUserOverrideSuppressesDefault.
		// Two USER bindings on one key remain a hard conflict.
		{"conflict between two overrides", map[string][]string{"kill": {"z"}, "quit": {"z"}}, "bound to both"},
		{"canonicalized conflict between overrides", map[string][]string{"up": {"shift+ctrl+up"}, "down": {"ctrl+shift+up"}}, "bound to both"},
		{"contextual pane keys conflict with each other", map[string][]string{"pane_prev": {"z"}, "pane_next": {"z"}}, "bound to both"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOverrides(tc.overrides)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q should contain %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Swapping two defaults in one table is legal: the conflict check runs
	// on the effective keys, not the defaults.
	if err := ValidateOverrides(map[string][]string{"quit": {"D"}, "kill": {"q"}}); err != nil {
		t.Fatalf("swapping two bindings must validate, got: %v", err)
	}
	if err := ValidateOverrides(map[string][]string{"pane_prev": {"h"}, "pane_next": {"l"}}); err != nil {
		t.Fatalf("pane switch keys may share tree-horizontal keys by context, got: %v", err)
	}

	// An empty key list for a KNOWN action is the explicit "disable this action"
	// state: the action is overridden with no keys, so buildMaps suppresses its
	// defaults and it dispatches on nothing. This is how the loader's dead-shift-rune
	// warn-and-skip preserves the disabled state of an action whose every binding
	// was a dead shift+<rune> spec, instead of silently restoring its defaults on
	// upgrade. An empty list for an UNKNOWN action is still rejected (the unknown
	// action check fires before the key list is inspected).
	if err := ValidateOverrides(map[string][]string{"quit": {}}); err != nil {
		t.Fatalf("an empty key list for a known action must be valid (disable the action), got: %v", err)
	}
	built, err := buildMaps(map[string][]string{"quit": {}})
	if err != nil {
		t.Fatalf("buildMaps with an empty key list for a known action must not error, got: %v", err)
	}
	if _, ok := built.strings["q"]; ok {
		t.Fatal("the default q must be suppressed when quit is overridden with no keys; the action is disabled")
	}
	if binding, ok := built.bindings[KeyQuit]; !ok || len(binding.Keys()) != 0 {
		t.Fatalf("quit binding must have no keys when overridden with an empty list, got %v", binding)
	}
	for _, info := range built.infos {
		if info.Action == "quit" {
			if !info.Rebound {
				t.Fatal("quit must be marked as rebound when overridden with an empty list")
			}
			if len(info.Keys) != 0 {
				t.Fatalf("quit effective keys must be empty when overridden with an empty list, got %v", info.Keys)
			}
		}
	}
}

// TestUserOverrideSuppressesDefault covers the #1461 boot-safety rule: a [keys]
// override that binds a key which is ALSO some action's default must not break
// boot — the default yields (is suppressed) and the user binding wins.
func TestUserOverrideSuppressesDefault(t *testing.T) {
	resetAfter(t)

	// The upgrade scenario: a config already binds ctrl+p (the new switch_project
	// default) to another action. It must still boot; switch_project simply gets
	// no default key here.
	if err := ApplyOverrides(map[string][]string{"up": {"u", "ctrl+p"}}); err != nil {
		t.Fatalf("a config binding ctrl+p to another action must still boot: %v", err)
	}
	if got := GlobalKeyStringsMap["ctrl+p"]; got != KeyUp {
		t.Fatalf("ctrl+p should dispatch the user's KeyUp binding, got %v", got)
	}
	for k, name := range GlobalKeyStringsMap {
		if name == KeySwitchProject {
			t.Fatalf("switch_project must be unbound after the user took ctrl+p; still bound to %q", k)
		}
	}
	if got := GlobalKeyBindings[KeySwitchProject].Help().Key; got != "" {
		t.Fatalf("suppressed switch_project should render no key, got %q", got)
	}

	// The general rule: a user binding beats a plain default on the same key —
	// kill=q wins, quit's default q is suppressed, and boot succeeds.
	if err := ApplyOverrides(map[string][]string{"kill": {"q"}}); err != nil {
		t.Fatalf("kill=q must boot with quit yielding q: %v", err)
	}
	if got := GlobalKeyStringsMap["q"]; got != KeyKill {
		t.Fatalf("q should dispatch the user's KeyKill binding, got %v", got)
	}
	if got := GlobalKeyBindings[KeyQuit].Help().Key; got != "" {
		t.Fatalf("quit should be unbound after the user took q, got %q", got)
	}
}

func TestValidateOverridesLeavesGlobalsUntouched(t *testing.T) {
	if err := ValidateOverrides(map[string][]string{"quit": {"Q"}}); err != nil {
		t.Fatalf("ValidateOverrides: %v", err)
	}
	if _, rebound := GlobalKeyStringsMap["Q"]; rebound {
		t.Fatalf("ValidateOverrides must not mutate the global maps")
	}
	if got := GlobalKeyStringsMap["q"]; got != KeyQuit {
		t.Fatalf("q must still dispatch KeyQuit after a validate-only call")
	}
}

func TestNormalizeKeySpec(t *testing.T) {
	valid := []string{"q", "Q", "?", "/", "[", "å", "ctrl+a", "alt+x", "shift+up", "shift+ctrl+up", "ctrl+shift+up", "f5", "space", "pgup"}
	for _, s := range valid {
		if _, ok := normalizeKeySpec(s); !ok {
			t.Fatalf("normalizeKeySpec(%q) = _, false, want _, true", s)
		}
	}
	invalid := []string{"", " ", "space bar", "qq", "ctrl+", "ctrl+alt+", "ctrl+ctrl+a", "control+a", "ctrl+enter", "\t",
		// shift+<rune> (and its ctrl/alt variants) is unreachable: Bubble Tea's
		// Key has no Shift field, so Shift+A is emitted as "A", never "shift+a"
		// (#4040). The named-key emit-ability guard does not cover runes.
		"shift+a", "ctrl+shift+a", "alt+shift+a", "alt+ctrl+shift+a", "shift+0", "shift+å"}
	for _, s := range invalid {
		if _, ok := normalizeKeySpec(s); ok {
			t.Fatalf("normalizeKeySpec(%q) = _, true, want _, false", s)
		}
	}
}

func TestEffectiveBindings(t *testing.T) {
	infos, err := EffectiveBindings(map[string][]string{"quit": {"Q"}})
	if err != nil {
		t.Fatalf("EffectiveBindings: %v", err)
	}
	if len(infos) != len(specs) {
		t.Fatalf("got %d infos, want one per spec (%d)", len(infos), len(specs))
	}
	// Rebindable actions come first, sorted; fixed bindings trail.
	seenFixed := false
	byAction := map[string]BindingInfo{}
	var prev string
	for _, info := range infos {
		if info.Action == "" {
			seenFixed = true
			continue
		}
		if seenFixed {
			t.Fatalf("rebindable action %q listed after a fixed binding", info.Action)
		}
		if prev != "" && info.Action <= prev {
			t.Fatalf("rebindable actions not sorted: %q after %q", info.Action, prev)
		}
		prev = info.Action
		byAction[info.Action] = info
	}
	if !seenFixed {
		t.Fatal("fixed bindings missing from the output")
	}

	quit := byAction["quit"]
	if !quit.Rebound || len(quit.Keys) != 1 || quit.Keys[0] != "Q" || len(quit.Default) != 1 || quit.Default[0] != "q" {
		t.Fatalf("quit info = %+v, want rebound Q with default q", quit)
	}
	up := byAction["up"]
	if up.Rebound || len(up.Keys) != 2 || up.Keys[0] != "up" || up.Keys[1] != "k" {
		t.Fatalf("up info = %+v, want default up/k not rebound", up)
	}
	panePrev := byAction["pane_prev"]
	if panePrev.Rebound || len(panePrev.Keys) != 1 || panePrev.Keys[0] != "left" {
		t.Fatalf("pane_prev info = %+v, want default left not rebound", panePrev)
	}

	// A broken table (two USER bindings on one key) reports the same error the
	// TUI would refuse to start with, instead of printing a keymap that is not in
	// effect. (A user binding vs a mere default is not a conflict — the default
	// yields, #1461 — so the conflict must be override-vs-override.)
	if _, err := EffectiveBindings(map[string][]string{"kill": {"z"}, "quit": {"z"}}); err == nil {
		t.Fatal("EffectiveBindings must reject a conflicting table")
	}

	// The global maps are untouched by introspection.
	if got := GlobalKeyStringsMap["q"]; got != KeyQuit {
		t.Fatalf("EffectiveBindings must not mutate the global maps")
	}
}

func TestRebindableActionsSortedAndComplete(t *testing.T) {
	actions := RebindableActions()
	if len(actions) == 0 {
		t.Fatal("no rebindable actions")
	}
	for i := 1; i < len(actions); i++ {
		if actions[i-1] >= actions[i] {
			t.Fatalf("actions not sorted/unique at %q >= %q", actions[i-1], actions[i])
		}
	}
	// The structural/reserved actions must NOT be rebindable.
	forbidden := map[string]bool{"enter": true, "tab": true, "shift_tab": true, "jump_tab": true, "submit_name": true, "change_program": true, "exit_interactive": true, "manage_automations": true}
	for _, a := range actions {
		if forbidden[a] {
			t.Fatalf("action %q must not be rebindable", a)
		}
	}
	// The empty quoted action name is legal TOML but is not a rebindable
	// action — fixed specs carry configKey == "" — so IsRebindableAction must
	// read it as unknown. Otherwise discardDeadShiftRuneOverrides treats the
	// empty name as a known action, deletes its only (dead) binding, and the
	// malformed entry loads instead of surfacing keys.ValidateOverrides'
	// unknown-action error.
	if IsRebindableAction("") {
		t.Fatal(`IsRebindableAction("") must be false; the empty action name is not rebindable (fixed specs carry configKey == "")`)
	}
}

// Audit every named key against real Bubble Tea v1 Key.String values. Alt is
// a flag; Ctrl/Shift are separate KeyTypes, and unsupported combinations must
// fail at config validation instead of installing unreachable bindings (#4040).
func TestNamedKeySpecsMatchBubbleTea(t *testing.T) {
	wire := make(map[string]bool)
	for kind := tea.KeyF20; kind <= tea.KeyType(127); kind++ {
		for _, alt := range []bool{false, true} {
			if value := (tea.Key{Type: kind, Alt: alt}).String(); value != "" {
				wire[value] = true
			}
		}
	}
	for name := range namedKeys {
		for _, modifier := range []string{"", "alt+", "ctrl+", "shift+", "alt+ctrl+", "alt+shift+", "ctrl+shift+", "alt+ctrl+shift+"} {
			spec := modifier + name
			t.Run(spec, func(t *testing.T) {
				want := spec
				if name == "space" {
					base := " "
					if strings.Contains(modifier, "ctrl+") {
						base = "@"
					}
					want = modifier + base
				}
				got, ok := normalizeKeySpec(spec)
				if ok != wire[want] || (ok && got != want) {
					t.Errorf("normalizeKeySpec(%q) = (%q, %v); Bubble Tea sends (%q, %v)", spec, got, ok, want, wire[want])
				}
				if !wire[want] && ValidateOverrides(map[string][]string{"new": {spec}}) == nil {
					t.Error("unsupported named key was accepted by config validation")
				}
			})
		}
	}
}

// TestRuneSpecsMatchBubbleTea is the rune counterpart to TestNamedKeySpecsMatchBubbleTea.
// It cross-checks every rune×modifier combination against the KeyMsg Bubble Tea's
// input parser actually emits. The #4040 emit-ability guard in normalizeKeySpec was
// gated on namedKeys, so shift+<rune> (and its ctrl/alt variants) slipped through and
// installed bindings under a spelling Bubble Tea cannot emit (Shift+A -> "A", never
// "shift+a"). This test pins both halves: dead shift combos are rejected, and the
// reachable combos the fix must preserve still match the live key string.
func TestRuneSpecsMatchBubbleTea(t *testing.T) {
	// A representative rune set: lowercase and uppercase letters, a digit, a
	// symbol, and a multi-byte rune. These are the most common binding targets.
	runes := []string{"a", "z", "A", "0", "/", "?", "å"}

	shiftModifiers := []string{"shift+", "ctrl+shift+", "alt+shift+", "alt+ctrl+shift+"}

	// 1. Every shift+-prefixed rune spec must be rejected at validation: Bubble
	//    Tea has no Shift field, so the shifted rune is written verbatim and the
	//    "shift+" spelling can never appear in a Key.String() for a rune.
	for _, r := range runes {
		for _, m := range shiftModifiers {
			spec := m + r
			got, ok := normalizeKeySpec(spec)
			if ok {
				t.Errorf("normalizeKeySpec(%q) = (%q, true); want (_, false): Bubble Tea cannot emit shift on a plain rune (#4040)", spec, got)
			}
			if err := ValidateOverrides(map[string][]string{"new": {spec}}); err == nil {
				t.Errorf("ValidateOverrides accepted dead binding %q; want a validation error", spec)
			}
		}
	}

	// 2. space is a named key that is remapped to " "/"@" before the rebuild, so
	//    its shift combos are rejected by the named-key guard (which runs before
	//    the space special-case). Lock that in so a future change to
	//    namedKeyModifiersSupported cannot reopen the shift+<space> hole the
	//    recommended fix flagged.
	for _, m := range shiftModifiers {
		spec := m + "space"
		if got, ok := normalizeKeySpec(spec); ok {
			t.Errorf("normalizeKeySpec(%q) = (%q, true); want (_, false): shift+space is unreachable (Space has no shift spelling)", spec, got)
		}
	}

	// 3. For the canonical letter case, prove each rejected spec really is dead
	//    by construction: the physically-pressed key emits a different string.
	dead := []struct {
		spec string
		msg  tea.KeyMsg
	}{
		{"shift+a", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}}},
		{"ctrl+shift+a", tea.KeyMsg{Type: tea.KeyCtrlA}},
		{"alt+shift+a", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'A'}, Alt: true}},
		{"alt+ctrl+shift+a", tea.KeyMsg{Type: tea.KeyCtrlA, Alt: true}},
	}
	for _, c := range dead {
		emitted := c.msg.String()
		if emitted == c.spec {
			t.Fatalf("Bubble Tea emits %q for the keycombo meant by %q; if it ever emits the shift+ spelling the reject policy must be revisited", emitted, c.spec)
		}
		if _, ok := normalizeKeySpec(c.spec); ok {
			t.Fatalf("normalizeKeySpec(%q) accepted; want rejected (dead binding)", c.spec)
		}
	}

	// 4. The fix must not over-reject: reachable rune combos Bubble Tea CAN emit
	//    remain accepted, and their normalized form equals the live key string.
	//    (ctrl+i / ctrl+m / ctrl+[ are avoided — their control codes map to
	//    friendly names "tab"/"enter"/"esc", a separate, pre-existing matter.)
	reachable := []struct {
		spec string
		msg  tea.KeyMsg
	}{
		{"a", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}}},
		{"alt+x", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}, Alt: true}},
		{"ctrl+a", tea.KeyMsg{Type: tea.KeyCtrlA}},
		{"alt+ctrl+a", tea.KeyMsg{Type: tea.KeyCtrlA, Alt: true}},
		{"å", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'å'}}},
		{"alt+å", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'å'}, Alt: true}},
	}
	for _, c := range reachable {
		got, ok := normalizeKeySpec(c.spec)
		if !ok {
			t.Fatalf("normalizeKeySpec(%q) = _, false; want (_, true): the shift fix must not reject reachable rune combos", c.spec)
		}
		if emitted := c.msg.String(); got != emitted {
			t.Fatalf("normalizeKeySpec(%q) = %q; Bubble Tea emits %q — a reachable binding must match the live key string", c.spec, got, emitted)
		}
	}
}

// TestApplyOverridesRejectsShiftRuneDeadBinding is the end-to-end guard: before
// the fix, ApplyOverrides({"quit": ["shift+a"]}) returned nil and installed the
// binding under the unreachable "shift+a" while the live Shift+A key ("A") went
// unbound. After the fix, the override is rejected at load and nothing is
// installed — the failure mode PR #4046/#4040 was written to prevent.
func TestApplyOverridesRejectsShiftRuneDeadBinding(t *testing.T) {
	resetAfter(t)
	for _, spec := range []string{"shift+a", "ctrl+shift+a", "alt+shift+a", "alt+ctrl+shift+a"} {
		if err := ApplyOverrides(map[string][]string{"quit": {spec}}); err == nil {
			t.Fatalf("ApplyOverrides(quit=%q) must be rejected; got nil", spec)
		}
	}
	// None of the dead spellings may be installed; the live Shift+A key ("A")
	// must remain free of a quit binding.
	for _, dead := range []string{"shift+a", "ctrl+shift+a", "alt+shift+a", "alt+ctrl+shift+a"} {
		if _, bound := GlobalKeyStringsMap[dead]; bound {
			t.Fatalf("dead binding %q was installed into the dispatch map; expected rejection", dead)
		}
	}
	if _, bound := GlobalKeyStringsMap["A"]; bound {
		t.Fatalf(`the live Shift+A key "A" must not be bound to quit via a shift+<rune> override`)
	}
	// A reachable rune override on the same action still loads and dispatches
	// on the live key, proving the fix only narrowed the dead path.
	if err := ApplyOverrides(map[string][]string{"quit": {"Q"}}); err != nil {
		t.Fatalf("ApplyOverrides(quit=Q) should still succeed: %v", err)
	}
	if got := GlobalKeyStringsMap["Q"]; got != KeyQuit {
		t.Fatalf("Q should dispatch KeyQuit, got %v", got)
	}
	if _, still := GlobalKeyStringsMap["q"]; still {
		t.Fatalf("override replaces the default; q must be unbound")
	}
}

func TestAltSpaceDispatchAndHelp(t *testing.T) {
	resetAfter(t)
	if err := ApplyOverrides(map[string][]string{"new": {"alt+space"}}); err != nil {
		t.Fatal(err)
	}
	msg := tea.KeyMsg{Type: tea.KeySpace, Alt: true}
	if got, ok := GlobalKeyStringsMap[msg.String()]; !ok || got != KeyNew {
		t.Fatalf("Alt+Space %q dispatched to %v, present=%v", msg.String(), got, ok)
	}
	if got := GlobalKeyBindings[KeyNew].Help().Key; got != "alt+space" {
		t.Fatalf("help = %q, want alt+space", got)
	}
}

func TestEffectiveKeysShareSpaceDisplayWithHelp(t *testing.T) {
	for _, spelling := range []string{"space", "ctrl+space", "alt+space", "alt+ctrl+space"} {
		t.Run(spelling, func(t *testing.T) {
			resetAfter(t)
			overrides := map[string][]string{"new": {spelling}}
			if err := ApplyOverrides(overrides); err != nil {
				t.Fatal(err)
			}
			infos, err := EffectiveBindings(overrides)
			if err != nil {
				t.Fatal(err)
			}
			for _, info := range infos {
				if info.Action != "new" {
					continue
				}
				label := GlobalKeyBindings[KeyNew].Help().Key
				if len(info.Keys) != 1 || info.Keys[0] != spelling || label != spelling {
					t.Errorf("CLI keys=%q, help/menu=%q, want %q", info.Keys, label, spelling)
				}
				if err := ValidateOverrides(map[string][]string{"new": info.Keys}); err != nil {
					t.Errorf("displayed keys cannot round trip: %v", err)
				}
				return
			}
			t.Fatal("new action missing")
		})
	}
}

// The answered-questions list (#8448 follow-up) is a rebindable [keys] action
// like the answer key beside it.
func TestAnsweredQuestionsIsRebindable(t *testing.T) {
	resetAfter(t)
	if got := GlobalKeyStringsMap["I"]; got != KeyAnsweredQuestions {
		t.Fatalf("I should dispatch KeyAnsweredQuestions by default, got %v", got)
	}
	if err := ApplyOverrides(map[string][]string{"answered_questions": {"ctrl+y"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	if got := GlobalKeyStringsMap["ctrl+y"]; got != KeyAnsweredQuestions {
		t.Fatalf("ctrl+y should dispatch KeyAnsweredQuestions, got %v", got)
	}
	if _, still := GlobalKeyStringsMap["I"]; still {
		t.Fatal("I must be unbound after the override")
	}
	if got := GlobalKeyBindings[KeyAnsweredQuestions].Help().Key; got != "ctrl+y" {
		t.Fatalf("help label must reflect the rebind, got %q", got)
	}
}
