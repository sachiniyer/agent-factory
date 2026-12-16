package ui

import (
	"slices"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
	"github.com/sachiniyer/agent-factory/ui/tree"

	"github.com/charmbracelet/lipgloss"
)

var keyStyle = lipgloss.NewStyle().Foreground(activeTheme.Ink)

var descStyle = lipgloss.NewStyle().Foreground(activeTheme.Ink)

var sepStyle = lipgloss.NewStyle().Foreground(activeTheme.Border)

var actionGroupStyle = lipgloss.NewStyle().Foreground(activeTheme.Ink)

// Hints and action groups use the same middle-dot separator. Its three-cell
// width preserves the existing width-based shedding and pointer geometry.
var separator = " · "
var verticalSeparator = separator

var menuStyle = lipgloss.NewStyle().
	Foreground(activeTheme.Ink)

// MenuState represents different states the menu can be in
type MenuState int

const (
	StateDefault MenuState = iota
	StateEmpty
	StateNewInstance
)

// menuGroup defines a contiguous range of menu options that belong together.
type menuGroup struct {
	start    int
	end      int
	isAction bool // whether this group should render with actionGroupStyle
}

type Menu struct {
	options       []keys.KeyName
	groups        []menuGroup
	height, width int
	state         MenuState
	instance      *session.Instance

	// openPaneTarget is the instance the selection-scoped `s` open-pane verb
	// actually resolves — i.e. the store's selected instance (handleOpenPane in
	// app/handle_panes.go reads m.store.GetSelectedInstance, not m.instance).
	// It is kept separate from m.instance, which is the tree's row-scoped target
	// fed by sidebar.RowVerbTarget: on a section header RowVerbTarget returns nil
	// for a LIVE binding (headers carry no live-row verbs and the panes
	// legitimately keep showing that selection), but the store retains the
	// selection and `s` still opens or focuses it. Gating the pane-focus `s`
	// hint on m.instance alone would therefore hide a working affordance after
	// ordinary navigation (cursor resting on a header with a live session still
	// selected); this field carries the store-selection availability the hint
	// needs. A nil value (cold start, #1099) hides `s`, matching the cold-start
	// honesty fix.
	openPaneTarget *session.Instance

	// dropOrder is the hint-shedding priority String() applies when the row
	// is wider than the bar. Every option set uses the shared hintDropOrder
	// except the compact resting-row menu, whose primary verb (restore) must
	// shed last rather than in the live row's position (#4755 review).
	dropOrder [][]keys.KeyName

	// focusRegion is the focus-ring region the hints are rendered for
	// (layout.RegionTree / RegionAutomations / a layout.PaneRegion id). The
	// status bar is context-sensitive per RFC §2.1: hints follow focus, so the
	// automations strip advertises its manager keys, a focused pane its pane
	// verbs, while the tree shows the session actions.
	focusRegion string

	// interactive: every keystroke is forwarding into the focused pane's
	// terminal (#1089, RFC §2.3), so the bar shows only the escape hatch.
	interactive bool
	// attentionCount is the fleet's live rows carrying an attention request
	// (#8449 TP-4). It is fed by the app on every layout sync — in interactive
	// mode the rail is hidden, so the bar carries the web's drawer count.
	attentionCount int
	// scrollAvailable says the current pane action target has truthful AF-owned
	// history. Child-owned/unknown terminals hide Ctrl-U/Ctrl-D instead of
	// advertising a capture-pane view of the wrong buffer.
	scrollAvailable bool

	// splitPaneAvailable is true only while there is an active preview that
	// `S` can commit as another pane. Without that preview the key no-ops, so
	// the footer must not advertise it (#1419).
	splitPaneAvailable bool
	// paneCycleAvailable is true only while a SECOND visible pane exists for
	// ←/→ to move focus to. focusAdjacentPane returns early below two visible
	// panes, so with one open the pair is inert and advertising it is a lie.
	paneCycleAvailable bool
	// projectRowsAvailable is true only while the Projects section has a row
	// under its cursor. Enter and `D` there are row-scoped — SelectedProject
	// reports false with none, and handleProjectsFocus consumes both as no-ops
	// — so an empty section must advertise neither.
	projectRowsAvailable bool
	// statusText temporarily replaces key hints with a plain status row. Used
	// for pointer gestures that need feedback but should not advertise
	// clickable key zones while the gesture is in flight.
	statusText string

	// namingHasPrompt is true while the session being named carries a non-empty
	// initial prompt (#1936), which swaps the naming form's prompt hint to its
	// "✓" variant. Only meaningful in StateNewInstance.
	namingHasPrompt bool
	// namingHasBackend: the session being named has an explicitly picked backend
	// (#1933), so the backend hint renders its "✓" variant. Only meaningful in
	// StateNewInstance. False for the repo default, which is not a choice the user
	// needs confirmed — it is what every create did before the field existed.
	namingHasBackend bool
	// namingHasAccount: the session being named is scoped to one of the agent's
	// registered credential accounts (#3844), so the account hint renders its "✓"
	// variant. Only meaningful in StateNewInstance. False for the ambient
	// identity, which is what every create did before the field existed.
	namingHasAccount bool
	// namingInPlace: the session being named will run in the project's own
	// checkout rather than a new worktree (#8449), so the checkout hint renders
	// its "✓" variant. Only meaningful in StateNewInstance. False is a new
	// worktree, which is what every create did before the toggle existed.
	namingInPlace bool

	// keyDown is the key which is pressed. The default is -1.
	keyDown keys.KeyName

	// zones is the shared mouse hit-test registry (#1024 R4); String()
	// registers a clickable rect per rendered hint every frame. origin is the
	// menu's top-left on screen (the status-bar rect, via SetOrigin), since
	// the registry works in absolute cells.
	zones  *zones.Registry
	origin layout.Point
}

