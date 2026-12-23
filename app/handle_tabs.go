package app

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// The per-instance tab hotkeys — new (t), close (w), and the 1-9 jump — split
// out of handle_actions.go to keep that file under the length limit (#1145).
// They share the pane layer's stable-id + focused-pane rules (#1884/#1885/#1886).

type newTabChoice struct {
	label string
	kind  session.TabKind
}

var newTabChoices = []newTabChoice{
	{label: "Terminal", kind: session.TabKindShell},
	{label: "VS Code (web UI)", kind: session.TabKindVSCode},
}

// errRenameTabFixedLabel is the one notice `R` raises for every tab it refuses:
// the agent tab always renders "Agent" and a shell tab always renders
// "Terminal" (session.TabKindRenameable / session.TabLabel), so a rename would
// write a Name nothing displays. One short sentence names the class — the
// refusal must read as an answer, not a dead key (#5280).
var errRenameTabFixedLabel = errors.New("Agent and Terminal tabs can't be renamed")

// tabPickerRefusal reports why `t` cannot run on selected, or nil when it may
// proceed — the TUI's front gate for the new-tab picker, shared by the
// pre-modal check and the post-submit recheck. TabSpawnBlocked covers the
// archived liveness, an in-flight teardown, and a pending account swap; the
// resting-liveness check covers the rest — a lost/dead row owns no runtime a
// tab could spawn into, and reads liveness rather than LifecycleAction so a
// fenced resting row (startup-unknown, mid-restore) is refused too (#4755
// review): a picker that could never submit never opens.
func tabPickerRefusal(selected *session.Instance) error {
	// The capability refusal outranks the resting one: an off-box backend
	// (docker/ssh/hook) can never take a tab — a restore changes nothing —
	// so it names the permanent reason, not the transient one (#4755 review).
	if !selected.Capabilities().TabManagement {
		return fmt.Errorf("only local sessions support new tabs — this session's workspace runs off-box (docker/ssh/remote), so there is no local worktree to spawn a tab in")
	}
	if err := selected.TabSpawnBlocked(); err != nil {
		return err
	}
	if selected.IsResting() {
		return fmt.Errorf("cannot add a tab to session %q while it is not running; restore it first (af sessions restore)", selected.Title)
	}
	return nil
}

// tabRosterRefusal is the notice a tab-roster verb — w/R/g/</>/s/1-9 — owes
// when it resolves no session to act on (#7700): the cursor's own row answers
// for itself — an archived row's roster is frozen for restore, the same
// refusal it gives when it IS the store's selection — and every other row (a
// section header, the rail separator, an empty rail) names the bare absence,
// matching handleKill's nil case (#5373). The verb names what the key does so
// the refusal reads as an answer, not a dead key.
func (m *home) tabRosterRefusal(verb string) error {
	if sel := m.sidebar.RowVerbTarget(); sel != nil {
		if sel.IsArchived() {
			return fmt.Errorf("cannot %s on archived session %q; restore it first (af sessions restore)", verb, sel.Title)
		}
		return fmt.Errorf("cannot %s on session %q while it is not running; restore it first (af sessions restore)", verb, sel.Title)
	}
	return errors.New("No session under the cursor")
}

// fencedRowNotice is the answer a row verb owes when the row it resolved is
// mid-operation (#7700): a teardown names itself, an adopted non-teardown op
// names itself (inFlightOpNotice, #7551), and anything else says busy — the
// same answers the lifecycle verbs already give for the same fences.
func fencedRowNotice(inst *session.Instance) error {
	if inst.IsTearingDown() {
		return fmt.Errorf("session '%s' is being deleted", inst.Title)
	}
	if notice := inFlightOpNotice(inst); notice != nil {
		return notice
	}
	return fmt.Errorf("session %q is busy; try again", inst.Title)
}

// showNewTabPicker opens the TUI's existing enum-selection overlay for `t`.
// Terminal and VS Code both need no further input, so they fit this small picker;
// process and web tabs still need a command or URL and remain on tab-create. The
// target identity is captured now because a background snapshot can arrive
// while the modal owns the keyboard and may replace the instance pointer or
// reuse its display title.
func (m *home) showNewTabPicker() (tea.Model, tea.Cmd) {
	// Gated on workspace focus, exactly as the rename prompt and the
	// jump-to-tab prompt are (#3067): t is routed through the global key map,
	// so without this gate it would open the new-tab picker targeting the
	// sidebar cursor's row — a session whose row the Automations or Projects
	// rail does not display — while that rail owns the keyboard. A key the
	// focused rail's footer does not advertise must stay inert there (#1417):
	// a rail that owns the keyboard keeps it.
	if active := m.ring.Active(); active != layout.RegionTree && !layout.IsPaneRegion(active) {
		return m, nil
	}
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.handleNotice(m.tabRosterRefusal("add a tab"))
	}
	if selected.HasInFlightOp() {
		return m, m.handleNotice(fencedRowNotice(selected))
	}
	// Archived sessions keep a frozen roster for restore and a pending swap
	// owns its own tab answer — refuse BEFORE the picker opens, since the
	// picker could never submit (#4755's `t` dead end). The same goes for
	// the other resting rows the footer withholds `t` from.
	if err := tabPickerRefusal(selected); err != nil {
		return m, m.handleNotice(err)
	}

	items := make([]string, len(newTabChoices))
	for idx, choice := range newTabChoices {
		items[idx] = choice.label
	}
	m.tabCreateTarget = captureSessionActionTarget(selected, m.repoID)
	m.selectionOverlay = overlay.NewSelectionOverlay("New tab", items)
	m.selectionOverlay.SetWidth(40)
	m.layoutSelectionOverlay()
	m.state = stateSelectTabKind
	return m, nil
}

