package app

import (
	"fmt"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/projectclone"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// showProjectPickerOverlay opens the project switcher (#1461): every repo af has
// seen — the current project, repos with tracked sessions, and the registry —
// each with its session count, plus a "+ Add project…" affordance for
// registering a new repo on the fly. The picker navigates like the instances
// rail (up/k, down/j over the full list); there is no search.
func (m *home) showProjectPickerOverlay() (tea.Model, tea.Cmd) {
	projects, registryDegraded, snapshotErr := m.buildProjectListWithSnapshotStatus()
	m.projectPickerOverlay = overlay.NewProjectPickerOverlay(projects, m.repoRoot)
	m.projectPickerOverlay.SetDegraded(registryDegraded)
	// Surface the snapshot-fetch failure as a first-class degraded state so
	// the destructive D path can gate on it: a fetch failure zeros every
	// project's live count, and the consent copy reads those counts, so the
	// dialog could otherwise claim "no live sessions" for a project whose
	// live sessions the daemon will still archive and tear down (#1973/#1985).
	m.projectPickerOverlay.SetSnapshotDegraded(snapshotErr != nil)
	if isRemoteTarget() {
		// The picker's registry rows come from the LOCAL config.ListProjects
		// and its path input resolves on THIS filesystem, but a rebind would
		// land on the REMOTE daemon's registry — where the prj_ id likely
		// does not exist, or worse, names a different record. Observation and
		// mutation must come from the same daemon (#3626's rule); until the
		// switcher reads the remote registry too, rebind stays local-only and
		// the remote repair is `af projects rebind` on the daemon host.
		m.projectPickerOverlay.SetRebindDenied("local registry — `af projects rebind` on daemon host")
	}
	m.projectPickerOverlay.SetWidth(60)
	m.layoutProjectPickerOverlay()
	m.state = stateSwitchProject
	return m, nil
}

// switchToProjectRoot resolves a Projects-section row's repo root and switches
// the rail to it, reusing the #1461 switchProject path. repoID and checkoutID
// are the row's recorded identity; in local mode repoContextForSelection
// refuses to switch when the checkout at root is not the one the row recorded
// (a stale row whose checkout was replaced, re-initialized in place, or absorbed
// by an enclosing repo), so the rail cannot be silently re-scoped onto a foreign
// checkout. A root that no longer resolves (repo moved/removed) surfaces an
// error rather than silently doing nothing. Switching to the already-active
// project is a no-op inside switchProject.
func (m *home) switchToProjectRoot(root, repoID, checkoutID string) (tea.Model, tea.Cmd) {
	repo, err := m.repoContextForSelection(root, repoID, checkoutID)
	if err != nil {
		return m, m.handleError(fmt.Errorf("cannot open project %q: %w", filepath.Base(root), err))
	}
	return m.switchProject(repo)
}

// handleStateSwitchProject routes key events to the project picker overlay and
// consumes its outcomes: an add request (validate + register + switch), a chosen
// existing project (switch), or a cancel (close).
func (m *home) handleStateSwitchProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// A pending rebind makes the picker's form consume every key so nothing can
	// race a second mutation — which would include the always-on Ctrl+C hard
	// exit, leaving a TUI whose daemon call has stalled impossible to quit.
	// Quitting is safe mid-flight: the daemon owns the write, not this process.
	if msg.String() == "ctrl+c" && m.projectPickerOverlay.RebindPending() {
		return m.handleQuit()
	}
	if msg.String() == "D" {
		if proj, ok := m.projectPickerOverlay.HighlightedProject(); ok {
			// The picker's session counts come from the cross-repo snapshot
			// buildProjectListWithSnapshotStatus fetches on Ctrl+P; a fetch
			// failure zeros every project's count, and
			// deleteProjectConfirmMessage's "total == 0" consent branch is "It
			// has no live sessions — it just leaves the projects list" — a
			// destructive action consented to on copy the
			// data behind it never confirmed while the daemon still archives
			// and tears down whatever live sessions actually exist (#1973/#1985).
			// Fail closed like switchProject does on its own snapshot fetch:
			// refuse the verb with a notice and keep the picker open. The user
			// re-opens it (a fresh Ctrl+P triggers a fresh fetch) to retry once
			// the daemon is healthy.
			if m.projectPickerOverlay.SnapshotDegraded() {
				return m, m.handleNotice(deleteProjectUncheckedError(proj.Name,
					"close the picker (Esc) and reopen it (Ctrl+P) to retry"))
			}
			model, cmd := m.handleDeleteProject(ui.SidebarProject{RepoID: proj.RepoID, Name: proj.Name, Root: proj.Root, SessionCount: proj.SessionCount, InPlaceCount: proj.InPlaceCount}, m.projectPickerOverlay.SnapshotDegraded())
			if m.state == stateConfirm && m.confirmationOverlay != nil {
				// Cancel returns to the picker underneath — while it IS still
				// the picker this dialog opened over. A delete completing
				// while the confirmation is open invalidates the retained
				// overlay (invalidateProjectPicker): its rows were captured
				// before that delete and cannot be shown again. The pointer
				// check is how cancel tells its own picker from one the
				// completion tore down; an invalidated one is replaced by a
				// fresh build — the same fetch Ctrl+P performs — so Esc still
				// returns to a picker, just one whose rows postdate the delete,
				// never the captured set that could re-enter the deleted
				// project.
				picker := m.projectPickerOverlay
				m.confirmationOverlay.OnCancel = func() {
					if m.projectPickerOverlay == picker {
						m.state = stateSwitchProject
					} else {
						m.showProjectPickerOverlay()
					}
				}
			}
			return model, cmd
		}
	}

	shouldClose := m.projectPickerOverlay.HandleKeyPress(msg)

	// Add-project submit: validate app-side (the overlay must not shell out to
	// git). An invalid path stays open with an inline error; a valid one is
	// registered and switched to.
	if path, ok := m.projectPickerOverlay.TakeAddRequest(); ok {
		return m.handleAddProject(path)
	}

	// Rebind submit: the overlay stays open while the daemon answers so a
	// rejection is corrected inline, mirroring the add flow's error handling.
	if req, ok := m.projectPickerOverlay.TakeRebindRequest(); ok {
		return m.handleRebindProject(req)
	}

	if !shouldClose {
		return m, nil
	}

	var target *config.RepoContext
	if proj, ok := m.projectPickerOverlay.SelectedProject(); ok {
		repo, err := m.repoContextForSelection(proj.Root, proj.RepoID, proj.RegistryCheckoutID)
		if err != nil {
			m.closeProjectPicker()
			return m, m.handleError(fmt.Errorf("cannot open project %q: %w", proj.Name, err))
		}
		target = repo
	}
	m.closeProjectPicker()
	if target != nil {
		return m.switchProject(target)
	}
	return m, nil
}