var defaultMenuOptions = []keys.KeyName{keys.KeyNew, keys.KeySearch, keys.KeyHelp, keys.KeyQuit}

// newInstanceMenuOptions are the naming-form hints. The third, fourth and fifth
// slots are the form's optional fields — the initial prompt (#1936), the backend
// (#1933) and the account (#3844) — and each swaps its verb once the field holds
// a non-default value; newInstanceOptions picks the variants, mirroring the
// archive/restore swap in addInstanceOptions.
var newInstanceMenuOptions = []keys.KeyName{
	keys.KeySubmitName, keys.KeyChangeProgram, keys.KeySetPrompt, keys.KeySetBackend,
	keys.KeySetAccount, keys.KeySetInPlace, keys.KeyCancelName,
}

// automationsMenuOptions are the status-bar hints while the in-rail
// automations section has focus: Enter opens the task manager overlay (which
// renders its own detailed key line), so the bar shows the manage verb plus
// the cross-region ones.
var automationsMenuOptions = []keys.KeyName{
	keys.KeyManageAutomations, keys.KeyTab, keys.KeyHooks, keys.KeyHelp, keys.KeyQuit,
}

// projectsMenuOptions are the status-bar hints while the bottom Projects section
// has focus (#1620): the section is a captive vim-style list, so the bar
// advertises exactly the keys that DO something there — Enter switches to the
// cursor's project and `/` opens search — plus the cross-region focus/help/quit.
// Every other key is a no-op in handleProjectsFocus, so listing the instance
// verbs here (as the pre-#1620 fall-through footer did) would advertise keys that
// do nothing.
var projectsMenuOptions = []keys.KeyName{
	keys.KeySwitchProjectRow, keys.KeySearch, keys.KeyDeleteProject, keys.KeyTab, keys.KeyHelp, keys.KeyQuit,
}

// projectsRowVerbs are the entries of projectsMenuOptions that act on the
// CURSOR'S ROW, so an empty section can offer neither.
var projectsRowVerbs = []keys.KeyName{keys.KeySwitchProjectRow, keys.KeyDeleteProject}

// projectsOptions drops the row-scoped verbs when the section has no rows. The
// comment above claims this set "advertises exactly the keys that DO something
// there" — that was only true with a row under the cursor.
func (m *Menu) projectsOptions() []keys.KeyName {
	if m.projectRowsAvailable {
		return projectsMenuOptions
	}
	opts := make([]keys.KeyName, 0, len(projectsMenuOptions))
	for _, k := range projectsMenuOptions {
		if slices.Contains(projectsRowVerbs, k) {
			continue
		}
		opts = append(opts, k)
	}
	return opts
}

// interactiveMenuOptions is the whole bar while interactive (#1089, RFC
// §2.3): every other key — including these hints' own letters — forwards to
// the pane's terminal, so advertising anything else would be a lie.
var interactiveMenuOptions = []keys.KeyName{keys.KeyExitInteractive}

