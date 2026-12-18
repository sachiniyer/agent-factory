package app

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// sessionWord pluralizes "session" for the delete-project copy.
func sessionWord(n int) string {
	if n == 1 {
		return "session"
	}
	return "sessions"
}

// deleteProjectConfirmMessage builds the delete-project confirmation (#1735,
// corrected in #1973). It returns the copy in two parts, because the overlay
// clips from the bottom and this dialog's tail was the half that mattered:
//
//   - critical — the consequences the user is consenting to, one count per
//     outcome. The overlay guarantees this renders in full or refuses the
//     action outright, so it must stay short enough to fit the declared 40x10
//     floor (ui/layout/grid.go HardMinWidth/HardMinHeight): a ~34-column text
//     rect leaves four body lines. That budget is why these lines are headlines
//     rather than prose.
//   - detail — the elaboration, which may be clipped (and says when it is).
//
// The destructive count LEADS. A user who reads exactly one line must read the
// one that cannot be undone; the reassuring half is what gives ground first.
//
// The split is honest in both directions. Tearing down an in-place session does
// NOT destroy the user's work — the worktree is theirs, and GitWorktree.Cleanup()
// no-ops for an external worktree, so the branch and uncommitted changes survive.
// What does not survive is the session: af deletes its record, so `af sessions
// restore` cannot bring it back. Saying "you lose your work" would be false;
// saying "restorable" is the bug.
func deleteProjectConfirmMessage(name string, total, inPlace int, restoreKey string) (critical, detail string) {
	archived := total - inPlace
	title := fmt.Sprintf("[!] Delete project %q?", name)

	killedLine := fmt.Sprintf("%d in-place %s torn down — not restorable.", inPlace, sessionWord(inPlace))
	archivedLine := fmt.Sprintf("%d %s archived — restorable.", archived, sessionWord(archived))
	gone := "Its worktree is yours — the branch and uncommitted changes stay exactly where they are, but the session and its agent are gone."
	restore := fmt.Sprintf("Restore an archived session (%s) to bring the project back.", restoreKey)
	repoSafe := "Your real git repository is untouched."

	switch {
	case total == 0:
		return title + "\nIt has no live sessions — it just leaves the projects list.", repoSafe
	case inPlace == 0:
		return title + "\n" + archivedLine,
			"tmux torn down, worktrees moved out — branches and uncommitted work preserved.\n\n" + restore + " " + repoSafe
	case archived == 0:
		return title + "\n" + killedLine, gone + " " + repoSafe
	default:
		return title + "\n" + killedLine + "\n" + archivedLine,
			gone + "\n\n" + restore + " " + repoSafe
	}
}

// deleteProjectResultMessage reports what delete-project ACTUALLY did, using the
// daemon's own counts rather than the pre-confirm estimate (#1973), so the split
// the user consented to is the split they are told about afterward.
//
// The torn-down fragment leads on a mixed delete, deliberately. This lands in
// the one-line transient notice, which the error box clips to the pane width —
// play-testing an 80-col-ish sidebar cut a killed-last message at "tore down 1
// in-place se…", losing exactly the half the user needs. The clipped tail must
// be the reassuring half (what survived), never the consequential one (what did
// not). The full string stays reachable via the notice's details view.
func deleteProjectResultMessage(name string, archived, killed int) string {
	switch {
	case archived == 0 && killed == 0:
		return fmt.Sprintf("Deleted project '%s' — no live sessions to remove", name)
	case killed == 0:
		return fmt.Sprintf("Deleted project '%s' — archived %d %s (restorable)", name, archived, sessionWord(archived))
	case archived == 0:
		return fmt.Sprintf("Deleted project '%s' — tore down %d in-place %s (not restorable, worktree and branch untouched)", name, killed, sessionWord(killed))
	default:
		return fmt.Sprintf(
			"Deleted project '%s' — tore down %d in-place %s (not restorable, worktree and branch untouched) · archived %d %s (restorable)",
			name, killed, sessionWord(killed), archived, sessionWord(archived),
		)
	}
}