// handleAddProject validates a user-entered repo path, switches to it immediately,
// and registers it in the #2355 project registry through the daemon OFF the event
// loop. A path that is not a git repository keeps the overlay open with an inline
// error rather than dismissing the user's typing.
func (m *home) handleAddProject(path string) (tea.Model, tea.Cmd) {
	if projectclone.LooksLikeURL(path) {
		// A git URL (W9.10) is cloned by the DAEMON, on its host, so there is
		// nothing to probe or switch to here: the project appears in the list
		// when the registration lands.
		url := strings.TrimSpace(path)
		if err := projectclone.Validate(url); err != nil {
			m.projectPickerOverlay.SetAddError(err.Error())
			return m, nil
		}
		m.closeProjectPicker()
		return m, func() tea.Msg {
			return projectAddedMsg{root: url, byURL: true, err: registerProjectURLThroughDaemon(url)}
		}
	}
	if isRemoteTarget() {
		return m.handleRemoteAddProject(path)
	}
	repo, err := config.RepoFromPath(config.ExpandTilde(path))
	if err != nil {
		// A probe that never answered says nothing about what the user typed
		// (#3504): tell them it is worth retrying instead of rejecting the path.
		if config.RepoProbeUnanswered(err) {
			// The path the user typed is rendered on the line directly above
			// this one, and the overlay is narrow: repeating it here pushes the
			// actionable half off the end (play-tested — "try again" was the
			// part that truncated).
			m.projectPickerOverlay.SetAddError("could not check — git did not answer; try again")
			return m, nil
		}
		m.projectPickerOverlay.SetAddError(fmt.Sprintf("not a git repository: %s", path))
		return m, nil
	}
	m.closeProjectPicker()
	// Switch NOW (local + fast), and register through the daemon off the event loop —
	// mirroring deleteProjectCmd (#1735). RegisterProject is a daemon round-trip that
	// blocks on the admission-retry window while the daemon warms, so running it inline
	// (as the pre-#2456 in-process file write did) would freeze the TUI on this
	// keystroke. The switch does not depend on the write: the active project already
	// shows (buildProjectListFrom seeds it from m.repoRoot); the registry write only
	// has to persist for the switcher union and the next launch, and handleProjectAdded
	// refreshes the section when it lands.
	model, switchCmd := m.switchProject(repo)
	return model, tea.Batch(switchCmd, m.addProjectCmd(repo.Root))
}