func NewMenu() *Menu {
	m := &Menu{
		options: defaultMenuOptions,
		state:   StateEmpty,
		keyDown: -1,
	}
	m.updateOptions()
	return m
}

func (m *Menu) Keydown(name keys.KeyName) {
	m.keyDown = name
}

func (m *Menu) ClearKeydownIfMatch(name keys.KeyName) {
	if m.keyDown == name {
		m.keyDown = -1
	}
}

// SetState updates the menu state and options accordingly
func (m *Menu) SetState(state MenuState) {
	m.state = state
	m.updateOptions()
}

// SetInstance updates the current instance and refreshes menu options
func (m *Menu) SetInstance(instance *session.Instance) {
	m.instance = instance
	// Only change the state if we're not in a special state (NewInstance or Prompt)
	if m.state != StateNewInstance {
		if m.instance != nil {
			m.state = StateDefault
		} else {
			m.state = StateEmpty
		}
	}
	m.updateOptions()
}

// SetOpenPaneTarget feeds the instance the selection-scoped `s` open-pane verb
// resolves — the store's selected instance — kept separate from the tree's
// row-scoped target (m.instance, fed by sidebar.RowVerbTarget). The two diverge
// while the cursor rests on a section header with a live binding, where
// RowVerbTarget returns nil but the store keeps the selection and `s` still opens
// it; the pane-focus `s` hint follows this field so it never hides a working
// affordance after ordinary navigation.
func (m *Menu) SetOpenPaneTarget(inst *session.Instance) {
	m.openPaneTarget = inst
	m.updateOptions()
}

// SetFocusRegion switches the hints to the given focus-ring region (a
// layout.Region* id). The status bar is context-sensitive per focus (#1024
// PR 4): the automations strip gets its own option set; the tree and
// workspace share the instance/default sets driven by SetInstance.
func (m *Menu) SetFocusRegion(region string) {
	m.focusRegion = region
	m.updateOptions()
}

// SetInteractive switches the hints to (or back from) interactive mode: only
// the Ctrl-] escape hatch shows while keystrokes forward to the pane (#1089).
func (m *Menu) SetInteractive(on bool) {
	m.interactive = on
	m.updateOptions()
}

// SetAttentionCount feeds the interactive-mode "· N need attention" suffix
// (#8449 TP-4): the number of live rows whose attention mark paints — the
// same AttentionShown predicate the Sessions header counts with. It changes
// no options, so it skips updateOptions — the suffix is read at render time.
func (m *Menu) SetAttentionCount(n int) {
	m.attentionCount = n
}

// SetScrollAvailable controls whether pane/instance options advertise the AF
// pane scroll keys. The key binding remains global; its controller is also a
// no-op for child/unknown owners, so menu and behavior share the same truth.
func (m *Menu) SetScrollAvailable(available bool) {
	if m.scrollAvailable == available {
		return
	}
	m.scrollAvailable = available
	m.updateOptions()
}

// SetSplitPaneAvailable controls whether the split-pane commit key is
// advertised. The key is still globally bound; this only keeps the footer
// honest when no preview exists to commit (#1419).
func (m *Menu) SetSplitPaneAvailable(available bool) {
	m.splitPaneAvailable = available
	m.updateOptions()
}

// SetPaneCycleAvailable controls whether the focused-pane hints advertise the
// ←/→ pane-focus pair. Like the split-pane hint, the keys stay globally bound;
// this only keeps the footer honest when there is nowhere for them to move
// focus to.
func (m *Menu) SetPaneCycleAvailable(available bool) {
	if m.paneCycleAvailable == available {
		return
	}
	m.paneCycleAvailable = available
	m.updateOptions()
}

// SetProjectRowsAvailable controls whether the Projects hints advertise the
// row-scoped verbs (Enter switch, D delete). Both act on the cursor's row, so
// with no rows they are consumed as no-ops and must not be offered.
func (m *Menu) SetProjectRowsAvailable(available bool) {
	if m.projectRowsAvailable == available {
		return
	}
	m.projectRowsAvailable = available
	m.updateOptions()
}

// SetStatusText temporarily replaces the hint row with a centered status
// message. Empty restores the normal context-sensitive key hints.
func (m *Menu) SetStatusText(text string) {
	m.statusText = text
}

