package ui

import (
	"math"
	"slices"
	"strings"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
	"github.com/sachiniyer/agent-factory/ui/tree"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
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
	keys.KeySetAccount, keys.KeyCancelName,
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

// newInstanceOptions returns the naming-form hints with each optional field's slot
// reading "… ✓" once that field holds a non-default value: "initial prompt ✓" once
// the pending prompt holds text (#1936), "backend ✓" once a backend other than the
// repo default is picked (#1933), "account ✓" once the create is scoped to a
// registered account rather than the ambient identity (#3844). Every one of those
// overlays is modal, so the status bar is the only surface that can tell the user
// what is attached before they press Enter.
func (m *Menu) newInstanceOptions() []keys.KeyName {
	if !m.namingHasPrompt && !m.namingHasBackend && !m.namingHasAccount {
		return newInstanceMenuOptions
	}
	opts := make([]keys.KeyName, len(newInstanceMenuOptions))
	copy(opts, newInstanceMenuOptions)
	for i, name := range opts {
		if name == keys.KeySetPrompt && m.namingHasPrompt {
			opts[i] = keys.KeyEditPrompt
		}
		if name == keys.KeySetBackend && m.namingHasBackend {
			opts[i] = keys.KeyEditBackend
		}
		if name == keys.KeySetAccount && m.namingHasAccount {
			opts[i] = keys.KeyEditAccount
		}
	}
	return opts
}

// SetNamingHasPrompt records whether the session being named carries a
// non-empty initial prompt, and rebuilds the hints if that changed.
func (m *Menu) SetNamingHasPrompt(has bool) {
	if m.namingHasPrompt == has {
		return
	}
	m.namingHasPrompt = has
	m.updateOptions()
}

// SetNamingBackend records whether the session being named carries an explicitly
// picked backend (rather than the repo default), and rebuilds the hints if that
// changed. Same purpose as SetNamingHasPrompt: the picker is modal, so the bar is
// the only confirmation that the create is going somewhere other than the default
// (#1933).
func (m *Menu) SetNamingBackend(picked bool) {
	if m.namingHasBackend == picked {
		return
	}
	m.namingHasBackend = picked
	m.updateOptions()
}

// SetNamingAccount records whether the session being named is scoped to a
// registered credential account (rather than the ambient identity), and rebuilds
// the hints if that changed. Same purpose as the two above, and the stakes are
// higher: the account field decides WHICH identity's quota the session spends,
// and its picker is modal, so this bar is the only thing that says so before
// Enter (#3844).
func (m *Menu) SetNamingAccount(picked bool) {
	if m.namingHasAccount == picked {
		return
	}
	m.namingHasAccount = picked
	m.updateOptions()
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

func (m *Menu) setPaneFocusOptions() {
	// Action group: enter interacts in-pane / o attaches full-screen (#1089),
	// and scroll acts on this pane's binding.
	actionGroup := []keys.KeyName{keys.KeyEnter, keys.KeyAttach}
	if m.scrollAvailable {
		actionGroup = append(actionGroup, keys.KeyShiftUp, keys.KeyShiftDown)
	}
	var focusGroup []keys.KeyName
	if m.paneCycleAvailable {
		focusGroup = []keys.KeyName{keys.KeyPanePrev, keys.KeyPaneNext}
	}
	paneGroup := []keys.KeyName{keys.KeyOpenPane}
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

// centerStart is where centered content of the given size starts inside a
// box: lipgloss.Place(…, Center, …) computes left = gap - round(gap·0.5), and
// the hint zones must land on exactly the cells Place put the hints on.
func centerStart(box, content int) int {
	gap := box - content
	if gap <= 0 {
		return 0
	}
	return gap - int(math.Round(float64(gap)*0.5))
}

// hintDropOrder lists the options that may be dropped when the hint row is
// wider than the status bar, least valuable first; options in the same inner
// slice drop together, because half of a pair is not a hint anyone can act on.
// For the scroll pair that is now structural as well as editorial: the two
// render as one chip (hintPairs), so dropping one alone would leave a chip
// naming a key the row is no longer offering.
//
// The full instance row is wider than common terminals, so something has to go
// — and before this priority existed the CLAMP
// decided, silently cutting the RIGHT edge, i.e. `? help` and `q quit` first:
// exactly the hints a lost user needs (#1083 play-test). New, help and quit
// remain visible. Delete sheds only below the minimum; `n new` is the tree-focus
// affordance, help/quit are the global escape hatches, and `D delete session` is the
// selected-instance affordance the containerized TUI driver uses to distinguish
// a real row cursor from the sticky single-instance display selection (#1174/#1422
// redo).
//
// The naming row used to be absent from this list because it was short. #1936
// added its initial-prompt hint, taking it from ~62 to ~78 cells — wide enough
// to overflow an 80-column bar once the bar has any padding, at which point the
// clamp would cut `esc cancel` off the right edge. So the prompt hint leads the
// list: it advertises an OPTIONAL field, and losing it costs a user far less
// than losing the way out of the form. Submit/change-program/cancel stay absent
// — those are the form's three load-bearing verbs.
//
// #1933's backend hint took the same row to 95 cells, so it sheds BEFORE the
// prompt hint — deliberately, and not because it matters less in the abstract.
// An 80-column bar can advertise exactly one of the two, #1936 committed that it
// would be the prompt (TestMenuNewInstanceDropsPromptHintBeforeTheWayOut pins the
// 80-column case), and taking an affordance away from users who already have it is
// worse than a new field arriving unadvertised at that one width. The field itself
// still works when its hint is shed, and the help overlay names every field
// at every width so the narrow case is not a dead end.
//
// #3844's account hint takes the row to 112 and sheds FIRST, by the same rule
// applied once more: it is the newest of the optional fields, so shedding it is
// the only drop that takes nothing away from a user who already had it.
var hintDropOrder = [][]keys.KeyName{
	{keys.KeySetAccount, keys.KeyEditAccount},
	{keys.KeySetBackend, keys.KeyEditBackend},
	{keys.KeySetPrompt, keys.KeyEditPrompt},
	// R rename tab is the newest affordance on the instance row, so it sheds
	// before every hint that already lived there — the same rule the
	// account/backend/prompt hints above follow: a new chip arriving
	// unadvertised at narrow widths costs less than evicting an affordance a
	// user already has. The key still works when its hint is shed, and the
	// help overlay names it at every width.
	{keys.KeyRenameTab},
	{keys.KeyShiftUp, keys.KeyShiftDown},
	// The tab-move pair sheds right after the scroll pair: it advertises a
	// convenience the other surfaces also carry, so a narrow bar loses nothing
	// the user cannot still reach — the roster keeps its order, and the
	// drag/CLI paths remain.
	{keys.KeyMoveTabLeft, keys.KeyMoveTabRight},
	{keys.KeyAttach},
	{keys.KeySearch},
	{keys.KeyHooks},
	{keys.KeyArchive},
	{keys.KeyRestore},
	{keys.KeyEnter},
	{keys.KeyTab},
	{keys.KeyPanePrev, keys.KeyPaneNext},
	{keys.KeyOpenPane, keys.KeySplitPane, keys.KeyHidePane},
	{keys.KeyJumpTab},
	{keys.KeyCloseTab},
	{keys.KeyNewTab},
	// The two usage-limit actions shed LAST, and only after everything else has
	// gone (#2085). They appear on one state — a session stuck at a provider
	// wall — and on that row they are the only hints that address why the user is
	// looking at it, so tab/pane discovery goes first and these two outlast it.
	// Handoff before retry: retry is the primary action, handoff its alternative.
	//
	// They are IN this list at all because they have to be. `c retry` used
	// to be absent, which read as "never drop it" but actually meant the row had
	// no give left once everything below it was gone — so at ~45 cells it rendered
	// 48 cells into the bar and the exact-rect clamp cut the RIGHT edge, taking
	// `? help` and `q quit` with it. That is precisely the failure #1083 built
	// this priority list to prevent, re-entered through the one row the list did
	// not cover. Being droppable-last keeps them through every width where they
	// fit and lets the row degrade honestly below that, instead of overflowing.
	//
	// Why not shed help/quit instead, to keep retry/handoff at any width: the
	// floor forbids it. new+delete+help+quit is 42 cells; adding retry+handoff
	// needs 71. Below ~71 something in that set must go, and #1083 settled which
	// — help and quit are the escape hatches a lost user needs most, and they are
	// deliberately absent from this list entirely.
	{keys.KeyHandoff},
	{keys.KeyLimitRetry},
	// `!` sheds with the state verbs, just ahead of the destructive floor: on
	// the attention row it is the only hint that answers why the row is marked
	// (#8449 TP-1), and the shed only takes the advertisement — the verb and
	// the mark both still work.
	{keys.KeyDismissAttention},
	// Below the 42-cell minimum, keep new/help/quit visible; the full
	// Delete session label remains available in general help.
	{keys.KeyKill},
}

// restingHintDropOrder is the compact resting-row menu's shed order (#4755
// review): `r restore` is the one verb that row exists to offer, so it sheds
// LAST — after delete, the conditional handoff retry, and `s open pane`
// (#5260). The pane hint is a Lost/Dead row's second verb — the diagnostic
// surface that row alone keeps — so it outlives everything except restore;
// on an archived row it is not offered at all and this slot is a no-op. The
// shared order above serves the live row, where restore is an early shed and
// delete the last; applied to the resting menu it hid the primary hint at
// realistic widths while keeping `D`. n/?/q stay the undroppable floor, as
// everywhere.
var restingHintDropOrder = [][]keys.KeyName{
	{keys.KeyKill},
	{keys.KeyLimitRetry},
	{keys.KeyOpenPane},
	{keys.KeyRestore},
}

func (m *Menu) String() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	if m.statusText != "" {
		line := menuStyle.Render(fitLine(m.statusText, m.width))
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, line)
	}

	// Keep context-specific hints within the bar width, dropping options
	// in priority order and re-render. Whatever still doesn't fit after the
	// drop list is exhausted is clamped by the status bar as before.
	drop := make(map[keys.KeyName]bool)
	line, spans := m.renderHints(drop)
	for _, ks := range m.dropOrder {
		if lipgloss.Width(line) <= m.width {
			break
		}
		for _, k := range ks {
			drop[k] = true
		}
		line, spans = m.renderHints(drop)
	}

	// Interactive mode hides the rail, so the bar carries the fleet attention
	// count the Sessions header otherwise owns (#8449 TP-4) — the web's drawer
	// count, in the same words. It lives inside whatever cells the hints left;
	// it never crowds the escape hatch it trails.
	if m.interactive && m.attentionCount > 0 {
		if avail := m.width - lipgloss.Width(line); avail > 0 {
			line += attentionMenuStyle.Render(
				runewidth.Truncate(attentionCountSuffix(m.attentionCount), avail, ""))
		}
	}

	// Register a click zone per surviving hint (#1024 R4), on the exact
	// cells lipgloss.Place is about to center the row onto.
	if m.zones != nil {
		x0 := m.origin.X + centerStart(m.width, lipgloss.Width(line))
		y := m.origin.Y + centerStart(m.height, 1)
		for _, span := range spans {
			m.zones.Register(zones.StatusHint(span.key),
				layout.Rect{X: x0 + span.x, Y: y, W: span.w, H: 1})
		}
	}

	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, line)
}