// addProjectCmd registers a project through the daemon — the single writer (#960) —
// off the event loop (#2456), mirroring deleteProjectCmd, and reports completion. It
// forwards the LOCALLY-resolved absolute root, not the raw input, so a relative path
// cannot re-resolve against the daemon's cwd (#2491). The receiver is unused (like
// deleteProjectCmd's), kept for symmetry with the sibling verb.
func (m *home) addProjectCmd(root string) tea.Cmd {
	return func() tea.Msg {
		return projectAddedMsg{root: root, err: registerProjectThroughDaemon(root)}
	}
}

// handleProjectAdded finalizes an async add-project (#2456). On success it refreshes
// the Projects section so the newly-registered project appears in the switcher union
// even when the repo has no sessions. A failure is NON-FATAL — the switch already
// happened; the registration just won't persist for the next launch — and is surfaced
// as a warning rather than an error box, matching the pre-#2456 best-effort write.
func (m *home) handleProjectAdded(msg projectAddedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil && msg.byURL && !mutationMayHaveLanded(msg.err) {
		// Nothing else on screen says the clone failed, and the user waited on it.
		return m, m.handleError(fmt.Errorf("could not add project %s: %w", msg.root, msg.err))
	}
	if msg.err != nil {
		// A registration that may have landed is re-read rather than assumed
		// either way (#4824): the Projects section shows it if the daemon
		// recorded it, and the message says the outcome is unknown instead of
		// staying silent the way a definite failure does.
		if mutationMayHaveLanded(msg.err) {
			log.WarningLog.Printf("project %s registration outcome unknown: %v", msg.root, msg.err)
			m.refreshSidebarProjects()
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("adding project %s", msg.root), "the projects list", msg.err))
		}
		log.WarningLog.Printf("failed to register project %s in the registry: %v", msg.root, msg.err)
		if isRemoteTarget() {
			// Nothing else happened for the user to see: the remote add does not
			// switch first, so a quiet log line would read as success.
			return m, m.handleError(fmt.Errorf("could not add project %s on the daemon: %w", msg.root, msg.err))
		}
		return m, nil
	}
	m.refreshSidebarProjects()
	return m, nil
}

func (m *home) closeProjectPicker() {
	m.projectPickerOverlay = nil
	m.state = stateDefault
}

// invalidateProjectPicker drops the retained project-picker overlay when an
// async delete completes. The overlay builds its row list once at open time
// (pre-selecting the active project), and nothing on the add/delete/rebind
// completion paths rebuilds it, so a project a mutation just removed would
// remain a selectable row; Enter would then re-commit a switch into the deleted
// project, reviving the zombie active scope the #4741 rescope had just cleared.
//
// "Retained" is broader than "open": a picker launched `D` stays live
// underneath its own delete confirmation (stateConfirm) so cancel can return
// to it — a state-scoped close would skip it there, and the confirmation's
// OnCancel would restore stateSwitchProject over the stale rows (#7525
// review). The overlay is therefore dropped whatever the model's state; the
// state reset fires only when the picker was the visible overlay, leaving a
// confirmation or any other view sitting over it alone. What replaces it — if
// anything — is not decided here: an open picker's user re-opens with Ctrl+P,
// and a cancelled picker-confirmation rebuilds through its OnCancel, both
// landing on rows built after the delete — exactly as the rebind flow's "the
// refreshed list is where the user sees what happened" convention prescribes.
//
// Used by handleProjectDeleted to mirror the rebind flow, which closes the
// picker on every owned async outcome. The delete flow carries no ownership
// token (the rebind flow does), so a delete dispatched from one picker
// invalidates one reopened mid-flight; the race rebuilds from the
// still-current registry and dismisses rather than re-enters, so it is a
// transient dismissal rather than the correctness hazard the invalidation
// prevents.
func (m *home) invalidateProjectPicker() {
	if m.projectPickerOverlay == nil {
		return
	}
	m.projectPickerOverlay = nil
	if m.state == stateSwitchProject {
		m.state = stateDefault
	}
}

// resolveSwitchProjectConfig is the incoming project's config read, a seam so
// tests can stand in a config that cannot be read in time.
var resolveSwitchProjectConfig = config.ResolveConfigForRepo