// handleStateSelectTabKind submits or cancels the new-tab picker. It has no text
// field, so ordinary rune keys (including a configured `q` quit key) cannot be
// mistaken for form input or silently create a different kind.
func (m *home) handleStateSelectTabKind(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selectionOverlay == nil {
		m.tabCreateTarget = sessionActionTarget{}
		m.state = stateDefault
		return m, nil
	}
	if !m.selectionOverlay.HandleKeyPress(msg) {
		return m, nil
	}

	submitted := m.selectionOverlay.IsSubmitted()
	idx := m.selectionOverlay.GetSelectedIndex()
	target := m.tabCreateTarget
	m.selectionOverlay = nil
	m.tabCreateTarget = sessionActionTarget{}
	m.state = stateDefault
	if !submitted || target.title == "" || idx < 0 || idx >= len(newTabChoices) {
		return m, nil
	}
	selected := m.resolveSessionActionTarget(target)
	if selected == nil {
		return m, nil
	}
	return m.createNewTab(selected, newTabChoices[idx].kind)
}

// createNewTab creates one no-input tab kind through the daemon's CreateTab RPC
// and selects it. Remote instances have no local worktree and the hook protocol
// has no run-arbitrary-command verb, so their tab roster is runtime-fixed.
//
// The spawn+persist is routed through the daemon's CreateTab RPC (#960): the
// daemon — the single writer — owns the new tab so its authoritative view holds
// it and the TUI no longer originates a persisted tab write at all (#959). The
// local projection is reflected immediately for both kinds with the exact
// daemon-minted identity. An older daemon can omit the additive ID field; that
// mixed-version case remains name-keyed until the next snapshot. The daemon's
// soft cap error is surfaced verbatim.
func (m *home) createNewTab(selected *session.Instance, kind session.TabKind) (tea.Model, tea.Cmd) {
	if selected == nil {
		return m, nil
	}
	if selected.HasInFlightOp() {
		return m, nil
	}
	// Same gate as the picker, re-checked after the modal resolves its captured
	// target: an archive or a pending swap can land while the picker is open.
	if err := tabPickerRefusal(selected); err != nil {
		return m, m.handleNotice(err)
	}

	target := captureSessionActionTarget(selected, m.repoID)
	request, ok := target.createTabRequest(kind)
	if !ok {
		return m, m.handleError(fmt.Errorf("tab kind %d is not available from the TUI", kind))
	}
	response, err := createTabThroughDaemon(request)
	if err != nil {
		// A tab that may exist is not reported as a failure to retry: a second
		// press would spawn a second tab (#4820). Nothing is projected locally —
		// the next snapshot poll brings the tab in if the daemon made it.
		if mutationMayHaveLanded(err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("creating a tab in %q", selected.Title), "the session's tabs", err))
		}
		return m, m.handleError(err)
	}
	// Reflect the daemon-created tab locally for instant display. A shell binds to
	// the exact tmux session the daemon reported (#1957); a VS Code tab is metadata
	// only and carries no tmux session at all. Neither path spawns or persists a
	// second tab.
	//
	// #2377 minted a stable id per CreateTab response and made the local attach
	// refuse a same-name row that already belongs to a different id (an identity-
	// hijacking guard in resolveAttachedTabLocked). That refusal is reachable
	// here only through the stale-roster race — another client closed the
	// same-name tab and the local TUI has not yet processed its next snapshot
	// (snapshotRefreshInterval) — by which point the daemon has already created
	// and persisted the tab. Surfacing the refusal as a raw error makes the user
	// think the tab was not created, inviting a retry that spawns a SECOND tab
	// (#4820). Mirror handleStateRenameTab: the daemon has the tab, so skip the
	// local projection, defer to the next snapshot poll (it reconciles the
	// roster and the tab appears), and tell the user the tab was created rather
	// than showing the refusal as a total failure. The guard is gated on the
	// non-empty id the collision depends on — an empty id is the pre-#1738
	// legacy daemon's name-keyed fallback, where the attach never collides
	// (resolveAttachedTabLocked just returns the same-name row), so genuine pane
	// failures (e.g., a `Restore("")` that cannot reconnect) still fall through
	// to handleError below.
	if response.ID != "" && localTabNameTaken(selected, &session.Tab{ID: response.ID}, response.Name) {
		log.InfoLog.Printf("tab %q created in %q; local reflection deferred to the next snapshot: the local roster still holds that name", response.Name, selected.Title)
		return m, m.handleNotice(fmt.Errorf("tab created in %q; it will appear after the next snapshot", selected.Title))
	}
	var attachErr error
	switch {
	case kind == session.TabKindVSCode:
		_, attachErr = selected.AttachVSCodeTab(response.Name, response.ID)
	case selected.Capabilities().Workspace == session.WorkspaceRemote:
		// The daemon committed the sandbox's shell; this row has no tmux session or
		// worktree for AttachShellTab to bind, and refusing here would report a
		// committed create as a failure and invite a retry (#6020).
		_, attachErr = selected.AttachOffBoxTab(kind, response.Name, response.ID)
	default:
		_, attachErr = selected.AttachShellTab(response.Name, response.TmuxName, response.ID)
	}
	if attachErr != nil {
		return m, m.handleError(attachErr)
	}

	// Select the fresh tab in the tree and open it as a pane (#1088): the
	// pre-N-pane behavior showed the new tab in the workspace immediately. A VS
	// Code tab opens the existing terminal placeholder that points to the web UI;
	// the browser renders the editor itself.
	newIdx := len(tree.TabLabels(selected)) - 1
	m.store.SetActiveTab(newIdx)
	m.sidebar.SyncCursorToActiveTab()
	return m.openOrFocusPane(selected, newIdx)
}

