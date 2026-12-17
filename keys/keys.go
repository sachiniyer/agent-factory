package keys

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/key"
)

type KeyName int

const (
	KeyUp KeyName = iota
	KeyDown
	KeyEnter
	KeyNew
	KeyKill
	KeyArchive    // Archive a live session (#1028, #1300)
	KeyRestore    // Restore an archived, Lost, or Dead session (#1605)
	KeyLimitRetry // Retry a usage-limit resume or inspected account handoff (#1146/#4018)
	KeyQuit
	KeyErrorDetails // Show the full last error when the status line is truncated (#1423).

	KeyTab        // Tab cycles the workspace focus ring (tree → pane → automations).
	KeyShiftTab   // ShiftTab cycles the focus ring in reverse.
	KeySubmitName // SubmitName is a special keybinding for submitting the name of a new instance.

	KeyNewTab   // NewTab opens the Terminal / VS Code picker for the selected instance (#2077).
	KeyCloseTab // CloseTab closes the active (non-agent) tab (#930 PR 4).
	KeyJumpTab  // JumpTab is the 1-9 number-key jump hint; dispatched manually, menu/help only.
	// KeyJumpTabPrompt opens the unbounded jump-to-tab prompt (#3021). The digits
	// only reach the first nine, so past that the fastest path to a tab used to
	// disappear entirely — and the missing affordance read as a nine-tab limit. This
	// takes a NUMBER OR A NAME, which is also the answer to finding one tab among
	// fifteen, where counting to the right digit is not the problem.
	KeyJumpTabPrompt

	KeyNewRemote // Compatibility binding: open creation at the backend field
	KeyHelp      // Key for showing help screen

	// Diff keybindings
	KeyShiftUp
	KeyShiftDown

	KeyTaskList

	KeySearch // Key for searching sessions

	KeyHooks // Key for editing post-worktree hooks

	// KeyConfigEditor opens the global config editor overlay: a form over the
	// config manifest that writes config.toml through the same path
	// `af config set` uses.
	//
	// "," is the near-universal preferences key (the ctrl+,/cmd+, convention),
	// and it is deliberately NOT "C": #1928 claims that for the config AGENT,
	// the conversational path to the same settings. The two are complementary —
	// one form, one conversation, one manifest behind both — so they must not
	// fight over a key.
	KeyConfigEditor

	// KeySwitchProject opens the searchable project-picker overlay to switch the
	// TUI's active project/repo in place (#1461). ctrl+p rather than P: the
	// capital keys are deliberately left free so a user can pin the old
	// ergonomic bindings (archive/hooks) to them via [keys], and a new
	// default on P would collide with such a pin at startup.
	KeySwitchProject

	KeyChangeProgram // Key for changing the program during new instance naming
	KeyCancelName    // Display-only cancel hint during new instance naming

	// Sidebar navigation
	KeyLeft        // Collapse section / move to parent
	KeyRight       // Expand section
	KeyNextSection // Jump to next section header
	KeyPrevSection // Jump to previous section header

	// N-pane workspace verbs (#1088, replaces the PR-5 A/B split): `s` opens
	// the selected tab as a new vertical-split pane (or focuses its pane when
	// already open); `S` commits a #1321 preview beside the owner pane; `x`
	// hides the focused pane back to the background — the tab keeps running,
	// nothing is killed.
	KeyOpenPane  // OpenPane: open the selected tab as a pane / focus its pane.
	KeySplitPane // SplitPane commits the active preview as a pane beside the owner.
	KeyHidePane  // HidePane hides the focused pane back to the background.
	KeyPanePrev  // PanePrev focuses the previous visible workspace pane.
	KeyPaneNext  // PaneNext focuses the next visible workspace pane.

	// KeyManageAutomations is the automations-section display alias of Enter
	// (menu/help only): with the in-rail section focused, Enter opens the task
	// manager overlay. Dispatch is root-routed (handleAutomationsFocus), so
	// this name never appears in GlobalKeyStringsMap.
	KeyManageAutomations

	// KeySwitchProjectRow is the Projects-section display alias of Enter
	// (menu/help only): with the bottom Projects section focused, Enter switches
	// the rail to the cursor's project (#1620). Dispatch is root-routed
	// (handleProjectsFocus), so this name never appears in GlobalKeyStringsMap.
	KeySwitchProjectRow

	// KeyDeleteProject deletes the cursor's project from the focused Projects
	// section (#1735): archive-then-remove, reversible. Dispatch is root-routed
	// (handleProjectsFocus), so this name never appears in GlobalKeyStringsMap.
	KeyDeleteProject

	// Interactive mode (#1089, RFC §2.3): Enter on a live pane enters it —
	// every subsequent keystroke (including Tab) forwards to the agent/shell
	// in-pane, no full-screen takeover. KeyAttach keeps the full-screen tmux
	// attach reachable on its own key (`o`, previously an Enter alias).
	KeyAttach
	// KeyExitInteractive is the ONLY host-reserved key while interactive
	// (menu/help display only): Ctrl-] returns to nav mode. Dispatch is
	// root-routed before any key map (handleInteractiveKey), so this name
	// never appears in GlobalKeyStringsMap.
	KeyExitInteractive

	// KeyConfigAgent opens the config agent: the user's default agent, briefed
	// with the config manifest, to walk them through their settings and apply
	// each choice with `af config set`.
	//
	// APPENDED at the end of the block on purpose — this const block is
	// iota-based, so inserting a name mid-block silently renumbers every
	// KeyName after it. New names go here.
	KeyConfigAgent

	// KeySetPrompt and KeyEditPrompt are the two faces of the same display-only
	// hint: the initial-prompt field of the naming form (#1936). The naming
	// menu shows KeySetPrompt while the pending prompt is empty and
	// KeyEditPrompt once it holds text, so the status bar is the confirmation
	// that a prompt is attached — the overlay is modal, so there is nowhere
	// else for that feedback to live. Same pattern as the archive/restore
	// verb swap in Menu.addInstanceOptions.
	//
	// shift+tab rather than a mnemonic like ctrl+p: ctrl+p is a REBINDABLE
	// global (switch_project), so hardcoding it here would silently drift the
	// day a user rebinds that action. shift+tab is a reserved structural key
	// config can never claim, it is a no-op in the naming flow today, and it
	// pairs with the tab that opens the program field.
	KeySetPrompt
	KeyEditPrompt
	// KeyHandoff hands a session's work to a different agent in place, keeping
	// its worktree and branch (#2013). Appended at the end of this iota block for
	// the same reason KeyConfigAgent was.
	KeyHandoff

	// KeySetBackend and KeyEditBackend are the two faces of the naming form's
	// backend field (#1933): the runtime the session will be created on, chosen
	// from the daemon's own ListBackends catalog. Same display-only swap as
	// KeySetPrompt/KeyEditPrompt — the picker is modal, so the status bar is the
	// only place that can confirm a non-default backend is attached before Enter.
	//
	// ctrl+r, not the obvious ctrl+b: ctrl+b is tmux's DEFAULT PREFIX, so for every
	// user running af inside tmux the terminal multiplexer would swallow it and the
	// field would be unreachable — a shipped capability nobody can press. ctrl+r is
	// unbound in af, unclaimed by tmux, and delivered in raw mode by every terminal
	// we support; "r" reads as the runtime this picker selects (session.ResolveRuntime
	// is the same concept the `backend` key names on the wire). It is deliberately NOT
	// added to reservedKeys: a user whose [keys] table already binds ctrl+r keeps that
	// binding everywhere except inside this modal form, exactly as tab/shift+tab are
	// the form's keys while it is open.
	KeySetBackend
	KeyEditBackend

	// KeySetAccount and KeyEditAccount are the two faces of the naming form's
	// account field (#3844): which of the agent's registered credential accounts
	// the session runs as, listed from the daemon's own ListAccounts registry.
	// Same display-only swap as KeySetBackend/KeyEditBackend — the picker is
	// modal, so the status bar is the only place that can confirm a session is
	// being created on a non-ambient identity before Enter.
	//
	// ctrl+o, not the mnemonic ctrl+a: ctrl+a is the most common tmux prefix
	// REBIND (every screen refugee sets `set -g prefix C-a`), so for those users
	// the multiplexer would swallow it and the field would be unreachable — the
	// same argument that kept the backend field off tmux's default ctrl+b. ctrl+u
	// is already af's own scroll_up. That leaves "o": unbound in af, claimed by no
	// tmux binding outside the prefix, and none of the terminal's signal or
	// flow-control keys (ctrl+c/d/z/s/q/\). Like ctrl+r it is deliberately NOT
	// added to reservedKeys — a [keys] table may still bind ctrl+o everywhere
	// outside this modal form.
	KeySetAccount
	KeyEditAccount

	// KeyRenameTab opens the rename prompt for the tab the user is looking at
	// (the focused pane's tab, or the tree's active tab — the same target `w`
	// closes). The daemon's RenameTab RPC does the relabel (#1813); only kinds
	// that display their name are renameable (session.TabKindRenameable), so the
	// agent tab and shell tabs are refused before the prompt opens.
	//
	// "R", not "r": lower-case r is restore, and capital defaults are the
	// established pattern for verbs that mutate (D kill, S split, F handoff).
	// Appended at the end of this iota block for the same reason KeyConfigAgent
	// was — inserting mid-block renumbers every KeyName after it.
	KeyRenameTab

	// KeyMoveTabLeft and KeyMoveTabRight move the current tab one slot in the
	// roster (session.tab.reorder): the daemon's ReorderTab RPC the web reaches
	// by dragging the tab bar and the CLI reaches via `af sessions tab-reorder`.
	//
	// "<" and ">", not shift+left/shift+right: a terminal that cannot encode a
	// shifted arrow silently delivers plain left/right (pane focus), so the
	// binding would exist and never arrive — a shipped capability nobody can
	// press. The bare runes reach every terminal, the angle bracket names the
	// direction the tab moves, and neither is claimed by tmux's prefix or af's
	// reserved keys.
	KeyMoveTabLeft
	KeyMoveTabRight

	// KeyRebindProject rebinds a registered project's stable identity to a
	// replacement checkout inside the project picker (b): the repair when the
	// checkout a registration names was moved or recloned elsewhere
	// (`af projects rebind`, made reachable without leaving the TUI). Fixed:
	// it is a picker-internal verb like D, not a global binding.
	KeyRebindProject

	// KeyDismissAttention clears the selected row's attention request — the
	// TUI's answer to the × on the web's session-header Attention chip and to
	// `af sessions attention --clear` (#8449 TP-1).
	//
	// "!" because it IS the mark: the row's status slot draws AttentionIcon
	// ("! ") while the request stands, so pressing the glyph clears the glyph
	// — the dismiss affordance sits on the thing it dismisses, the way the
	// web's × rides the chip itself. No letter could teach that mapping, and
	// punctuation defaults are established (?, /, ,, [, ], <, >). It is a
	// shifted key like ? and the mutating capitals (D/E/F/R/S/C), so an
	// incidental bump cannot retire an agent's request. It collides with no
	// default, and it is NOT in reservedKeys: a [keys] table may still bind
	// the bang elsewhere or move dismiss_attention off it.
	//
	// Appended at the end of this iota block for the same reason
	// KeyConfigAgent was — inserting mid-block renumbers every KeyName after
	// it.
	KeyDismissAttention

	// KeyFilterRail opens the rail status filter (#8449 TP-2): a checkbox list
	// of the rail's states, each with its count, that narrows which rows the
	// Sessions rail shows — the TUI's answer to the web's rail filter menu.
	//
	// "f" for filter. Lower-case because it changes only the view, never a
	// session — nothing to guard against an incidental bump, unlike F (hand
	// off), which it deliberately is not. Free in the default map. Appended
	// last for the same renumbering reason as KeyDismissAttention.
	KeyFilterRail

	// KeyAnswerQuestion opens the answer overlay for the selected session's
	// open `af ask` question to the human (#8448 PR 3): the question, its
	// options and descriptions, and a free-text "Other" line when the asker
	// allowed one — the TUI's answer to the web's question card and to
	// `af ask answer`.
	//
	// "i" for input: the agent asked for yours. Lower-case because opening
	// the overlay changes nothing — only its enter sends the answer, and esc
	// leaves the question open. Not "Q": `quit = "Q"` is the rebind
	// docs/configuration.md shows, and a user binding beats a default, so a
	// user who copied it would lose the answer key. "a" (archive) and "r"
	// (restore) are taken, and "A" is a retired default that must stay
	// unbound. Appended last for the same renumbering reason as
	// KeyDismissAttention.
	KeyAnswerQuestion

	// KeyProposal opens the proposal picker for the selected session (#8449
	// TP-8): start a proposal, attach the session to one of the project's
	// proposals, or detach it — the TUI's answer to the web's Proposal modal
	// and to `af proposal start|attach|detach`. The TUI does not edit docs;
	// agents and the web do.
	//
	// "p" for proposal. Lower-case because opening the picker changes nothing —
	// only a submitted row acts. It is free in the default map, and it is not
	// "P": the capitals are left free so a user can pin the old ergonomic
	// bindings to them (see KeySwitchProject). Appended last for the same
	// renumbering reason as KeyDismissAttention.
	KeyProposal
)