// commitProjectSwitch re-scopes the running TUI to repo in place (#1461) from
// the snapshot switchProject fetched for it: it flushes the outgoing project's
// view state, tears down its panes (and their live termpane PTYs), resets the
// projection, then re-primes everything — sidebar, tasks, hooks, view state —
// from the new project's snapshot, which the daemon already filters by repoID
// (so the sidebar shows ONLY the new project). New sessions/tabs then target the
// new repoRoot. Everything here is unconditional mutation with no way back, which
// is why it runs only once the fetch has succeeded (#1788).
func (m *home) commitProjectSwitch(repo *config.RepoContext, data []session.InstanceData, skipped []daemon.SkippedRepo) (tea.Model, tea.Cmd) {
	// Fold the incoming project's skipped set into the retained set before the
	// scope flips (#6986): rows and skip state came from the one response, and
	// a skipped project just entered must never look like a clean empty one.
	m.mergeSkippedReposFor(repo.ID, skipped)

	// Persist the OUTGOING project's pane/selection state under its still-current
	// repoID before anything changes.
	m.flushTUIViewStateBestEffort()

	// Close every open pane (releasing its live termpane attachment) so no stale
	// pane from the previous project can render against the new repo.
	for _, p := range append([]*store.OpenPane(nil), m.store.OpenPanes()...) {
		m.closePaneWindow(p)
	}
	m.store.ResetInstances()
	m.initialPaneOpened = false
	m.hasLastTUIViewState = false
	// Drop a deferred TUI view-state restore stashed for the OUTGOING project
	// when its cold start failed (#8583). flushTUIViewStateBestEffort above
	// stayed gated to protect that project's saved layout on disk, but the
	// pending state is now stale: the incoming project's snapshot already
	// succeeded, so restoreTUIViewStateOnLaunch below re-primes from the new
	// repo's own saved state. Leaving it set would apply the outgoing repo's
	// panes/selection/focus to the incoming store on the next successful
	// poll — resolveTUIStateInstance falls back to titles, so identically
	// named sessions would acquire them and a later persist would write them
	// under the new repoID.
	m.pendingTUIRestoreState = nil
	// Drop the outgoing project's visibility state so the incoming restore
	// consumes a fresh auto-hide baseline (#1535). closePaneWindow removes each
	// pane from the store but leaves m.visiblePanes pointing at the (now
	// closed) outgoing panes; on the switch path the restore-time relayout
	// runs at REAL terminal dimensions — not the (0,0)→fallback→nil the
	// cold-launch contract assumes — so a non-empty previousVisible keeps the
	// len(previousVisible)==0 gate in relayout() from firing. The baseline is
	// never consumed, restored panes that do not fit are silently auto-hidden,
	// and the lingering baseline can later raise a misattributed notice on an
	// unrelated fallback→recovery resize. Clearing both fields here makes the
	// switch-path restore behave exactly like cold launch: the first sized
	// relayout sees an empty previousVisible, consumes the baseline the
	// incoming restore seeds, and surfaces the "X hidden — too narrow" notice
	// for any restored pane the terminal cannot fit.
	m.visiblePanes = nil
	m.restoredPaneBaseline = nil

	m.repoID = repo.ID
	m.repoRoot = repo.Root
	m.repoIdentityRoot = repo.IdentityRoot
	m.sidebar.SetProjectName(filepath.Base(repo.Root))
	m.syncProjectChipColor()
	// The skipped-repo standing line was composed under the outgoing scope —
	// its labels resolve through m.repoID, which only now points at the
	// incoming project. Recompose so an incoming skipped repo names its root.
	m.applyStandingNotice()

	// Re-resolve the new project's default program for future sessions.
	// BranchPrefix and other machine preferences are global-only, so they do not
	// change on switch.
	//
	// m.program is PROJECT-scoped state, so every path out of this block must
	// land on a value derived from the INCOMING project: its own default_program
	// when it sets one, the global default otherwise. What none of them may do is
	// leave the OUTGOING project's program in place — task creation falls back to
	// m.program without re-resolving config and PERSISTS it into tasks.json, so a
	// carried-over value silently runs this project's tasks under the previous
	// project's agent (#2138). Session creation is separately covered:
	// preflightSessionCreate re-resolves and blocks.
	//
	// Every branch below derives the value from config, so it follows config from
	// here on (#4889): a launch --program flag scoped the launch project and is
	// replaced by the incoming project's resolution, exactly as it always was.
	m.programFollowsConfig = true
	if isRemoteTarget() {
		// The project's in-repo config is on the daemon's host. Resolving it
		// from THIS machine would read an unrelated (or absent) file, so the
		// program falls back to the global default and the hooks pane is empty
		// (a hooks save is refused in remote mode).
		if m.appConfig != nil {
			m.program = m.appConfig.DefaultProgram
		}
		m.programUnknown = false
		m.store.SetHookCount(0)
		m.hooksPane.SetCommands(nil)
		m.hooksPane.SetReadOnly(remoteHooksReadOnlyReason())
	} else if resolved, err := resolveSwitchProjectConfig(repo); err == nil {
		// A local project has an on-this-machine checkout, so the hooks pane is
		// editable again — clear any read-only reason registry mode (or, via the
		// remote branch above, a prior remote target) left on it. SetReadOnly("")
		// is a no-op when the pane is already editable, and does not discard.
		m.hooksPane.SetReadOnly("")
		m.programUnknown = false
		// A project that sets no default_program already arrives here as the
		// global default: ResolveConfig seeds DefaultProgram from the global
		// config and only overwrites it with a non-empty in-repo value, and a
		// global config that loaded successfully always carries a valid — hence
		// non-empty — default_program (validateConfig runs it through
		// ValidateProgramEnum, which rejects ""). The empty case is therefore
		// unreachable today; the else keeps the rule above true by construction
		// rather than by that chain of reasoning holding forever.
		if resolved.DefaultProgram != "" {
			m.program = resolved.DefaultProgram
		} else if m.appConfig != nil {
			m.program = m.appConfig.DefaultProgram
		}
		m.store.SetHookCount(len(resolved.PostWorktreeCommands))
		m.hooksPane.SetCommands(resolved.PostWorktreeCommands)
	} else {
		// Same: the incoming local project's checkout is on this machine even
		// though its config could not be read, so the pane is editable (an add
		// would save to the new m.repoRoot). Clear the registry/remote reason.
		m.hooksPane.SetReadOnly("")
		log.WarningLog.Printf("switch project: failed to resolve config for %s: %v", repo.Root, err)
		// Clear the hooks pane so the OUTGOING project's hooks cannot leak into
		// the new project. m.repoRoot already points at the new project, so a save
		// from a stale pane would write the previous project's hooks into this
		// project's in-repo config (#1686). At startup the pane starts empty, so
		// this only matters on an in-place switch.
		m.store.SetHookCount(0)
		m.hooksPane.SetCommands(nil)
		// Same reasoning for the program (#2138): a config we cannot parse tells
		// us nothing about this project's preference, so fall back to the global
		// default — the value a project that expresses no preference gets. This
		// branch is where the leak actually shipped, because it was the one path
		// that left m.program untouched.
		//
		// A config that could not be READ in time is different: the project may
		// well express a preference, and the global default is not it. Hold no
		// default at all, and mark it, so the form asks the daemon rather than
		// show — and, with an account chosen, pin — the global agent as this
		// project's (#7079).
		switch {
		case config.ResolveWentUnanswered(err):
			m.program = ""
			m.programUnknown = true
		case m.appConfig != nil:
			m.program = m.appConfig.DefaultProgram
			m.programUnknown = false
		}
	}

	// Re-prime the projection from the snapshot fetched above (scoped to the new
	// repoID by the daemon — no cross-repo bleed). Persisted remote-hook sessions
	// arrive on this snapshot too. Materializing cannot fail as a whole: an
	// unrestorable record is skipped, so the switch is committed from here on.
	m.materializeSnapshot(data)

	if tasks, err := m.activeTasks(repo.Root, repo.ID); err != nil {
		log.WarningLog.Printf("switch project: failed to load tasks for %s: %v", repo.Root, err)
		m.store.SetTasks(nil)
		m.automations.TaskPane().ResetTasks(nil)
	} else {
		m.store.SetTasks(tasks)
		// Reset, not reconcile: an edit held against the outgoing project's
		// list must not follow the user into this one.
		m.automations.TaskPane().ResetTasks(tasks)
	}
	// Re-seed the create form's default path from the incoming project's repo
	// root (a daemon-host path remotely); SetCreateDefaultPath also drops the
	// remembered createPath so the outgoing project's prefill cannot follow.
	m.automations.TaskPane().SetCreateDefaultPath(m.repoRoot)

	m.restoreTUIViewStateOnLaunch()
	// Re-derive the Projects section for the new scope so its active marker and
	// counts follow the switch.
	m.refreshSidebarProjects()
	m.focusTreeForNav()
	m.relayout()
	return m, tea.Sequence(tea.WindowSize(), m.selectionChanged())
}