// deleteProjectUncheckedError is the refusal every delete-project entry point
// gives when the snapshot behind its counts failed (#1973/#1985, #7180). The
// confirmation states those counts as the terms of a destructive action, so it
// never opens on one nobody observed — least of all the total == 0 copy, "It
// has no live sessions", while the daemon archives and tears down whatever is
// actually running. retry is the entry point's own way to a fresh snapshot.
func deleteProjectUncheckedError(name, retry string) error {
	return fmt.Errorf("cannot delete project %q: could not check live sessions (the session snapshot fetch failed); %s", name, retry)
}

// handleDeleteProject opens the delete-project confirmation for the cursor's
// project in the Projects section (#1735). The copy states the real split — what
// is archived and restorable, and what is torn down and is not (#1973) — because
// this message is the entire basis on which the user consents to a destructive
// action. On confirm it dispatches the async daemon archive-then-remove.
//
// countsUnobserved reports that the latest snapshot behind proj's counts
// FAILED: they are zeros nobody counted, or last-known tallies an outage has
// since made stale. Every caller states it — the parameter exists so an entry
// point cannot skip the gate the way the Projects section once did (#7180) —
// and the dialog fails closed on it rather than offering consent on them.
func (m *home) handleDeleteProject(proj ui.SidebarProject, countsUnobserved bool) (tea.Model, tea.Cmd) {
	if countsUnobserved {
		return m, m.handleNotice(deleteProjectUncheckedError(proj.Name,
			"try again once the daemon answers"))
	}
	// The one view-completeness guard (#6986): the confirmation's counts come
	// from the latest snapshot, and while that snapshot reports a skipped repo
	// any count on screen may be hiding sessions the daemon will still archive
	// or tear down. The refusal names the skipped set — not a fetch failure —
	// and re-checks at dispatch in startDeleteProjectMsg for a skip that lands
	// after this confirm opens.
	if err := m.skippedReposGuardRefusal(); err != nil {
		return m, m.handleNotice(fmt.Errorf("cannot delete project %q: %w", proj.Name, err))
	}
	if proj.RepoID == "" {
		return m, m.handleError(fmt.Errorf("cannot delete project %q: repository identity is unavailable", proj.Name))
	}
	restoreKey := keys.GlobalKeyBindings[keys.KeyRestore].Help().Key
	message, detail := deleteProjectConfirmMessage(proj.Name, proj.SessionCount, proj.InPlaceCount, restoreKey)
	return m, m.confirmActionWithDetail(message, detail, func() tea.Msg {
		return startDeleteProjectMsg{root: proj.Root, repoID: proj.RepoID, name: proj.Name}
	})
}

// deleteProjectCmd runs the daemon archive-then-remove off the event loop
// (#1735), mirroring archiveInstanceCmd, and reports completion.
func (m *home) deleteProjectCmd(msg startDeleteProjectMsg) tea.Cmd {
	return func() tea.Msg {
		resp, err := deleteProjectThroughDaemon(msg.root, msg.repoID)
		return projectDeletedMsg{
			root:     msg.root,
			repoID:   msg.repoID,
			name:     msg.name,
			archived: resp.ArchivedCount,
			// KilledCount is the in-place sessions the daemon tore down. Carrying
			// it is what lets the completion report the same archived-vs-torn-down
			// split the confirmation promised (#1973); dropping it is how the TUI
			// came to claim everything was restorable.
			killed: resp.KilledCount,
			err:    err,
		}
	}
}