// spec is one action's canonical binding definition: its default keys, help
// rendering, and — when configKey is non-empty — the name under which the
// `[keys]` table in config.toml may rebind it (#1030/#1026).
type spec struct {
	name KeyName
	// configKey is the action's name in the [keys] config table; "" marks a
	// fixed binding that config cannot touch (structural keys like enter/tab
	// and root-routed keys like ctrl+]).
	configKey string
	// keys are the default key strings (bubbletea tea.KeyMsg.String() forms).
	keys []string
	// helpLabel, when non-empty, pins the help-column text for the DEFAULT
	// binding where the generic rendering would differ (e.g. "1-9").
	// Overridden bindings always derive their label from the actual keys.
	helpLabel string
	// desc is the help-column description.
	desc string
	// dispatch marks actions routed through GlobalKeyStringsMap. Display-only
	// entries (KeyJumpTab, KeySubmitName, ...) never enter the strings map —
	// their dispatch is root-routed or overlay-local.
	dispatch bool
	// contextual marks actions routed by a focused UI region before
	// GlobalKeyStringsMap. They are still validated, rebindable, and rendered
	// in help/status surfaces, but they may share a physical key with one
	// explicitly disjoint global action.
	contextual bool
}

// specs is the canonical binding table. Order is stable but carries no
// meaning; lookups go through the generated maps.
var specs = []spec{
	{name: KeyUp, configKey: "up", keys: []string{"up", "k"}, desc: "up", dispatch: true},
	{name: KeyDown, configKey: "down", keys: []string{"down", "j"}, desc: "down", dispatch: true},
	{name: KeyShiftUp, configKey: "scroll_up", keys: []string{"ctrl+u"}, desc: "scroll pane", dispatch: true},
	{name: KeyShiftDown, configKey: "scroll_down", keys: []string{"ctrl+d"}, desc: "scroll pane", dispatch: true},
	{name: KeyEnter, keys: []string{"enter"}, desc: "interact", dispatch: true},
	// "o" was an Enter alias until #1089 PR 2 split the verbs: Enter enters
	// the pane (interactive), o keeps the old full-screen attach.
	{name: KeyAttach, configKey: "attach", keys: []string{"o"}, desc: "attach", dispatch: true},
	{name: KeyExitInteractive, keys: []string{"ctrl+]"}, desc: "nav mode"},
	{name: KeyNew, configKey: "new", keys: []string{"n"}, desc: "new", dispatch: true},
	{name: KeyKill, configKey: "kill", keys: []string{"D"}, desc: "delete session", dispatch: true},
	{name: KeyArchive, configKey: "archive", keys: []string{"a"}, desc: "archive", dispatch: true},
	{name: KeyRestore, configKey: "restore", keys: []string{"r"}, desc: "restore", dispatch: true},
	{name: KeyLimitRetry, configKey: "limit_retry", keys: []string{"c"}, desc: "retry", dispatch: true},
	// "F" for hand-oFF. Capital like the other consequential verbs (D kill, S
	// split, C config agent): lower-case h/l are navigation, and swapping the
	// agent that edits your branch should not sit under an unshifted key next to
	// the movement keys.
	//
	// NOT "H", which is the obvious mnemonic: H was the pre-ergonomics default for
	// the hooks editor and is deliberately left unbound so a user who learned it
	// gets nothing rather than a different action (TestOldErgonomicReplacements
	// AreNotBoundByDefault pins that, along with A/P/shift+up/shift+down). Giving a
	// retired key a NEW meaning is worse than leaving it dead — it silently
	// converts stale muscle memory into an unintended agent swap.
	{name: KeyHandoff, configKey: "handoff", keys: []string{"F"}, desc: "hand off", dispatch: true},
	// "!" for the mark the row already shows — see the KeyName comment for why
	// the glyph itself is the dismiss key.
	{name: KeyDismissAttention, configKey: "dismiss_attention", keys: []string{"!"}, desc: "dismiss attention", dispatch: true},
	{name: KeyAnswerQuestion, configKey: "answer_question", keys: []string{"i"}, desc: "answer", dispatch: true},
	{name: KeyProposal, configKey: "proposal", keys: []string{"p"}, desc: "proposal", dispatch: true},
	{name: KeyHelp, configKey: "help", keys: []string{"?"}, desc: "help", dispatch: true},
	{name: KeyQuit, configKey: "quit", keys: []string{"q"}, desc: "quit", dispatch: true},
	{name: KeyErrorDetails, configKey: "error_details", keys: []string{"E"}, desc: "details", dispatch: true},
	{name: KeyNewRemote, configKey: "new_remote", desc: "creation form, backend field (compatibility)", dispatch: true},
	{name: KeyTab, keys: []string{"tab"}, desc: "focus", dispatch: true},
	{name: KeyShiftTab, keys: []string{"shift+tab"}, desc: "focus prev", dispatch: true},
	{name: KeyNewTab, configKey: "new_tab", keys: []string{"t"}, desc: "new tab", dispatch: true},
	{name: KeyCloseTab, configKey: "close_tab", keys: []string{"w"}, desc: "del tab", dispatch: true},
	{name: KeyRenameTab, configKey: "rename_tab", keys: []string{"R"}, desc: "rename tab", dispatch: true},
	// The chip names BOTH gestures — "1-9/g go" — rather than gaining a second chip
	// (#3021). The old "1-9" read as "there are nine tabs", and the footer is exactly
	// where that impression was formed; naming g beside the digits says the digits are
	// a shortcut to the first nine rather than the whole of what exists. One chip
	// because adding one is a WIDTH change to a row that already collapses under
	// pressure, and the two gestures are one capability anyway.
	//
	// "go" rather than "jump" because the footer row is FULL: measured, not guessed —
	// "1-9/g jump" is two characters wider than "1-9 jump" and drops "a archive" off
	// the end, and so does every one-character variant. "1-9/g go" is the same width
	// as what it replaces, so it names the unbounded gesture without costing another
	// hint its place.
	{name: KeyJumpTab, keys: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"}, helpLabel: "1-9/g", desc: "go"},
	{name: KeyJumpTabPrompt, keys: []string{"g"}, helpLabel: "g", desc: "jump to tab (number or name)", dispatch: true},
	// The move pair shares one description so hintPairs can collapse them into
	// a single "</> move tab" chip, the same trick the scroll pair uses.
	{name: KeyMoveTabLeft, configKey: "move_tab_left", keys: []string{"<"}, desc: "move tab", dispatch: true},
	{name: KeyMoveTabRight, configKey: "move_tab_right", keys: []string{">"}, desc: "move tab", dispatch: true},
	{name: KeyTaskList, configKey: "tasks", keys: []string{"m"}, desc: "tasks", dispatch: true},
	{name: KeyManageAutomations, keys: []string{"enter"}, desc: "manage"},
	{name: KeySwitchProjectRow, keys: []string{"enter"}, desc: "switch"},
	{name: KeyDeleteProject, keys: []string{"D"}, desc: "delete project"},
	{name: KeyRebindProject, keys: []string{"b"}, desc: "rebind project"},
	{name: KeyOpenPane, configKey: "open_pane", keys: []string{"s"}, desc: "open pane", dispatch: true},
	// "keep preview", not "split pane": `s` above is the split — it opens the
	// selected tab as a new vertical-split pane — while `S` commits the live
	// preview as a pane beside its owner (handle_panes.go). The help overlay
	// names the same verb ("Keep the preview as a pane"); two names for one
	// key reads as two features (#7812).
	{name: KeySplitPane, configKey: "split_pane", keys: []string{"S"}, desc: "keep preview", dispatch: true},
	{name: KeyHidePane, configKey: "hide_pane", keys: []string{"x"}, desc: "hide pane", dispatch: true},
	{name: KeyPanePrev, configKey: "pane_prev", keys: []string{"left"}, desc: "prev pane", contextual: true},
	{name: KeyPaneNext, configKey: "pane_next", keys: []string{"right"}, desc: "next pane", contextual: true},
	{name: KeySearch, configKey: "search", keys: []string{"/"}, desc: "search", dispatch: true},
	{name: KeyFilterRail, configKey: "filter", keys: []string{"f"}, desc: "filter", dispatch: true},
	{name: KeyHooks, configKey: "hooks", keys: []string{"e"}, desc: "worktree hooks", dispatch: true},
	// "C" for configure. Capital because lower-case c is taken (limit_retry) and
	// because this is a deliberate, infrequent action rather than a navigation
	// key. Capital defaults are established practice here (D/E/N/S), and the
	// "capitals left free" note on KeySwitchProject is specifically about P,
	// where users may have pinned a different action.
	{name: KeyConfigAgent, configKey: "config_agent", keys: []string{"C"}, desc: "config agent", dispatch: true},
	{name: KeyConfigEditor, configKey: "config_editor", keys: []string{","}, desc: "config", dispatch: true},
	{name: KeySwitchProject, configKey: "switch_project", keys: []string{"ctrl+p"}, desc: "switch project", dispatch: true},
	{name: KeyLeft, configKey: "collapse", keys: []string{"h", "left"}, desc: "collapse", dispatch: true},
	{name: KeyRight, configKey: "expand", keys: []string{"l", "right"}, desc: "expand", dispatch: true},
	{name: KeyNextSection, configKey: "next_section", keys: []string{"]"}, desc: "next section", dispatch: true},
	{name: KeyPrevSection, configKey: "prev_section", keys: []string{"["}, desc: "prev section", dispatch: true},

	// -- Special keybindings --
	{name: KeySubmitName, keys: []string{"enter"}, helpLabel: "enter", desc: "submit name"},
	{name: KeyChangeProgram, keys: []string{"tab"}, desc: "change program"},
	{name: KeySetPrompt, keys: []string{"shift+tab"}, desc: "initial prompt"},
	{name: KeyEditPrompt, keys: []string{"shift+tab"}, desc: "initial prompt ✓"},
	{name: KeySetBackend, keys: []string{"ctrl+r"}, desc: "backend"},
	{name: KeyEditBackend, keys: []string{"ctrl+r"}, desc: "backend ✓"},
	{name: KeySetAccount, keys: []string{"ctrl+o"}, desc: "account"},
	{name: KeyEditAccount, keys: []string{"ctrl+o"}, desc: "account ✓"},
	{name: KeyCancelName, keys: []string{"esc"}, desc: "cancel"},
}

// reservedKeys are key strings the config may never bind an action to: they
// are either structural (enter/tab/shift+tab drive interaction and the focus
// ring, esc is the root-routed overlay-cancel key), root-routed before any
// key map (ctrl+], the one host-reserved key in interactive mode — rebinding
// it could lock a user inside a forwarded pane), or dispatched manually (the
// 1-9 tab jump).
var reservedKeys = map[string]string{
	"enter":     "it is the interact/submit key",
	"tab":       "it cycles the focus ring",
	"shift+tab": "it cycles the focus ring",
	"esc":       "it cancels overlays",
	"ctrl+]":    "it is the reserved exit from interactive mode",
	"1":         "1-9 jump to tabs",
	"2":         "1-9 jump to tabs",
	"3":         "1-9 jump to tabs",
	"4":         "1-9 jump to tabs",
	"5":         "1-9 jump to tabs",
	"6":         "1-9 jump to tabs",
	"7":         "1-9 jump to tabs",
	"8":         "1-9 jump to tabs",
	"9":         "1-9 jump to tabs",
}

// keyDisplayNames is the single runtime-to-display vocabulary. CLI/JSON use
// pasteable config spellings; help/menu can use compact glyphs for named keys.
var keyDisplayNames = map[string]struct{ config, compact string }{
	"up":         {"up", "↑"},
	"down":       {"down", "↓"},
	"left":       {"left", "←"},
	"right":      {"right", "→"},
	"enter":      {"enter", "↵"},
	"shift+up":   {"shift+up", "⇧↑"},
	"shift+down": {"shift+down", "⇧↓"},
	" ":          {"space", "space"},
	"ctrl+@":     {"ctrl+space", "ctrl+space"},
	"alt+ ":      {"alt+space", "alt+space"},
	"alt+ctrl+@": {"alt+ctrl+space", "alt+ctrl+space"},
}

// namedKeys are the non-rune key names bubbletea produces (tea.KeyMsg.String()
// forms) that a [keys] value may use, optionally behind ctrl+/alt+/shift+
// modifiers.
var namedKeys = map[string]bool{
	"up": true, "down": true, "left": true, "right": true,
	"home": true, "end": true, "pgup": true, "pgdown": true,
	"space": true, "backspace": true, "delete": true, "insert": true,
	// enter/tab/esc are valid key NAMES (so modifier combos parse) even
	// though their bare forms sit in reservedKeys.
	"enter": true, "tab": true, "esc": true,
	"f1": true, "f2": true, "f3": true, "f4": true, "f5": true, "f6": true,
	"f7": true, "f8": true, "f9": true, "f10": true, "f11": true, "f12": true,
}

// GlobalKeyStringsMap is a global map from key string to action, generated
// from specs (plus any [keys] overrides applied at startup). Read-only after
// ApplyOverrides; the TUI treats it as immutable.
var GlobalKeyStringsMap map[string]KeyName

// GlobalKeyBindings is a global map of KeyName to keybinding, generated from
// specs (plus any [keys] overrides applied at startup). Read-only after
// ApplyOverrides; the TUI treats it as immutable.
var GlobalKeyBindings map[KeyName]key.Binding

func init() {
	// Defaults must always build; a panic here means the specs table itself
	// is inconsistent, which no config can cause.
	built, err := buildMaps(nil)
	if err != nil {
		panic(fmt.Sprintf("keys: default binding table is invalid: %v", err))
	}
	GlobalKeyStringsMap, GlobalKeyBindings = built.strings, built.bindings
}

// ValidateOverrides checks a [keys] override table (action name → key list)
// without applying it: unknown actions, empty or malformed key strings,
// reserved keys, and key conflicts between actions are all hard errors, so a
// bad keymap fails at config load with the file named — never as a dead key
// at runtime.
func ValidateOverrides(overrides map[string][]string) error {
	_, err := buildMaps(overrides)
	return decorateValidationError(overrides, err)
}

// ApplyOverrides rebuilds the global binding maps with the given [keys]
// overrides layered over the defaults. Call once at TUI startup, before the
// bubbletea program runs — the maps are read concurrently afterwards. Help
// and menu labels are regenerated from the effective keys, so rebinds are
// reflected everywhere the binding is displayed.
func ApplyOverrides(overrides map[string][]string) error {
	built, err := buildMaps(overrides)
	if err != nil {
		return err
	}
	GlobalKeyStringsMap, GlobalKeyBindings = built.strings, built.bindings
	return nil
}

// BindingInfo describes one action's effective binding for introspection
// (`af keys`, #1026).
type BindingInfo struct {
	// Action is the [keys] table name; "" for fixed bindings config cannot
	// touch.
	Action string `json:"action"`
	// Desc is the help-column description.
	Desc string `json:"description"`
	// Keys are effective config spellings, not Bubble Tea runtime strings.
	Keys []string `json:"keys"`
	// Default are the built-in bindings in config spelling.
	Default []string `json:"default"`
	// Rebound reports whether an override replaced the default.
	Rebound bool `json:"rebound"`
	// SuppressedBy has one entry for every inactive default key, whether or not
	// other keys remain active, and attributes each to every user-rebound action
	// that took it. The CLI appends it to JSON only when non-empty.
	SuppressedBy []SuppressedKey `json:"-"`
}

// SuppressedKey is one default key removed from an action's active binding set,
// together with the user-rebound actions that claim it.
type SuppressedKey struct {
	Key     string   `json:"key"`
	TakenBy []string `json:"taken_by"`
}

// EffectiveBindings returns every action's effective binding with the given
// [keys] overrides applied, in the canonical display order (rebindable
// actions sorted by name, then the fixed bindings in table order). The
// overrides are validated first, so a broken table reports the same error
// the TUI would refuse to start with.
func EffectiveBindings(overrides map[string][]string) ([]BindingInfo, error) {
	built, err := buildMaps(overrides)
	if err != nil {
		return nil, decorateValidationError(overrides, err)
	}
	return built.infos, nil
}

func decorateValidationError(overrides map[string][]string, err error) error {
	if err != nil {
		if _, configured := overrides["new_remote"]; configured {
			return fmt.Errorf("%w; new_remote is a compatibility binding: it opens the creation form with the backend field focused; it no longer forces remote creation", err)
		}
	}
	return err
}

// RebindableActions returns the sorted [keys] table names of every action
// config may rebind, for validation error messages.
func RebindableActions() []string {
	var names []string
	for _, sp := range specs {
		if sp.configKey != "" {
			names = append(names, sp.configKey)
		}
	}
	sort.Strings(names)
	return names
}

// IsRebindableAction reports whether name is one of the [keys] table's
// rebindable action names (the same set RebindableActions returns), as a
// membership check for the config loader. discardDeadShiftRuneOverrides must
// tell a real action from a typo before dropping the action's dead bindings:
// an unknown action whose every binding is a dead shift+<rune> spec has to
// stay visible so keys.ValidateOverrides can still reject it, instead of being
// silently hidden behind the dead-key warning.
func IsRebindableAction(name string) bool {
	// The legal empty quoted action name ("" = "shift+a" under [keys]) is not a
	// rebindable action — fixed specs carry configKey == "" — so without this
	// guard the empty name would match the first fixed binding and read as
	// "known", letting discardDeadShiftRuneOverrides delete its only binding and
	// hide the malformed entry from keys.ValidateOverrides. RebindableActions
	// skips empty configKeys for the same reason; mirror that filter here.
	if name == "" {
		return false
	}
	for _, sp := range specs {
		if sp.configKey == name {
			return true
		}
	}
	return false
}

// keyClaim is one action's claim on a key string while buildMaps resolves the
// effective binding table: the action, whether a [keys] override placed it
// there, and whether it dispatches (contextual claims participate in conflict
// resolution but never enter GlobalKeyStringsMap).
type keyClaim struct {
	name       KeyName
	action     string
	overridden bool
	dispatch   bool
}

type builtMaps struct {
	strings  map[string]KeyName
	bindings map[KeyName]key.Binding
	infos    []BindingInfo
}

// buildMaps resolves one effective table from specs and overrides, then derives
// both the runtime maps and the introspection rows from that same active set.
//
// Conflict resolution distinguishes provenance so an UPGRADE never breaks boot
// (#1461): a USER binding ([keys] override) of a key SUPPRESSES any DEFAULT
// claim of the same key — a newly-shipped default binding yields to a key the
// user already bound, rather than hard-erroring the whole config. Two USER
// bindings on one key, or two DEFAULTS (a specs-table bug), are still a real
// conflict, except for the sanctioned pane/tree contextual overlap. A suppressed
// default simply loses that key (the user can rebind the action via [keys]).
func buildMaps(overrides map[string][]string) (builtMaps, error) {
	byConfigKey := specsByConfigKey()
	normalizedOverrides, err := normalizeOverrides(overrides, byConfigKey)
	if err != nil {
		return builtMaps{}, err
	}

	// Effective keys per spec, and whether an override replaced the default,
	// plus a claim list per key (dispatch/contextual specs only).
	effectiveKeys := make([][]string, len(specs))
	overridden := make([]bool, len(specs))
	claims := map[string][]keyClaim{}
	for i, sp := range specs {
		eff := sp.keys
		if sp.configKey != "" {
			if o, ok := normalizedOverrides[sp.configKey]; ok {
				eff = o
				overridden[i] = true
			}
		}
		effectiveKeys[i] = eff
		if sp.dispatch || sp.contextual {
			for _, k := range eff {
				claims[k] = append(claims[k], keyClaim{
					name: sp.name, action: ownerAction(sp), overridden: overridden[i], dispatch: sp.dispatch,
				})
			}
		}
	}

	// suppressed[name][key] marks a default claim dropped because a user binding
	// took the key. Iterate keys in sorted order so a table with multiple genuine
	// conflicts reports the same one deterministically.
	suppressed := map[KeyName]map[string][]string{}
	keyStrings := make([]string, 0, len(claims))
	for k := range claims {
		keyStrings = append(keyStrings, k)
	}
	sort.Strings(keyStrings)
	for _, k := range keyStrings {
		cs := claims[k]
		for i := 0; i < len(cs); i++ {
			for j := i + 1; j < len(cs); j++ {
				a, b := cs[i], cs[j]
				if contextualKeyOverlapAllowed(a.name, b.name) {
					continue // sanctioned pane/tree overlap: both keep the key
				}
				if a.overridden != b.overridden {
					continue // user-vs-default: the default yields (suppressed below)
				}
				return builtMaps{}, fmt.Errorf("keys: %q is bound to both %q and %q; each key can trigger only one action", k, a.action, b.action)
			}
		}
		for _, c := range cs {
			if c.overridden {
				continue
			}
			takers := defaultSuppressors(c, cs)
			if len(takers) == 0 {
				continue
			}
			if suppressed[c.name] == nil {
				suppressed[c.name] = map[string][]string{}
			}
			suppressed[c.name][k] = takers
		}
	}

	stringsMap := make(map[string]KeyName, 64)
	bindings := make(map[KeyName]key.Binding, len(specs))
	var rebindable, fixed []BindingInfo
	for i, sp := range specs {
		effective := effectiveKeys[i]
		active := effective
		var suppressedBy []SuppressedKey
		if sup := suppressed[sp.name]; len(sup) > 0 {
			active = make([]string, 0, len(effective))
			for _, k := range effective {
				takers, dropped := sup[k]
				if !dropped {
					active = append(active, k)
					continue
				}
				suppressedBy = append(suppressedBy, SuppressedKey{
					Key:     displayKeys([]string{k}, false)[0],
					TakenBy: append([]string(nil), takers...),
				})
			}
		}

		if sp.dispatch {
			for _, k := range active {
				stringsMap[k] = sp.name
			}
		}

		label := sp.helpLabel
		if label == "" || overridden[i] || len(active) != len(effective) {
			label = helpLabelFor(active)
		}
		bindings[sp.name] = key.NewBinding(
			key.WithKeys(active...),
			key.WithHelp(label, sp.desc),
		)

		info := BindingInfo{
			Action:       sp.configKey,
			Desc:         sp.desc,
			Keys:         displayKeys(active, false),
			Default:      displayKeys(sp.keys, false),
			Rebound:      overridden[i],
			SuppressedBy: suppressedBy,
		}
		if sp.configKey != "" {
			rebindable = append(rebindable, info)
		} else {
			fixed = append(fixed, info)
		}
	}
	sort.Slice(rebindable, func(i, j int) bool { return rebindable[i].Action < rebindable[j].Action })
	return builtMaps{
		strings:  stringsMap,
		bindings: bindings,
		infos:    append(rebindable, fixed...),
	}, nil
}

// defaultSuppressors reports the OTHER actions that make the default claim c
// yield: each bound the same key via a [keys] override and is not a sanctioned
// contextual overlap with c. The default loses the key rather than config being
// rejected (#1461).
func defaultSuppressors(c keyClaim, cs []keyClaim) []string {
	var takers []string
	for _, o := range cs {
		if !o.overridden || o.name == c.name {
			continue
		}
		if contextualKeyOverlapAllowed(c.name, o.name) {
			continue
		}
		takers = append(takers, o.action)
	}
	return takers
}

func ownerAction(sp spec) string {
	if sp.configKey != "" {
		return sp.configKey
	}
	return sp.desc
}

func contextualKeyOverlapAllowed(a, b KeyName) bool {
	return (isPaneSwitchKey(a) && isTreeHorizontalKey(b)) ||
		(isPaneSwitchKey(b) && isTreeHorizontalKey(a))
}

func isPaneSwitchKey(name KeyName) bool {
	return name == KeyPanePrev || name == KeyPaneNext
}

func isTreeHorizontalKey(name KeyName) bool {
	return name == KeyLeft || name == KeyRight
}

func specsByConfigKey() map[string]spec {
	byConfigKey := make(map[string]spec, len(specs))
	for _, sp := range specs {
		if sp.configKey != "" {
			byConfigKey[sp.configKey] = sp
		}
	}
	return byConfigKey
}

func normalizeOverrides(overrides map[string][]string, byConfigKey map[string]spec) (map[string][]string, error) {
	if len(overrides) == 0 {
		return nil, nil
	}
	normalized := make(map[string][]string, len(overrides))
	for action, keyList := range overrides {
		if _, ok := byConfigKey[action]; !ok {
			return nil, fmt.Errorf("keys: unknown action %q (rebindable actions: %s)", action, strings.Join(RebindableActions(), ", "))
		}
		// An empty key list for a KNOWN action is the explicit "disable this
		// action" state: buildMaps treats it as overridden with no keys, so the
		// action's defaults are suppressed and it dispatches on nothing. The
		// loader's dead-shift-rune warn-and-skip uses it to preserve the
		// disabled state of an action whose every binding was a dead
		// shift+<rune> spec, instead of silently restoring its defaults on
		// upgrade. An empty list for an UNKNOWN action never reaches this
		// point — the byConfigKey check above rejects it first.
		normalizedList := make([]string, 0, len(keyList))
		for _, k := range keyList {
			normalizedKey, ok := normalizeKeySpec(k)
			if !ok {
				return nil, fmt.Errorf("keys: action %q: %q is not a valid key (use a single character, a named key like \"up\" or \"f5\", or a ctrl+/alt+/shift+ combination)", action, k)
			}
			if reason, reserved := reservedKeys[normalizedKey]; reserved {
				return nil, fmt.Errorf("keys: action %q: %q is reserved — %s", action, normalizedKey, reason)
			}
			normalizedList = append(normalizedList, normalizedKey)
		}
		normalized[action] = normalizedList
	}
	return normalized, nil
}

// displayKeys renders runtime keys as config spellings, or compact help labels.
// It always allocates a new list so introspection cannot mutate dispatch keys.
func displayKeys(keyList []string, compact bool) []string {
	parts := make([]string, len(keyList))
	for i, k := range keyList {
		parts[i] = k
		if display, ok := keyDisplayNames[k]; ok {
			parts[i] = display.config
			if compact {
				parts[i] = display.compact
			}
		}
	}
	return parts
}

// helpLabelFor supplies both the help overlay and menu hints.
func helpLabelFor(keyList []string) string {
	return strings.Join(displayKeys(keyList, true), "/")
}

// HelpLabel is the help and menu label for keyList, for a caller that narrows a
// binding's keys and must relabel what is left.
func HelpLabel(keyList []string) string { return helpLabelFor(keyList) }

func normalizeKeySpec(s string) (string, bool) {
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return "", false
	}
	rest := s
	var ctrl, alt, shift bool
	for {
		switch {
		case strings.HasPrefix(rest, "ctrl+"):
			if ctrl {
				return "", false
			}
			ctrl = true
			rest = rest[len("ctrl+"):]
		case strings.HasPrefix(rest, "alt+"):
			if alt {
				return "", false
			}
			alt = true
			rest = rest[len("alt+"):]
		case strings.HasPrefix(rest, "shift+"):
			if shift {
				return "", false
			}
			shift = true
			rest = rest[len("shift+"):]
		default:
			// Bubble Tea represents Ctrl/Shift on named keys as distinct
			// KeyTypes, not arbitrary modifier flags. Reject combinations it
			// cannot emit; Alt can prefix every supported KeyType.
			if namedKeys[rest] && !namedKeyModifiersSupported(rest, ctrl, shift) {
				return "", false
			}
			if rest == "space" {
				if ctrl {
					rest = "@"
				} else {
					rest = " "
				}
			}
			if !namedKeys[rest] && utf8.RuneCountInString(rest) != 1 {
				return "", false
			}
			// Bubble Tea's Key has no Shift field: for rune input (KeyRunes) it
			// writes the rune verbatim, so Shift+A is emitted as "A", never
			// "shift+a". Only dedicated KeyShift*/KeyCtrlShift* named KeyTypes
			// spell "shift+", and those are already gated by the named-key guard
			// above. Reject shift on a plain rune so the binding is not installed
			// under a spelling Bubble Tea cannot emit (#4040).
			if shift && !namedKeys[rest] {
				return "", false
			}
			var b strings.Builder
			if alt {
				b.WriteString("alt+")
			}
			if ctrl {
				b.WriteString("ctrl+")
			}
			if shift {
				b.WriteString("shift+")
			}
			b.WriteString(rest)
			return b.String(), true
		}
		if rest == "" {
			return "", false
		}
	}
}