// handleCloseTab closes the tab the user is LOOKING at and selects the previous
// (left) tab (#930 PR 4). When a pane holds focus, that target is the FOCUSED
// PANE's tab — resolved by the pane's own binding, not the tree's active tab
// (#1884): a pane-focused `1`-`9` jump retargets only the pane, so reading
// store.ActiveTab() here closed the tree's tab (a nonsense agent-tab error, or —
// worse — silently destroyed a DIFFERENT tab than the one on screen). With tree
// focus the target is the sidebar selection's active tab, unchanged.
//
// The agent tab (index 0) is unclosable — w on it is a gentle no-op message
// pointing at D for killing the whole session. A remote instance's tabs (agent +
// optional terminal_cmd terminal) are fixed by its hook config, not
// user-managed, so closing any of them is refused.
//
// The kill+persist is routed through the daemon's CloseTab RPC (#960): the
// daemon — the single writer — kills the tab's tmux and persists the shrunk
// list, so the TUI no longer originates a tab write at all (#959). The agent-tab
// and remote rules are still enforced TUI-side so the friendly message shows
// without a round-trip (the RPC enforces them too). The TUI drops the now-dead
// tab locally via DropClosedTab — a no-kill removal, since the daemon already
// tore the tmux session down.
func (m *home) handleCloseTab() (tea.Model, tea.Cmd) {
	// Gated on workspace focus, exactly as the rename prompt and the
	// jump-to-tab prompt are (#3067): w is routed through the global key map,
	// so without this gate it would open the delete-tab confirmation against
	// the store's sticky last tree selection — a session whose row the
	// Automations or Projects rail does not display — while that rail owns the
	// keyboard. That is the most destructive verb of the #1417 leak class: a
	// key the focused rail's footer does not advertise must stay inert there.
	// A rail that owns the keyboard keeps it.
	if active := m.ring.Active(); active != layout.RegionTree && !layout.IsPaneRegion(active) {
		return m, nil
	}
	// The focused pane owns the close target: w acts on the tab on screen, not
	// the tree cursor's tab (#1884). Fall back to the tree's selection + its
	// active tab when focus is on the tree.
	//
	// Both halves read ONE source of truth for their target, because every
	// wrong-target bug in this verb has been two sources disagreeing about which
	// tab is on screen:
	//   - the pane branch reads the EFFECTIVE binding, not p.Tab(): a previewing
	//     pane renders the preview target while p.Tab() reports the committed tab
	//     underneath, so the raw binding names a tab the user cannot see.
	//   - the tree branch reads the STORE's selection, not the sidebar cursor's:
	//     idx is store.ActiveTab(), which is by definition the active tab OF
	//     store.GetSelectedInstance(). The sidebar cursor is a DIFFERENT thing —
	//     it goes nil on a section header (where the store's display selection is
	//     deliberately sticky) and resolves to the ARCHIVED instance on an
	//     archived row (which never becomes the store's selection). Pairing this
	//     idx with that instance is a wrong-target waiting to happen.
	inst := m.store.GetSelectedInstance()
	idx := m.store.ActiveTab()
	if p := m.focusedOpenPane(); p != nil {
		b := m.effectivePaneBinding(p)
		inst, idx = b.instance, b.tab
		// The tab being previewed is about to be destroyed, so the transient
		// preview must not survive pointing at a dead slot — drop it and let the
		// pane fall back to its committed binding. Cheap even when a guard below
		// refuses the close: a preview is re-derived from the tree cursor on the
		// next tick.
		m.cancelPanePreview(false)
	}
	if inst == nil {
		return m, m.handleNotice(m.tabRosterRefusal("close tabs"))
	}
	if idx <= 0 {
		return m, m.handleNotice(fmt.Errorf("the agent tab can't be closed; use D to kill the session"))
	}
	if !inst.TabRosterMutable() {
		return m, m.handleNotice(fmt.Errorf("cannot close tabs on archived session %q; restore it first (af sessions restore)", inst.Title))
	}
	tabs := inst.GetTabs()
	if idx >= len(tabs) {
		return m, m.handleNotice(fmt.Errorf("tab cannot be closed"))
	}
	tab := tabs[idx]
	target := captureSessionActionTarget(inst, m.repoID)
	tabID := tab.ID
	rosterGeneration := inst.TabRosterGeneration()
	// Quote the tab's TEXT, not its decorated label: "› Terminal" would put
	// the presentation glyph inside the quotation as if it were part of the
	// name (#4630). The slot-number prefix still applies when texts collide.
	tabLabel, _ := tree.TabTextAt(inst, idx)
	message := fmt.Sprintf("Delete tab %q from session %q?", tabLabel, inst.Title)
	detail := "This removes the tab and requests cleanup of its runtime. Hiding a pane leaves the tab available."
	if tab.Kind == session.TabKindWeb {
		detail = "This removes the web tab, not the service it displays. Hiding a pane leaves the tab available."
	}
	if tab.Kind == session.TabKindDocs {
		detail = "This removes the Proposal tab, not the proposal it edits. Hiding a pane leaves the tab available."
	}
	return m, m.confirmActionWithDetail(message, detail, func() tea.Msg {
		current := m.resolveSessionActionTarget(target)
		if current == nil || !current.TabRosterMutable() {
			return m.handleNotice(fmt.Errorf("Tab %q is no longer available to delete", tabLabel))
		}
		if current.HasInFlightOp() {
			return m.handleNotice(fmt.Errorf("Session %q is busy; try again", current.Title))
		}
		if tabID == "" && current.TabRosterGeneration() != rosterGeneration {
			return m.handleNotice(fmt.Errorf("Tab %q changed while the dialog was open; reopen it and try again", tabLabel))
		}
		for at, candidate := range current.GetTabs() {
			// IDs survive reorder/snapshot replacement. Legacy consent additionally
			// needs the captured generation: name-based reconcile can retain a
			// pointer even when a different tab now occupies that name.
			if at > 0 && ((tabID != "" && candidate.ID == tabID) || (tabID == "" && candidate == tab)) {
				_, cmd := m.deleteConfirmedTab(current, at)
				return cmd
			}
		}
		return m.handleNotice(fmt.Errorf("Tab %q is no longer available to delete", tabLabel))
	})
}