// handleProjectDeleted finalizes an async delete-project (#1735). On success it
// refreshes the Projects section so the now-empty project leaves the list
// immediately.
//
// When the deleted project was the active one, it ALSO tears the running TUI out
// of that scope and drops it into registry mode. The daemon has just archived
// every live session of m.repoID and removed the registry entry; without a
// re-scope the TUI stays pinned to the deleted identity — open panes keep
// rendering against a stale m.repoID whose tmux the archive step already tore
// down, and refreshSidebarProjects re-derives the deleted project as an
// Active row with SessionCount 0 via the unconditional active-root pre-seed in
// buildProjectListFromCounted. Mirroring switchProject's teardown (close panes,
// reset the projection, clear m.repoID/m.repoRoot, reset the sidebar project
// name, drop the per-project hooks/program/tasks) lets the TUI fall cleanly
// into the NoRegisteredProjectWorkspace / empty-rail state a fresh launch
// outside a repo would see; switchProject is the only other writer to those
// fields, so a re-scope here is the symmetric recovery for an in-session
// action that removed the active identity from under the TUI.
//
// On every completion that may have landed (success, committed warning, or an
// outcome the daemon may have applied with only the reply lost #4824) it ALSO
// invalidates the retained project picker. The overlay builds its row list
// once at open time and nothing here rebuilds it, so the just-deleted project
// would remain a selectable row; Enter would re-commit a switch into the
// deleted project and revive the zombie active scope the rescope cleared.
// Retained includes a picker hidden behind its own D-launched delete
// confirmation (stateConfirm): the invalidation fires whatever the model's
// state so the confirmation's cancel cannot restore the stale rows. A
// definitive refusal leaves the picker open: nothing reached the daemon, so
// the project is still registered and its rows are accurate. This mirrors the
// rebind flow, which closes the picker on every owned async outcome.
func (m *home) handleProjectDeleted(msg projectDeletedMsg) (tea.Model, tea.Cmd) {
	// A delete completion of the project a pending switch targets cancels that
	// switch — whatever the delete's outcome. switchProject (#7379) fetches the
	// target's snapshot off the event loop and commits only when the reply lands,
	// so a delete whose round-trip completes in that window leaves the fetch still
	// in flight; the reply's guard is generation-only, and the daemon answers a
	// deregistered repoID with a successful empty snapshot, so the stale reply
	// would otherwise pass the check and commitProjectSwitch would re-scope the
	// TUI onto the project this completion just removed and tombstoned — the
	// zombie active scope. This hazard is live on every outcome that may have
	// landed: clean success, a committed warning, and the unknown-outcome branch
	// below (#4824 — the reply was lost, so the delete may have archived the
	// project's sessions and dropped its registration with only the reply lost),
	// which returns early before the rescope. cancelProjectSwitch nils
	// m.projectSwitch (and cancels its fetch ctx), so the existing gen guard in
	// handleProjectSwitchFetched drops the late reply. The tombstone in
	// goneProjectRepoIDs is NOT consulted from the switch path:
	// refreshSidebarProjects below can run a clean registry read that
	// clearGoneProjectRows uses to drop the tombstone before the fetch reply
	// lands (the switch fetch never registers with noteSnapshotFetchStarted, so
	// preMutationSnapshotFetchInFlight does not retain it), which is why the
	// cancel here — not a tombstone read in the reply handler — is the reliable
	// close. The cancel is keyed on msg.repoID == m.projectSwitch.repo.ID, so a
	// definitive-refusal delete (the fall-through return below) is a no-op for a
	// still-registered target — the switch is for a project that is still there.
	if m.projectSwitch != nil && msg.repoID == m.projectSwitch.repo.ID {
		m.cancelProjectSwitch()
	}
	committedWarning := msg.err != nil && apiclient.IsMutationCommitted(msg.err)
	if msg.err != nil && !committedWarning {
		// The delete may have archived the project's sessions and dropped its
		// registration with only the reply lost (#4824). The TUI is not
		// re-scoped on a guess; the Projects section is re-read, and the user
		// checks it before deleting again.
		if mutationOutcomeUnknown(msg.err) {
			m.refreshSidebarProjects()
			// The delete may have landed with only the reply lost, so an open
			// picker's rows are stale in exactly the way the success path's
			// are: the deleted project would remain a selectable row, and
			// Enter would re-commit a switch into a project the daemon may
			// have removed. Tear it down so the user re-opens (Ctrl+P) to see
			// the refreshed list, mirroring the rebind flow's "outcome
			// unknown" handling. A definitive refusal (the fall-through return
			// below) leaves the picker open: nothing reached the daemon, so
			// the project is still there and its rows are not stale.
			m.invalidateProjectPicker()
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("deleting project '%s'", msg.name), "the projects list", msg.err))
		}
		return m, m.handleError(fmt.Errorf("failed to delete project '%s': %w", msg.name, msg.err))
	}
	// Re-scope when the deleted project was the active one. Evaluated before
	// any scope mutation and captured in rescoped because the teardown below
	// clears m.repoID, so a second read of `msg.repoID == m.repoID` after it
	// would silently invert.
	rescoped := msg.repoID == m.repoID
	if rescoped {
		// Persist the OUTGOING project's pane/selection state under its
		// still-current repoID before any scope field changes, exactly as
		// switchProject does. writeTUIViewState is a no-op once m.repoID is
		// empty, so the order is load-bearing.
		m.flushTUIViewStateBestEffort()
		// Close every open pane (releasing its live termpane attachment) so no
		// pane from the deleted project keeps rendering against the stale
		// scope. The daemon's archive step already tore down the tmux sessions
		// backing those panes, so the pane windows were dead attachments
		// regardless — closing their windows matches switchProject and stops
		// the tab-pane watcher from lingering in its "Session lost" fallback.
		for _, p := range append([]*store.OpenPane(nil), m.store.OpenPanes()...) {
			m.closePaneWindow(p)
		}
		m.store.ResetInstances()
		// ResetInstances drops every row but leaves their *session.Instance
		// pointers behind as keys in m.adoptedSnapshotOps. In an active-project
		// switch the next snapshot (scoped to the new repoID) calls pruneTo, but
		// here the re-scope clears m.repoID into registry mode, where
		// handleSnapshot deliberately skips reconcileSnapshot — the only path
		// that calls pruneTo (#3005). Prune explicitly so entries for the
		// deleted project's rows do not pin them in memory indefinitely while
		// the TUI stays in registry mode.
		m.adoptedSnapshotOps.pruneTo(m.store.GetInstances())
		m.initialPaneOpened = false
		m.hasLastTUIViewState = false
		m.repoID = ""
		m.repoRoot = ""
		m.sidebar.SetProjectName("")
		m.syncProjectChipColor()
		// The in-repo config, hooks, and program are scoped to the deleted
		// project; clear them so nothing from it leaks into the registry-mode
		// TUI (#1686/#2138). The global default_program is what a project that
		// expresses no preference — and registry mode — resolve to, exactly
		// as newHome and switchProject's failure branch set it.
		m.store.SetHookCount(0)
		m.hooksPane.SetCommands(nil)
		if m.appConfig != nil {
			m.program = m.appConfig.DefaultProgram
		}
		m.programFollowsConfig = true
		// Tasks are per-project and LoadTasksForCurrentRepo needs a cwd repo,
		// so with no active project the automations strip is empty — not
		// errored — until a project is selected, matching the empty session
		// rail. Reset (not Set) so a held edit against the deleted project's
		// list does not follow the user into registry mode.
		m.store.SetTasks(nil)
		sp := m.automations.TaskPane()
		sp.ResetTasks(nil)
		// ResetTasks clears the backing list but leaves a held create/edit
		// form's `creating` and `hasFocus` set; the form captured its editPath
		// at EnterCreateMode time — the active project's repo root in remote
		// mode (seeded via SetCreateDefaultPath from m.repoRoot, itself sourced
		// from the daemon's registry), this machine's cwd locally — so a draft
		// submitted AFTER the rescope clears m.repoID would persist a task
		// pinned to the deleted project's path and its scheduler entry could
		// recreate sessions for it. Drop the seed too (it named the deleted
		// project's root), then SetFocus(false) cancels the form (clears
		// creating/editing/pendingCreate/pendingTrigger), matching the intent
		// the comment above already claims. The hooks overlay's save target is
		// m.repoRoot — already empty here — so a held hook add/edit would
		// either error or land in the wrong place; close it the same way.
		sp.SetCreateDefaultPath(m.repoRoot) // "" here, as above
		sp.SetFocus(false)
		m.hooksPane.SetFocus(false)
		// State overlays scoped to the deleted project (stateTasks/stateHooks)
		// keep their overlay rendered against the cleared identity once
		// m.repoID is empty. Close them so neither the task create form nor
		// the hooks editor stays pinned to a project the user just removed.
		if m.state == stateTasks || m.state == stateHooks {
			m.state = stateDefault
		}
	}
	// The completion CONFIRMED the deletion: the row's registry identity is
	// dead even where the refresh's read lands degraded and cannot prove the
	// record's absence. Tombstone it before the refresh, so a preserving merge
	// cannot resurrect the row from the last-known set (#7522 review). In
	// remote mode the cache the degraded polls re-emit from drops the record
	// too — the same confirmed-mutation bookkeeping noteTaskRemoved applies
	// to the task channel (#7522 review).
	m.noteProjectDeleted(msg.repoID)
	m.remote.noteProjectRemoved(msg.repoID)
	m.refreshSidebarProjects()
	if rescoped {
		// Re-home focus on the tree (the rail is now empty — a focused pane
		// region just vanished with the closed panes) and re-solve the grid so
		// the cleared project rows and closed pane regions stop reserving
		// space. Runs after refreshSidebarProjects so the grid sizes against
		// the new, scope-cleared project list, matching switchProject's order.
		m.focusTreeForNav()
		m.relayout()
		// The Sessions tree is empty after the rescope, so focus on its rail
		// leaves `j`/`k` and Enter inert. When other projects remain, land
		// focus on the Projects section instead — the only directly
		// actionable region in registry mode — matching newHome's
		// registry-mode initialization. Ring.Focus refuse to leave the
		// Projects region hidden (the grid hides it for <=1 row), so this is
		// a no-op when the section is not visible.
		if m.projects.HasProjects() {
			m.ring.Focus(layout.RegionProjects)
			m.syncFocus()
		}
	}
	// Invalidate the retained project picker now that the delete has
	// completed. The overlay builds its row list once at open time
	// (pre-selecting the active project) and nothing here rebuilds it, so the
	// deleted project would remain a selectable row; Enter would then run the
	// normal switch flow (repoContextForSelection still resolves — delete
	// leaves the git repo on disk in local mode, and remote mode fabricates a
	// context from the row without a registry re-check) and re-commit a
	// switch into the project just deleted, reviving the zombie active scope
	// the rescope above cleared. "Retained" covers a picker hidden behind its
	// own D-launched delete confirmation (stateConfirm) too: the
	// confirmation's OnCancel restores stateSwitchProject, and without the
	// invalidation it would re-show the stale rows (#7525 review).
	// Mirroring the rebind flow, which closes the picker on every owned async
	// outcome, the delete tears the stale picker down; a subsequent Ctrl+P —
	// or that confirmation's cancel — rebuilds rows from the refreshed list
	// at open time. Runs after the rescope/refresh/focus block so those run
	// against a fully-loaded model, then the close re-homes state/focus to
	// default.
	m.invalidateProjectPicker()
	success := m.showTransientMessage(deleteProjectResultMessage(msg.name, msg.archived, msg.killed))
	if committedWarning {
		return m, tea.Batch(success, m.handleError(msg.err))
	}
	return m, success
}