// IsDeadShiftRuneSpec reports whether s is a shift+-bearing plain-rune key spec
// that normalizeKeySpec rejects because Bubble Tea can never emit it: the Key
// struct has no Shift field, so for rune input (KeyRunes) it writes the rune
// verbatim — Shift+A is emitted as "A", never "shift+a" — and only the
// dedicated KeyShift*/KeyCtrlShift* named KeyTypes spell "shift+". The load
// path warns and skips these (#4599, "warn now, reject later") so a config
// that already contains one upgrades without refusing to start over a binding
// that was already inert; the write path (`af config set keys`, via
// ValidateOverrides) still rejects a NEW one. The predicate mirrors
// normalizeKeySpec's guard order so it returns true only for the exact case
// the shift guard catches, not for the unrelated rejections around it (an
// unsupported named-key combo like shift+space, a malformed spec like "qq", or
// a reachable spec like "ctrl+a" or "shift+up").
func IsDeadShiftRuneSpec(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return false
	}
	rest := s
	var ctrl, alt, shift bool
	for {
		switch {
		case strings.HasPrefix(rest, "ctrl+"):
			if ctrl {
				return false
			}
			ctrl = true
			rest = rest[len("ctrl+"):]
		case strings.HasPrefix(rest, "alt+"):
			if alt {
				return false
			}
			alt = true
			rest = rest[len("alt+"):]
		case strings.HasPrefix(rest, "shift+"):
			if shift {
				return false
			}
			shift = true
			rest = rest[len("shift+"):]
		default:
			if namedKeys[rest] && !namedKeyModifiersSupported(rest, ctrl, shift) {
				return false
			}
			if rest == "space" {
				if ctrl {
					rest = "@"
				} else {
					rest = " "
				}
			}
			if !namedKeys[rest] && utf8.RuneCountInString(rest) != 1 {
				return false
			}
			return shift && !namedKeys[rest]
		}
		if rest == "" {
			return false
		}
	}
}

// Mirrors the modified KeyTypes in Bubble Tea v1's key.go. The table test
// checks every namedKeys entry and modifier combination against Key.String.
func namedKeyModifiersSupported(name string, ctrl, shift bool) bool {
	if !ctrl && !shift {
		return true
	}
	switch name {
	case "up", "down", "left", "right", "home", "end":
		return true
	case "pgup", "pgdown", "space":
		return !shift
	case "tab":
		return !ctrl
	default:
		return false
	}
}