// deleteConfirmedTab applies the existing daemon mutation and pane reconciliation
// only after the captured tab has been confirmed and resolved in the current roster.
func (m *home) deleteConfirmedTab(inst *session.Instance, idx int) (tea.Model, tea.Cmd) {
	tabs := inst.GetTabs()
	tab := tabs[idx]
	tabName := tab.Name
	// Capture the slot→identity list before the drop. BOTH bindings into the
	// roster need it: reconcilePanesForTabs maps the open panes across the
	// change by stable tab id (#1088/#1886), and remapActiveTabForTabs carries
	// the tree's selection the same way — a pane-focused close can remove a
	// tab that is NOT the tree's active tab, so the tree's own tab is
	// re-resolved by identity, never by arithmetic on the closed index (#1884
	// follow-up).
	oldKeys := paneTabKeys(inst)

	target := captureSessionActionTarget(inst, m.repoID)
	if err := closeTabThroughDaemon(target.closeTabRequest(tab.ID, tabName)); err != nil {
		// A close that may have landed is not dropped locally or reported as
		// refused (#4824): the next snapshot removes the tab if it is gone.
		if mutationMayHaveLanded(err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("closing tab %q", tabName), "the session's tabs", err))
		}
		return m, m.handleError(err)
	}
	// The daemon killed the tmux and persisted the shrunk list; drop the
	// now-dead tab locally without re-killing. The daemon write is
	// authoritative, so the TUI never saves (#960 PR 4).
	if dropErr := inst.DropClosedTab(idx); dropErr != nil {
		return m, m.handleError(dropErr)
	}

	// Re-resolve the tree's selection BEFORE the pane reconcile below. That
	// reconcile relayouts, and relayout re-reads the sidebar for the footer's
	// row-verb target — a rebuild running while the cursor still holds the
	// pre-delete flat index lands it on the NEXT row, which for a closed LAST
	// tab is the following session's instance row, and pushSelection commits
	// that drifted row as the new display selection (#5298). The remap picks
	// the nearest remaining sibling — the tab now occupying the closed slot,
	// else the new last tab — and the re-pin runs while the store still
	// selects this session, so every later sync in this handler is a no-op.
	if m.remapActiveTabForTabs(inst, oldKeys, sameSessionTabs) {
		m.sidebar.SyncCursorToActiveTab()
	}

	// The kill shifts every higher tab slot down by one, so the open panes
	// bound to this instance must follow (#1088): the killed tab's pane
	// leaves the workspace, higher-slot panes re-bind so they keep showing
	// the same tab. Shared with the daemon-snapshot reconcile, which applies
	// the identical semantics when a tab disappears out-of-band.
	if m.reconcilePanesForTabs(inst, oldKeys, sameSessionTabs) {
		m.relayout()
	}
	return m, m.selectionChanged()
}