// updateOptions updates the menu options based on current state, focus
// region, and instance
func (m *Menu) updateOptions() {
	m.dropOrder = hintDropOrder
	// Interactive mode outranks everything: the terminal owns the keyboard,
	// the bar owns nothing but the way out.
	if m.interactive {
		m.options = interactiveMenuOptions
		m.groups = []menuGroup{
			{start: 0, end: len(interactiveMenuOptions), isAction: true},
		}
		return
	}
	// The automations strip owns the hints while focused, regardless of the
	// selected instance — except during naming, whose submit/change-program
	// hints must always win (the form has the keyboard).
	if m.focusRegion == layout.RegionAutomations && m.state != StateNewInstance {
		m.options = automationsMenuOptions
		m.groups = []menuGroup{
			{start: 0, end: 1, isAction: true},
			{start: 1, end: len(automationsMenuOptions), isAction: false},
		}
		return
	}
	// The bottom Projects section owns the hints while focused (#1620), mirroring
	// the automations branch: Enter switch / `/` search are its actions, the rest
	// is cross-region chrome. Naming's submit/change-program hints still win.
	if m.focusRegion == layout.RegionProjects && m.state != StateNewInstance {
		m.options = m.projectsOptions()
		actionEnd := 0
		if m.projectRowsAvailable {
			actionEnd = 2
		}
		m.groups = []menuGroup{
			{start: 0, end: actionEnd, isAction: true},
			{start: actionEnd, end: len(m.options), isAction: false},
		}
		return
	}
	// A focused workspace pane advertises its own verbs (#1088):
	// attach/scroll on its binding, open another pane, hide this one. Same
	// naming-flow exception as the strip.
	if layout.IsPaneRegion(m.focusRegion) && m.state != StateNewInstance {
		m.setPaneFocusOptions()
		return
	}
	switch m.state {
	case StateEmpty:
		m.options = defaultMenuOptions
		// Groups: creation (n) | search (/) | system (?, q)
		m.groups = []menuGroup{
			{start: 0, end: 1, isAction: true},
			{start: 1, end: 2, isAction: false},
			{start: 2, end: 4, isAction: false},
		}
	case StateDefault:
		if m.instance != nil {
			// When there is an instance, show that instance's options
			m.addInstanceOptions()
		} else {
			// When there is no instance, show the empty state
			m.options = defaultMenuOptions
			m.groups = []menuGroup{
				{start: 0, end: 1, isAction: true},
				{start: 1, end: 2, isAction: false},
				{start: 2, end: 4, isAction: false},
			}
		}
	case StateNewInstance:
		m.options = m.newInstanceOptions()
		m.groups = []menuGroup{
			{start: 0, end: len(newInstanceMenuOptions), isAction: true},
		}
	}
}