// hintSpan is one rendered hint's horizontal extent within the (un-centered)
// hint row: x is the printable-cell offset where its key text starts, w spans
// through the end of its description. key is the binding's primary key
// string — the StatusHint zone id payload, i.e. what a click "presses".
type hintSpan struct {
	key  string
	x, w int
}

// hintPairs are adjacent options the row renders as ONE chip, keyed by the
// leading option. Both bindings in a pair carry the identical description, so
// printing each on its own spent 44 cells saying one thing twice —
// `ctrl+u scroll pane · ctrl+d scroll pane` — in a row that sheds hints by
// width (#2580). The chip is `ctrl+u/ctrl+d scroll pane`, the form the help
// overlay already uses for this pair.
//
// The glyphs come from the effective bindings rather than a pinned helpLabel:
// helpLabel covers only the DEFAULT binding by design, so a [keys] rebind of
// scroll_up would have shown a label naming a key that no longer scrolls.
var hintPairs = map[keys.KeyName]keys.KeyName{
	keys.KeyShiftUp:     keys.KeyShiftDown,
	keys.KeyMoveTabLeft: keys.KeyMoveTabRight,
}

// renderHints renders the option row, skipping dropped options, and reports
// each rendered hint's cell extent for the click zones. Separators follow
// group membership of the options actually rendered: a middle dot within a
// group, a vertical bar between groups.
func (m *Menu) renderHints(drop map[keys.KeyName]bool) (string, []hintSpan) {
	groupOf := func(i int) int {
		for gi, g := range m.groups {
			if i >= g.start && i < g.end {
				return gi
			}
		}
		return -1
	}

	var s strings.Builder
	var spans []hintSpan
	col := 0
	write := func(chunk string) {
		s.WriteString(chunk)
		col += lipgloss.Width(chunk)
	}
	prevGroup := -1
	first := true
	skip := -1
	for i, k := range m.options {
		if drop[k] || i == skip {
			continue
		}
		binding := keys.GlobalKeyBindings[k]

		// A fully-suppressed binding advertises a key no press can hit — its
		// Help().Key is "" once keys.buildMaps shrinks its active keys to zero
		// (an override taking the action's only default, #1461). Render nothing
		// rather than an empty-glyph chip; a surviving partner, if any, falls
		// through to a normal single-key hint below. This mirrors appendHintSpan,
		// which already registers no click zone for a zero-key binding.
		if len(binding.Keys()) == 0 {
			continue
		}

		// A pair collapses only when its partner is the very next option, still
		// rendered, still pressable, and in the same group — otherwise the chip
		// would claim a key the row is not actually offering (or collapse over
		// an empty partner glyph, leaving a dangling slash).
		partner, paired := hintPairs[k]
		if paired {
			paired = i+1 < len(m.options) && m.options[i+1] == partner &&
				!drop[partner] && groupOf(i) == groupOf(i+1) &&
				len(keys.GlobalKeyBindings[partner].Keys()) > 0
		}

		var (
			localActionStyle = actionGroupStyle
			localKeyStyle    = keyStyle
			localDescStyle   = descStyle
		)
		if m.keyDown == k {
			localActionStyle = localActionStyle.Underline(true)
			localKeyStyle = localKeyStyle.Underline(true)
			localDescStyle = localDescStyle.Underline(true)
		}

		group := groupOf(i)
		inActionGroup := group >= 0 && m.groups[group].isAction

		if !first {
			if group != prevGroup {
				write(sepStyle.Render(verticalSeparator))
			} else {
				write(sepStyle.Render(separator))
			}
		}
		first = false
		prevGroup = group

		keyText, descText := localKeyStyle, localDescStyle
		if inActionGroup {
			keyText, descText = localActionStyle, localActionStyle
		}

		start := col
		if paired {
			// Each key claims the cells of its OWN glyph, so collapsing the pair
			// costs neither of them its click target and a click still presses
			// the key printed under the pointer. The shared description belongs
			// to both and is claimed by neither.
			partnerBinding := keys.GlobalKeyBindings[partner]
			write(keyText.Render(binding.Help().Key))
			spans = appendHintSpan(spans, binding, start, col-start)
			write(keyText.Render("/"))
			partnerStart := col
			write(keyText.Render(partnerBinding.Help().Key))
			spans = appendHintSpan(spans, partnerBinding, partnerStart, col-partnerStart)
			write(" ")
			write(descText.Render(binding.Help().Desc))
			skip = i + 1
			continue
		}

		write(keyText.Render(binding.Help().Key))
		write(" ")
		write(descText.Render(binding.Help().Desc))
		// KeyJumpTab's "1-9" chip names nine keys, not one action — it gets
		// no click zone. Everything else is clickable by its primary key.
		if k != keys.KeyJumpTab {
			spans = appendHintSpan(spans, binding, start, col-start)
		}
	}

	return menuStyle.Render(s.String()), spans
}

// appendHintSpan records a clickable extent for a binding, keyed by its primary
// key string — what a click on those cells "presses". A binding with no keys
// registers nothing rather than a zone that presses "".
func appendHintSpan(spans []hintSpan, binding key.Binding, x, w int) []hintSpan {
	bkeys := binding.Keys()
	if len(bkeys) == 0 {
		return spans
	}
	return append(spans, hintSpan{key: bkeys[0], x: x, w: w})
}