// tabRenameRef is the identity the rename prompt acts on, captured when it
// opens (#1904's verb reaching the TUI). The session half is a
// sessionActionTarget for the usual reason — a background snapshot can replace
// the instance pointer or reuse its title while the modal owns the keyboard
// (#2358). The tab half carries the stable id; the roster generation is the
// fallback proof for a pre-#1738 id-less tab, where a captured NAME is only
// trustworthy while the roster provably has not changed (the same rule the
// delete consent applies — a name is freed by a close and handed to the next
// tab that asks for it, #1929).
type tabRenameRef struct {
	session          sessionActionTarget
	tabID            string
	tabName          string
	tabLabel         string
	rosterGeneration uint64
}

// showRenameTabPrompt opens the `R` rename prompt against the tab the user is
// LOOKING at — the focused pane's effective binding, or the tree's selection's
// active tab. That is the same target `w` closes, resolved the same way for the
// same reason (#1884: every wrong-target tab bug has been two sources
// disagreeing about which tab is on screen).
//
// The guards mirror the daemon's own (daemon.Manager.RenameTab): only kinds
// that DISPLAY their name are renameable (session.TabKindRenameable) — the
// agent tab always renders "Agent" and a shell tab always renders "Terminal",
// so a rename there would write a field nothing reads. Refusing before the
// prompt opens beats taking a name and then failing; the RPC re-checks
// everything regardless.
func (m *home) showRenameTabPrompt() (tea.Model, tea.Cmd) {
	// Gated on workspace focus, exactly as the digit jumps and `g` are (#3067):
	// R is routed through the global key map, so without this gate it would
	// retarget a session's roster while the automations or projects rail owns
	// the keyboard. A rail that owns the keyboard keeps it.
	if active := m.ring.Active(); active != layout.RegionTree && !layout.IsPaneRegion(active) {
		return m, nil
	}

	inst := m.store.GetSelectedInstance()
	idx := m.store.ActiveTab()
	if p := m.focusedOpenPane(); p != nil {
		b := m.effectivePaneBinding(p)
		inst, idx = b.instance, b.tab
	}
	if inst == nil {
		return m, m.handleNotice(m.tabRosterRefusal("rename tabs"))
	}
	if idx <= 0 {
		return m, m.handleNotice(errRenameTabFixedLabel)
	}
	tabs := inst.GetTabs()
	if idx >= len(tabs) {
		// A stale index (the tab it named has since closed) is not the agent
		// tab; say what actually happened, as handleCloseTab keeps these apart.
		return m, m.handleNotice(fmt.Errorf("the selected tab no longer exists; select a tab and try again"))
	}
	tab := tabs[idx]
	if tab == nil || !session.TabKindRenameable(tab.Kind) {
		return m, m.handleNotice(errRenameTabFixedLabel)
	}

	m.tabRenameTarget = tabRenameRef{
		session:          captureSessionActionTarget(inst, m.repoID),
		tabID:            tab.ID,
		tabName:          tab.Name,
		tabLabel:         session.TabLabel(tab),
		rosterGeneration: inst.TabRosterGeneration(),
	}
	// Seeded with the current name, selected as the web's rename input is
	// (#8645): typing replaces it, an arrow edits it. The name — not the
	// label — is the editable field.
	m.promptOverlay = overlay.NewPromptOverlay(fmt.Sprintf("Rename tab %q", m.tabRenameTarget.tabLabel), tab.Name)
	m.promptOverlay.SelectAll()
	m.promptOverlay.SetPlaceholder("New tab name…")
	m.promptOverlay.SetHints("enter rename · esc cancel", "enter rename · esc cancel")
	// One line of input deserves a one-line dialog (#7701), the same fix the
	// jump prompt took in #5587: without compact the textarea fills the frame
	// the layout fit gives it and the box renders as a screen of blank lines
	// around a single field.
	m.promptOverlay.SetCompact()
	m.layoutPromptOverlay()
	m.state = stateRenameTab
	return m, nil
}