func (m *Menu) addInstanceOptions() {
	// Archive/restore and explicit teardown are separate capabilities. A retained
	// startup-unknown row cannot safely reuse its runtime binding, but its stable
	// record must still expose Kill so the user can remove it.
	lifecycleAction := session.LifecycleActionNone
	canKill := false
	canRetryHandoff := false
	if m.instance != nil {
		lifecycleAction = m.instance.LifecycleAction()
		canKill = m.instance.CanKill()
		// The `c` key resolves a pending handoff delivery either way it can go —
		// resend or mark-delivered — so the bar advertises it for a confirmable
		// row too (#4429). Pressing it there opens the resolve picker, which is
		// where the verb is named.
		canRetryHandoff = m.instance.CanRetryPendingManualAccountSwapDelivery() ||
			m.instance.CanRetryPendingHandoffMissionDelivery() ||
			m.instance.CanConfirmPendingHandoffDelivery() ||
			m.instance.CanConfirmPendingAccountSwapDelivery()
	}
	if lifecycleAction == session.LifecycleActionNone && !canRetryHandoff {
		m.options = []keys.KeyName{keys.KeyNew}
		if canKill {
			m.options = append(m.options, keys.KeyKill)
		}
		// Dismiss attention (#8449 TP-1): the compact None path runs for
		// rows the mark still paints on — unreachable, startup-unknown, and
		// mid create/replace/respawn/restore — so the `!` hint must appear
		// here too, mirroring the full-path gate below. IsTearingDown is
		// excluded because a teardown row (OpKilling/OpArchiving) also lands
		// here, and the dismiss handler refuses it with "is being deleted".
		if m.instance != nil && tree.AttentionShown(m.instance) && !m.instance.IsTearingDown() {
			m.options = append(m.options, keys.KeyDismissAttention)
		}
		m.options = append(m.options, keys.KeyHelp, keys.KeyQuit)
		m.groups = []menuGroup{
			{start: 0, end: len(m.options), isAction: false},
		}
		return
	}

	// A resting (Archived/Lost/Dead) row has no live surface: nothing to attach
	// to, no tab roster the TUI may edit. Feeding it the full instance menu
	// advertises verbs that cannot run — and worse, the width drop order sheds
	// `r restore` long before those dead verbs (`t`, `w`, `1-9`), so at a real
	// bar width the footer lies both ways (#4755). Give it its own compact
	// menu: the lifecycle verbs a resting row can actually take plus the global
	// keys. `c` still advertises for a pending handoff delivery that outlived
	// its session — retry/confirm remain meaningful there.
	if lifecycleAction == session.LifecycleActionRestore {
		m.options = []keys.KeyName{keys.KeyNew}
		if canKill {
			m.options = append(m.options, keys.KeyKill)
		}
		m.options = append(m.options, keys.KeyRestore)
		if canRetryHandoff {
			m.options = append(m.options, keys.KeyLimitRetry)
		}
		// Only an archived row owns no pane surface — pruneDeadPanes closes
		// its panes on sight. A Lost/Dead row still has one: ui/tab_pane.go
		// renders its fallback content, and handleOpenPane's only refusals
		// (a nil binding, an in-flight op) cannot hold on a settled resting
		// row — so `s` works there and the footer must say so (#5260).
		if !m.instance.IsArchived() {
			m.options = append(m.options, keys.KeyOpenPane)
		}
		m.options = append(m.options, keys.KeyHelp, keys.KeyQuit)
		m.groups = []menuGroup{
			{start: 0, end: len(m.options), isAction: false},
		}
		// On this row restore IS the verb — it sheds last, after the
		// destructive and conditional neighbors, so the bar keeps naming it
		// through the supported widths instead of repeating the lie that
		// hid it (review on #4755).
		m.dropOrder = restingHintDropOrder
		return
	}

	// Instance management group for a live row (`a` archives it; the resting
	// row's `r` restore key is handled by the compact menu above, #1605/#4755).
	mgmtGroup := []keys.KeyName{keys.KeyNew}
	if canKill {
		mgmtGroup = append(mgmtGroup, keys.KeyKill)
	}
	if lifecycleAction == session.LifecycleActionArchive {
		mgmtGroup = append(mgmtGroup, keys.KeyArchive)
	}

	// Action group: enter interacts in-pane, o attaches full-screen (#1089).
	actionGroup := []keys.KeyName{keys.KeyEnter, keys.KeyAttach}

	// Navigation group: agent and terminal tabs use the same scroll controller,
	// but only an authoritative host-history owner can honor these keys.
	if m.scrollAvailable {
		actionGroup = append(actionGroup, keys.KeyShiftUp)
		actionGroup = append(actionGroup, keys.KeyShiftDown)
	}

	// Retry (#1146): advertised for a usage-limit wall or an inspected account or
	// agent handoff whose mission submission could not be confirmed. All re-enter
	// the same durable recovery transaction; normal sessions keep the hint hidden.
	// Not while an operation owns the session (#2997): a resume already in flight
	// keeps the row LiveLimitReached by design — the fence preserves liveness — so
	// LimitReached() alone would keep advertising `c` for a retry that
	// RuntimeActionResumeLimit then refuses as busy.
	if m.instance != nil && ((m.instance.LimitReached() && m.instance.GetInFlightOp() == session.OpNone) || canRetryHandoff) {
		actionGroup = append(actionGroup, keys.KeyLimitRetry)
		// Handoff (#2013) is the OTHER answer to a limit wall: `c` waits for this
		// agent's window to reset, `H` continues the work under a different one.
		// They are only useful together, so the bar advertises them together.
		//
		// The key itself is not gated on the limit — handing a session over is
		// legitimate whenever an agent is stuck — but a limit is the case where a
		// user needs to be TOLD the option exists, and every other session keeps an
		// uncluttered bar.
		if m.instance.LimitReached() && m.instance.Capabilities().Handoff {
			actionGroup = append(actionGroup, keys.KeyHandoff)
		}
	}

	// Dismiss attention (#8449 TP-1): `!` retires the request the row shows —
	// the TUI's answer to the web's chip ×. It advertises exactly where the
	// mark paints (AttentionShown is the shared predicate), so the hint never
	// outlives the state it offers to clear.
	if m.instance != nil && tree.AttentionShown(m.instance) {
		actionGroup = append(actionGroup, keys.KeyDismissAttention)
	}

	// Tab group: create, close, rename, and number-jump (#930 PR 4). The tab
	// CYCLE key is gone — Tab now cycles the focus ring (#1024 PR 4); tabs are
	// reached via the tree, the 1-9 jump keys and the unbounded g prompt.
	// Backends without tab management block `t` (new tab) and `w` (close tab) —
	// those handlers reject them with an error — so only advertise the tab keys
	// that actually work: number-jump (#988). R joins the gated set for
	// consistency: a remote roster's agent tab refuses the rename, and the
	// handler still answers a web tab there without the hint.
	var tabGroup []keys.KeyName
	if m.instance == nil || m.instance.Capabilities().TabManagement {
		tabGroup = append(tabGroup, keys.KeyNewTab)
	}
	if m.instance == nil || m.instance.TabRosterMutable() {
		tabGroup = append(tabGroup, keys.KeyCloseTab, keys.KeyRenameTab)
	}
	// </> move the current tab within the roster (session.tab.reorder, #1813).
	// It shares `t`/`w`'s gates: the TUI only mutates rosters it keeps current,
	// and the snapshot's ReconcileTabsFromData skips non-TabManagement backends
	// (app/sync.go), so an off-box or archived row would advertise a move whose
	// result another client's reorder could silently diverge — or that the
	// daemon refuses outright to keep the archived roster intact for restore.
	// The hint exists only when a move does: the agent tab is pinned to slot 0,
	// so a second movable tab must be present before either direction can act.
	if m.instance != nil && m.instance.TabRosterMutable() && m.instance.TabCount() >= 3 {
		tabGroup = append(tabGroup, keys.KeyMoveTabLeft, keys.KeyMoveTabRight)
	}
	tabGroup = append(tabGroup, keys.KeyJumpTab)

	// Pane group (#1088/#1321): s opens the selected tab as a workspace pane
	// (or focuses its pane when already open); S commits a preview alongside
	// only while one exists (#1419).
	paneGroup := []keys.KeyName{keys.KeyOpenPane}
	if m.splitPaneAvailable {
		paneGroup = append(paneGroup, keys.KeySplitPane)
	}

	// System group: the focus-ring cycle plus help/quit.
	systemGroup := []keys.KeyName{keys.KeyTab, keys.KeyHelp, keys.KeyQuit}

	// Combine all groups and compute boundaries
	mgmtEnd := len(mgmtGroup)
	actionEnd := mgmtEnd + len(actionGroup)
	tabEnd := actionEnd + len(tabGroup)
	paneEnd := tabEnd + len(paneGroup)
	systemEnd := paneEnd + len(systemGroup)

	options := make([]keys.KeyName, 0, systemEnd)
	options = append(options, mgmtGroup...)
	options = append(options, actionGroup...)
	options = append(options, tabGroup...)
	options = append(options, paneGroup...)
	options = append(options, systemGroup...)

	m.options = options
	m.groups = []menuGroup{
		{start: 0, end: mgmtEnd, isAction: false},
		{start: mgmtEnd, end: actionEnd, isAction: true},
		{start: actionEnd, end: tabEnd, isAction: false},
		{start: tabEnd, end: paneEnd, isAction: false},
		{start: paneEnd, end: systemEnd, isAction: false},
	}
}