// handleStateRenameTab drives the prompt and performs the rename. Submit and
// cancel are owned HERE, not delegated — PromptOverlay is the naming form's
// multi-line field, where Enter is text and only ctrl+c marks a cancel; a
// one-line rename needs Enter to submit and Esc to abandon (the same re-owning
// handleStateJumpTab does, #4172).
func (m *home) handleStateRenameTab(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.promptOverlay = nil
		m.tabRenameTarget = tabRenameRef{}
		m.state = stateDefault
		return m, nil
	case tea.KeyEnter:
		// fall through to submit
	default:
		m.promptOverlay.HandleKeyPress(msg)
		return m, nil
	}

	newName := strings.TrimSpace(m.promptOverlay.Value())
	target := m.tabRenameTarget
	m.promptOverlay = nil
	m.tabRenameTarget = tabRenameRef{}
	m.state = stateDefault
	if newName == "" {
		// An empty submission abandons the rename rather than asking the daemon
		// to sanitize nothing — Enter on a blank prompt is how a user backs out
		// of a field they opened by accident.
		return m, nil
	}

	current := m.resolveSessionActionTarget(target.session)
	if current == nil {
		return m, m.handleNotice(fmt.Errorf("tab %q is no longer available to rename", target.tabLabel))
	}
	if current.HasInFlightOp() {
		return m, m.handleNotice(fmt.Errorf("Session %q is busy; try again", current.Title))
	}

	// Re-find the tab the prompt was opened on, by the same identity that will
	// go on the wire: the stable id survives reorder and snapshot replacement;
	// the id-less legacy case needs the captured roster generation to prove the
	// name still names the same tab (the delete consent rule).
	var tab *session.Tab
	if target.tabID != "" {
		if at, ok := current.TabIndexByID(target.tabID); ok {
			tab = current.GetTabs()[at]
		}
	} else {
		if current.TabRosterGeneration() != target.rosterGeneration {
			return m, m.handleNotice(fmt.Errorf("Tab %q changed while the prompt was open; reopen it and try again", target.tabLabel))
		}
		for _, candidate := range current.GetTabs() {
			if candidate != nil && candidate.Name == target.tabName {
				tab = candidate
				break
			}
		}
	}
	if tab == nil {
		return m, m.handleNotice(fmt.Errorf("Tab %q is no longer available to rename", target.tabLabel))
	}

	resolved, err := renameTabThroughDaemon(target.session.renameTabRequest(tab.ID, tab.Name, newName))
	if err != nil {
		// A rename that may have landed is not projected locally or reported as
		// refused (#4824): retrying it could clobber a concurrent rename, so the
		// user checks the snapshot's name first.
		if mutationMayHaveLanded(err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("renaming tab %q", tab.Name), "the session's tabs", err))
		}
		return m, m.handleError(err)
	}
	// Reflect the rename locally so the bar reads it before the next daemon
	// snapshot lands — the same instant-projection pattern createNewTab uses.
	// The daemon's answer is already sanitized and collision-suffixed, so
	// RenameTabByID resolves it back to itself — unless the local roster is
	// stale: another client may have just freed the name the daemon returned,
	// and re-resolving against a sibling that is only still here locally would
	// show "name-2" for a tab the daemon calls "name". The daemon is the
	// authority, so in that case skip the projection and let the next snapshot
	// apply the name verbatim; a local miss is what the snapshot exists for.
	if localTabNameTaken(current, tab, resolved) {
		log.InfoLog.Printf("rename to %q deferred to the next snapshot: the local roster still holds that name", resolved)
	} else if _, rerr := current.RenameTabByID(tab.ID, resolved); rerr != nil {
		log.ErrorLog.Printf("rename reflected daemon-side but not locally: %v", rerr)
	}
	// Through handleNotice, not errBox.SetNotice: it advances the notice
	// generation and schedules the usual expiry, so the confirmation neither
	// lingers forever nor gets erased early by an older notice's timer.
	notice := m.handleNotice(fmt.Errorf("renamed tab to %q", resolved))
	return m, tea.Batch(notice, m.selectionChanged())
}

// localTabNameTaken reports whether a tab other than self holds name in inst's
// local roster — the case where applying a daemon-resolved name locally would
// re-suffix it instead of showing it verbatim.
func localTabNameTaken(inst *session.Instance, self *session.Tab, name string) bool {
	for _, candidate := range inst.GetTabs() {
		if candidate == nil || candidate.Name != name {
			continue
		}
		if candidate == self || (self.ID != "" && candidate.ID == self.ID) {
			continue
		}
		return true
	}
	return false
}

// handleMoveTab moves the tab the user is LOOKING at one slot — `<` left, `>`
// right — through the daemon's ReorderTab RPC (#1813), the same route the web's
// drag reorder and `af sessions tab-reorder` take, so all three surfaces
// permute one roster one way.
//
// The target is resolved exactly like `w` (#1884): a pane-focused move acts on
// the FOCUSED PANE's effective binding — the tab on screen, not the tree's
// active tab — and a tree-focused move acts on the store selection's active
// tab. Everything else is the daemon's invariant enforced TUI-side so the
// friendly notice shows without a round-trip: the agent tab is pinned to slot
// 0 in both directions (reorderTabLocked's from/to <= 0 guard), and a move
// past either end is a no-op with a notice rather than a silent swallow.
//
// It shares `w`/`t`'s roster gates even though a reorder spawns and kills
// nothing: the snapshot's ReconcileTabsFromData skips non-TabManagement
// backends (app/sync.go), so a move on an off-box roster could diverge from a
// second client's view with nothing to heal it, and the daemon refuses every
// tab mutation on an archived session outright to keep the roster intact for
// restore. Refusing here keeps the notice friendly and off the wire.
//
// On success the projection applies the daemon's RESOLVED index — by stable id
// when the tab carries one, else by ordinal for the id-less legacy window —
// then the shared slot-resolver carries every open pane and the tree selection
// across the permutation (the same code the snapshot reconcile runs when a
// reorder arrives out-of-band, so an in-TUI move and a web drag reconcile
// identically). The TUI never persists; the daemon write is the one write.
func (m *home) handleMoveTab(delta int) (tea.Model, tea.Cmd) {
	inst := m.store.GetSelectedInstance()
	idx := m.store.ActiveTab()
	treeFocused := true
	if p := m.focusedOpenPane(); p != nil {
		b := m.effectivePaneBinding(p)
		inst, idx = b.instance, b.tab
		treeFocused = false
		// A pane may be previewing the tab about to move; the transient binding
		// must not keep pointing at whatever slides into the slot (#1884).
		m.cancelPanePreview(false)
	}
	if inst == nil {
		return m, m.handleNotice(m.tabRosterRefusal("reorder tabs"))
	}
	if treeFocused {
		// On an archived row the sidebar cursor resolves to the ARCHIVED
		// instance while the store's display selection stays sticky on a live
		// one (#1884) — so an unguarded move here would silently reorder a
		// session the user is not looking at, and whose row footer does not
		// advertise the pair. Refuse on what the cursor actually names; the
		// archived roster is frozen for restore regardless.
		if cur := m.sidebar.GetSelectedInstance(); cur != nil && cur.IsArchived() {
			return m, m.handleNotice(fmt.Errorf("cannot reorder tabs on archived session %q; restore it first (af sessions restore)", cur.Title))
		}
	}
	if inst.IsArchived() {
		return m, m.handleNotice(fmt.Errorf("cannot reorder tabs on archived session %q; restore it first (af sessions restore)", inst.Title))
	}
	if idx == 0 {
		return m, m.handleNotice(fmt.Errorf("the agent tab is pinned to the first slot"))
	}
	tabs := inst.GetTabs()
	if idx < 0 || idx >= len(tabs) {
		// The stale-index case the rename prompt already names: the slot the
		// store's active tab points at has since closed.
		return m, m.handleNotice(fmt.Errorf("the selected tab no longer exists; select a tab and try again"))
	}
	to := idx + delta
	if to <= 0 {
		return m, m.handleNotice(fmt.Errorf("the agent tab is pinned to the first slot"))
	}
	if to >= len(tabs) {
		return m, m.handleNotice(fmt.Errorf("the tab is already at the last position"))
	}
	if inst.HasInFlightOp() {
		return m, m.handleNotice(fmt.Errorf("Session %q is busy; try again", inst.Title))
	}

	tab := tabs[idx]
	target := captureSessionActionTarget(inst, m.repoID)
	// Capture the slot→identity list before the permutation: the resolver maps
	// every open pane and the tree selection across it by stable id (#1886).
	oldKeys := paneTabKeys(inst)

	resp, err := reorderTabThroughDaemon(target.reorderTabRequest(tab.ID, tab.Name, to))
	if err != nil {
		// A move that may have landed is not projected locally or reported as
		// refused (#4820): the next snapshot shows where the tab ended up.
		if mutationMayHaveLanded(err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("moving tab %q", tab.Name), "the session's tabs", err))
		}
		return m, m.handleError(err)
	}
	if tab.ID != "" {
		err = inst.ReorderTabByID(tab.ID, resp.Index)
	} else {
		// A pre-#1738 row has no stable id until the next snapshot backfills it;
		// the ordinal is the only key it has, and the synchronous call means the
		// local roster cannot have drifted since the capture above.
		err = inst.ReorderTab(idx, resp.Index)
	}
	if err != nil {
		return m, m.handleError(err)
	}
	if m.reconcilePanesForTabs(inst, oldKeys, sameSessionTabs) {
		m.relayout()
	}
	if m.remapActiveTabForTabs(inst, oldKeys, sameSessionTabs) {
		m.sidebar.SyncCursorToActiveTab()
	}
	return m, m.selectionChanged()
}