// openPaneAdvertised reports whether the pane-focus footer should advertise the
// `s` open-pane verb for the current selection. Unlike Enter/o/x — which act on
// the FOCUSED pane's own binding and degrade honestly even with no selection —
// `s` resolves the store's selected instance regardless of which region holds
// focus (handleOpenPane in app/handle_panes.go). On cold start the auto-opened
// pane never selects a sidebar row (#1099), so the selection is nil and `s`
// refuses "No session under the cursor" while the user is looking at a focused
// pane. Per the footer's honesty doctrine (#2935) the bar must not advertise a
// key that cannot fire from the state it is shown in, so the pane-focus pane
// group gates `s` on a resolvable, openable target.
//
// The predicate consults m.openPaneTarget — the instance `s` actually resolves
// (the store's selected instance) — NOT the tree's row-scoped m.instance. The
// two diverge while the cursor rests on a section header: RowVerbTarget (and so
// m.instance) returns nil for a LIVE binding there (headers carry no live-row
// verbs; the panes legitimately keep showing that selection), but the store
// retains the selection and `s` still opens or focuses it. Reading m.instance
// here would hide that working affordance after ordinary navigation, so the
// hint is gated on the store-selection availability instead.
//
// The LifecycleAction cases mirror addInstanceOptions — the single source of
// truth for whether the instance row advertises `s` — applied to the store's
// selection, so the two footers can never disagree about it: a live selection
// offers `s` (LifecycleAction Archive, the full menu path); a lost/dead resting
// selection offers it too (#5260, its fallback pane surface still renders); an
// archived selection does not (its tmux/worktree are torn down — pruneDeadPanes
// reaps any pane bound to it); and a selection with no lifecycle action
// (unreachable, startup-unknown, mid-op, id-less — the compact None menu) never
// did, because handleOpenPane fences an in-flight row and an unconfirmed binding
// has nothing sound to open.
func (m *Menu) openPaneAdvertised() bool {
	if m.openPaneTarget == nil {
		return false
	}
	switch m.openPaneTarget.LifecycleAction() {
	case session.LifecycleActionNone:
		return false
	case session.LifecycleActionRestore:
		return !m.openPaneTarget.IsArchived()
	default:
		return true
	}
}