// handleTabJump jumps to a 1-based tab number (the 1-9 number keys). With a
// pane focused, the pane's own binding changes tab — unless the target tab is
// already open in another pane, in which case THAT pane is focused instead
// (#3267). With tree focus, the sidebar selection's active tab changes.
// Out-of-range numbers are a no-op (#930 PR 4). When the sidebar cursor rests
// on one of the selected instance's tab rows, it follows the tree-focus jump so
// the tree and active tab agree.
func (m *home) handleTabJump(oneBased int) (tea.Model, tea.Cmd) {
	idx := oneBased - 1
	if p := m.focusedOpenPane(); p != nil {
		// Resolve the target the pane is ACTUALLY SHOWING before touching the
		// preview, exactly as `w`/`R`/`</>` do (#1884): a previewing pane can be
		// rendering a DIFFERENT session entirely while p.Instance()/p.Tab()
		// report the committed binding underneath, so the raw binding names a
		// tab the user cannot see. Reading it here made a digit jump retarget
		// the hidden committed session — the wrong-target class every sibling
		// verb already closes, and the one this PR exists to finish.
		b := m.effectivePaneBinding(p)
		// A digit jump onto a previewing pane is a COMMIT of that preview
		// target, so gate it the way `w`/`R`/`</>` and split-pane do
		// (commitPanePreviewReplace): an archived/dead/lost/in-flight target
		// cannot be committed — rebinding or focusing onto it would land a
		// pane pruneDeadPanes immediately closes (it would just vanish). Reject
		// before cancelling the preview or touching either pane, preserving the
		// preview and surfacing the same refusal the sibling verbs show.
		if m.paneIsPreviewing(p) {
			if err := previewCommitError(b.instance); err != nil {
				return m, m.handleNotice(err)
			}
		}
		w := m.paneWindows[p.ID()]
		if m.panePreviewTxn != nil && m.panePreviewTxn.ownerPaneID == p.ID() {
			m.cancelPanePreview(false)
		}
		// A jump to a tab ALREADY OPEN in another pane focuses that pane instead
		// of rebinding this one — the same open-or-focus contract every other
		// open/commit path applies (#1493, §2.3). Rebinding here bound one
		// terminal into two panes, and the view-state file then persisted the
		// duplicate (#3267). The gesture is not swallowed: focus lands on the
		// pane already showing the target, exactly like `s` on an open tab. A
		// pane bound to idx also proves idx names a real tab, so no separate
		// range check is owed on this branch.
		//
		// Resolve the roster against the on-screen instance, not the committed
		// binding: a cross-session preview's committed roster is a DIFFERENT
		// session's, so the original FindOpenPane(p.Instance(), idx) searched
		// the hidden session, missed an already-open target, and silently
		// rebound the focused pane — the open-or-focus contract misfired onto
		// a session the user could not see.
		if existing := m.store.FindOpenPane(b.instance, idx); existing != nil && existing != p {
			m.cancelPanePreview(false)
			// Pin jump intent on the pane being focused, mirroring the rebind
			// branch below: the tree cursor still points at a DIVERGENT tab —
			// typically the one the pane the user just left is showing — and
			// without a pin for the current epoch the trailing selectionChanged's
			// own already-open gate would focus that pane right back, eating the
			// gesture. Seed the epoch first for the same restored-pane reason as
			// below.
			m.bumpSelectionEpochIfMoved(m.sidebar.GetSelection())
			m.pinPaneJumpIntent(existing.ID())
			m.focusOpenPane(existing)
			selectionCmd := m.selectionChanged()
			// Consume AFTER selectionChanged, as openOrFocusPane does, so the
			// catch-all drains an auto-hide status produced by ANY relayout in
			// this focus move (#1685).
			return m, tea.Batch(selectionCmd, m.consumePaneAutoHideStatus())
		}
		// Jump within the on-screen instance's roster. When a cross-session
		// preview was live the committed binding names a different session
		// entirely, and w.JumpToTab only retargets that committed binding — the
		// hidden one — so rebind the pane to the on-screen instance's tab and
		// retarget the render the way the preview-commit path does, rather than
		// relying on the committed-binding window update. A same-instance
		// preview (or no preview) keeps the in-place JumpToTab the committed
		// path always used; either way the refusal names the on-screen session,
		// the one the header shows, never the hidden committed one.
		if b.instance != p.Instance() {
			if b.instance == nil || idx < 0 || idx >= len(tree.TabLabels(b.instance)) {
				return m, m.handleNotice(tabJumpRefusal(b.instance, oneBased))
			}
			if w != nil {
				w.InvalidateContent(b.instance, idx, "Loading pane…")
			}
			if !m.store.RebindOpenPane(p, b.instance, idx) {
				return m, m.handleNotice(tabJumpRefusal(b.instance, oneBased))
			}
			m.store.TouchOpenPane(p)
			m.lastPaneCapture[p.ID()] = time.Time{}
		} else if w == nil || !w.JumpToTab(idx) {
			return m, m.handleNotice(tabJumpRefusal(b.instance, oneBased))
		}
		// An explicit number-key jump is a COMMIT, not a peek: pin the pane's
		// intent for the current selection epoch so the trailing selectionChanged
		// (whose tree cursor still points at a different tab) and any background
		// tick cannot repaint the pane back onto that tab (#1885). Mirrors the web
		// #1862 layoutGeneration guard.
		//
		// Seed the epoch from the CURRENT selection first: on a restored/startup
		// pane the user can press a number before any selectionChanged has run, so
		// lastSelectionKey is still empty. Pinning against that unseeded epoch
		// pinned 0, and the jump's own trailing selectionChanged then read the
		// unchanged cursor as a move and bumped to 1 — staling the pin before the
		// guard ever saw it, and letting the repaint back in.
		m.bumpSelectionEpochIfMoved(m.sidebar.GetSelection())
		m.pinPaneJumpIntent(p.ID())
		// The pane's binding changed (tab and, on a cross-session commit, the
		// instance too), so its live binding key changed — rebind it.
		m.syncLiveTermPane()
		return m, m.selectionChanged()
	}
	inst := m.store.GetSelectedInstance()
	if inst == nil {
		return m, m.handleNotice(m.tabRosterRefusal("switch tabs"))
	}
	if idx < 0 || idx >= len(tree.TabLabels(inst)) {
		return m, m.handleNotice(tabJumpRefusal(inst, oneBased))
	}
	m.store.SetActiveTab(idx)
	m.sidebar.SyncCursorToActiveTab()
	return m, m.selectionChanged()
}

// tabJumpRefusal names the miss a number-key jump hit (#7700): an out-of-range
// tab answers with what the session actually has, and a jump with no session
// says so — the press was real, so the answer must be too.
func tabJumpRefusal(inst *session.Instance, oneBased int) error {
	if inst == nil {
		return errors.New("No session under the cursor")
	}
	return fmt.Errorf("session %q has no tab %d", inst.Title, oneBased)
}