func (m *Menu) setPaneFocusOptions() {
	// Action group: enter interacts in-pane / o attaches full-screen (#1089),
	// and scroll acts on this pane's binding. These act on the focused pane's
	// OWN binding, so they stay honest even when no sidebar selection exists.
	actionGroup := []keys.KeyName{keys.KeyEnter, keys.KeyAttach}
	if m.scrollAvailable {
		actionGroup = append(actionGroup, keys.KeyShiftUp, keys.KeyShiftDown)
	}
	var focusGroup []keys.KeyName
	if m.paneCycleAvailable {
		focusGroup = []keys.KeyName{keys.KeyPanePrev, keys.KeyPaneNext}
	}
	// `s` reads the SELECTION (handleOpenPane), not the focused pane, so it is
	// gated on a resolvable target via openPaneAdvertised — leaving Enter/o/x,
	// which act on the pane itself, advertised unconditionally.
	var paneGroup []keys.KeyName
	if m.openPaneAdvertised() {
		paneGroup = append(paneGroup, keys.KeyOpenPane)
	}
	if m.splitPaneAvailable {
		paneGroup = append(paneGroup, keys.KeySplitPane)
	}
	paneGroup = append(paneGroup, keys.KeyHidePane)
	systemGroup := []keys.KeyName{keys.KeyTab, keys.KeyHelp, keys.KeyQuit}

	actionEnd := len(actionGroup)
	focusEnd := actionEnd + len(focusGroup)
	paneEnd := focusEnd + len(paneGroup)
	systemEnd := paneEnd + len(systemGroup)

	options := make([]keys.KeyName, 0, systemEnd)
	options = append(options, actionGroup...)
	options = append(options, focusGroup...)
	options = append(options, paneGroup...)
	options = append(options, systemGroup...)

	m.options = options
	m.groups = []menuGroup{
		{start: 0, end: actionEnd, isAction: true},
		{start: actionEnd, end: focusEnd, isAction: false},
		{start: focusEnd, end: paneEnd, isAction: false},
		{start: paneEnd, end: systemEnd, isAction: false},
	}
}

// SetSize sets the width of the window. The menu will be centered horizontally within this width.
func (m *Menu) SetSize(width, height int) {
	m.width = width
	m.height = height
}

// SetZoneRegistry wires the shared mouse hit-test registry (#1024 R4).
func (m *Menu) SetZoneRegistry(reg *zones.Registry) {
	m.zones = reg
}

// SetOrigin records the menu's top-left screen cell for zone registration.
func (m *Menu) SetOrigin(p layout.Point) {
	m.origin = p
}
