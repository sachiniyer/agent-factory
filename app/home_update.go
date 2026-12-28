package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

func (m *home) Update(msg tea.Msg) (_ tea.Model, titled tea.Cmd) {
	defer m.persistTUIViewStateAfter(msg)
	// The terminal title (#8449 TP-5) follows the needs-you count; every message
	// flows through here, and terminalTitleCmd writes only on a change.
	defer func() { titled = m.withTerminalTitle(titled) }()
	// The double-click tracker is only valid within an unbroken run of
	// stateDefault: any modal/overlay excursion between two clicks must
	// invalidate a pre-modal press so it can't pair with a post-modal press
	// into a false double click (#1731). Update is the single chokepoint every
	// message (keyboard-driven modal open/close included) flows through.
	stateBefore := m.state
	defer m.clearStaleClickTrackerAfter(stateBefore)
	switch msg := msg.(type) {
	case hideErrMsg:
		if msg.noticeID == m.transientNoticeID {
			if m.namingNoticePinned(msg.noticeID) {
				return m, m.clearTransientMessageAfterDelay(msg.noticeID)
			}
			// Expire, not Clear: the notice leaves the bar but stays readable
			// through `E details`. Clearing here is what made that key dead 3
			// seconds after every notice (#2618).
			m.errBox.Expire()
		}
	case previewTickMsg:
		// While the user is attached to an instance, the preview/terminal
		// panes are hidden behind the tmux client they detached into. Running
		// selectionChanged here would dispatch refreshPanesCmd (two tmux
		// capture-pane shell-outs against the shared tmux server) every
		// 100ms — exactly the contention that produced the 44s detach hang
		// in #598. Keep the tick alive so the first post-detach iteration
		// fires within ~100ms of clearing the flag, but skip the work.
		//
		// The live-termpane sync rides the same tick (and handles the
		// attached case itself, by closing the attachment): renders are
		// pulled by this existing cadence, never by a termpane-owned loop
		// (#1089 perf guard).
		m.syncLiveTermPane()
		// Hold/renew the daemon delivery-defer lease for the session the user is
		// typing into via the focused embedded interactive pane (#1586). Runs
		// after syncLiveTermPane has settled interactive mode; the RPC is
		// dispatched off the event loop.
		pausePollCmd := m.interactivePollPauseCmd()
		var cmd tea.Cmd
		if !m.attached.Load() {
			// Mark this selectionChanged as the idle refresh tick so the preview
			// path does not steal focus onto the selected instance's open pane
			// while the user drives the focus ring (#1558).
			m.inPreviewTick = true
			cmd = m.selectionChanged()
			m.inPreviewTick = false
		}
		return m, tea.Batch(
			cmd,
			pausePollCmd,
			func() tea.Msg {
				time.Sleep(100 * time.Millisecond)
				return previewTickMsg{}
			},
		)
	case keyupMsg:
		m.menu.ClearKeydownIfMatch(msg.name)
		return m, nil
	case tickRefreshExternalMessage:
		// The tick only PACES the loop; the actual Snapshot fetch runs off the
		// event loop (it can block while a daemon warms up — #829) and comes back
		// as snapshotFetchedMsg, which reconciles and re-arms the tick. Deliberately
		// no reschedule here: re-arming from snapshotFetchedMsg keeps exactly one
		// fetch in flight.
		detachTraceMark("tickRefreshExternalMessage-handler-entry")
		m.snapshotNextAttempt = time.Time{} // the attempt is now, and in flight
		return m, m.fetchSnapshotCmd()
	case snapshotFetchedMsg:
		// Reconcile the sidebar to the daemon's authoritative snapshot on the
		// event loop (sidebar mutation must stay here — #682), then re-arm the
		// pacing tick. No TUI SaveInstances: the snapshot is a read-only mirror of
		// state the daemon already persists, so there is nothing for the TUI to
		// write back — and writing its whole-list view back is exactly the clobber
		// the single-writer model retires (#959/#960).
		detachTraceMark("snapshotFetchedMsg-handler-entry")
		// The poll whose fetch was started in fetchSnapshotCmd is no longer in
		// flight the moment its message reaches the loop: retire it from the
		// in-flight set BEFORE any sidebar refresh, so the landing poll's own
		// observedAtSeq (not a stale "still in flight" entry) is what gates the
		// tombstone clear in applySidebarProjects (#7522 review).
		m.noteSnapshotFetchLanded(msg.mutationSeq)
		// Drop a snapshot fetched for a repo we have since switched away from
		// (#1461): applying its old-repo sessions/tasks would bleed the previous
		// project into the new view. Still re-arm the pacing tick so polling of
		// the now-active repo continues.
		// The target's registry is not repo-scoped, so it is applied even when the
		// rest of the message is dropped below.
		m.remote.apply(msg.remote, msg.remoteSeq)
		if msg.repoID != m.repoID {
			return m, m.armSnapshotTick()
		}
		if isRemoteTarget() {
			// The poll's own task list was computed before any mutation this
			// loop acknowledged meanwhile, so it is never what the pane applies:
			// the cache is, and apply() has already refused to overwrite it with
			// a read older than an acknowledged write. A failed read still shows
			// as unavailable while the last good rows stay.
			msg.tasks, msg.tasksErr = m.activeTasks(m.repoRoot, m.repoID)
			if msg.tasksErr == nil {
				msg.tasksErr = m.remote.tasksErr
			}
		}
		tickStart := time.Now()
		changed := m.handleSnapshot(msg)
		// Live-project out-of-band task changes on the same poll (#1168),
		// independent of the session snapshot's own error path.
		if m.refreshTasks(msg.tasks, msg.tasksErr) {
			changed = true
		}
		// Keep the always-visible Projects section's per-repo counts live from the
		// cross-repo snapshot fetched on the same poll (#1590), so a session
		// created/removed in another repo updates the rows without a project
		// switch. Its own error path leaves the last-known rows intact.
		if m.refreshSidebarProjectsFromPoll(msg.allRepos, msg.allReposSkipped, msg.allReposErr, msg.registry, msg.mutationSeq) {
			changed = true
		}
		detachTrace(tickStart, "snapshotFetchedMsg-reconcile-returned")
		cmds := []tea.Cmd{m.armSnapshotTick()}
		// A save since the last poll dropped a draft whose task was deleted;
		// say so once (#4798). Do not consume the notice while the recovery
		// screen shadows the notice bar: the save that drops a draft can
		// itself raise that screen (a sibling edit's generic failure), and
		// Take clears the only durable copy, so an unguarded poll would
		// swallow the very notice it is the fallback for. Hold it for a
		// frame whose bar is actually painted.
		if m.recovery == nil {
			// Drain every notice a save queued in priority order — a discarded
			// draft (#4798, lost work), a settled draft (#4824, an unconfirmed
			// edit that landed), and a cross-repo retarget (#1836, a save that
			// landed in another project) — and surface them in one message.
			// showTransientMessage replaces the bar, so per-notice Takes would
			// drop every notice but the last: a save that both discards an
			// externally deleted draft and retargets another task to a different
			// repo runs both branches in this tick, and the later Take would
			// clobber the more urgent discarded-work warning after both queues
			// were already cleared. One combined message keeps each notice
			// visible. The Takes always run (they clear the durable copies),
			// so a notice a save raised still drains exactly once.
			notices := []string{
				m.automations.TaskPane().TakeDiscardedDraftNotice(),
				m.automations.TaskPane().TakeSettledDraftNotice(),
				m.automations.TaskPane().TakeCrossRepoRetargetNotice(),
				m.takePendingPaneNotice(),
			}
			// Announce a changed skipped set once: the standing line already
			// carries the condition — this transient lands the FULL text in the
			// retained notice `E details` reads (#6986). It goes INTO the same
			// combined message, not a second SetNotice: SetNotice replaces the
			// visible AND retained slots at once, so a separate notice on this
			// poll would erase the pane notices the Takes just drained before
			// either renders (Codex on #7011). Queued by any writer (poll,
			// picker refresh, project switch) that saw the set change;
			// identical polls do not re-fire it.
			if m.skippedReposNoticeQueued {
				m.skippedReposNoticeQueued = false
				if text := m.skippedReposNoticeText(); text != "" {
					log.InfoLog.Printf("%s", text)
					notices = append(notices, text)
				}
			}
			combined := strings.TrimSpace(strings.Join(notices, " "))
			if combined != "" {
				cmds = append(cmds, m.showTransientMessage(combined))
			}
		}
		if changed {
			// A snapshot poll is a background refresh, not a user action, so its
			// selectionChanged must NOT steal focus onto the selected instance's
			// already-open pane — the same guard previewTickMsg uses (#1558). The
			// pane close/rebind for out-of-band tab/session removals already ran in
			// handleSnapshot above; this selectionChanged only re-derives the
			// preview, which is exactly the focus-steal we gate here (#1603).
			m.inPreviewTick = true
			cmds = append(cmds, m.selectionChanged())
			m.inPreviewTick = false
		}
		return m, tea.Batch(cmds...)
	case taskTriggeredMsg:
		// The daemon-side run (#1169) failed — surface it. On success, give a
		// short positive acknowledgement while the resulting session and updated
		// task status live-project in from the daemon snapshot.
		if msg.err != nil {
			// A run that may have started is never reported as failed: pressing
			// run again would fire it twice (#4820). The snapshot and task polls
			// show whether it ran.
			if mutationMayHaveLanded(msg.err) {
				return m, m.handleError(mutationOutcomeError(
					fmt.Sprintf("running task %q", msg.title), "the sidebar and the task's last run", msg.err))
			}
			return m, m.handleError(fmt.Errorf("failed to trigger task %q: %w", msg.title, msg.err))
		}
		return m, m.showTransientMessage(fmt.Sprintf("triggered %s", msg.title))
	case projectSwitchFetchedMsg:
		return m.handleProjectSwitchFetched(msg)
	case tea.MouseMsg:
		if m.projectSwitch != nil {
			// A switch is loading: a click must not act on the project the user
			// is leaving (#7377).
			return m, nil
		}
		dismissed, endInput := m.beginUserInput()
		defer endInput()
		if dismissed {
			return m, nil
		}
		// First-class mouse (#1024 R4, closes #1025): every event is
		// resolved through the zone registry the last View() rebuilt and
		// dispatched to the region actually under the cursor — clicks
		// select/focus/interact/act, the wheel scrolls the hovered region,
		// and while interactive, events over the live pane's grid forward
		// to the embedded terminal. Purely additive: the keyboard remains
		// fully sufficient.
		return m.handleMouse(msg)
	case tea.KeyMsg:
		if m.projectSwitch != nil {
			// A switch is loading: Esc cancels it, and no other key may act on
			// the project the user is leaving (#7377).
			return m.handleKeyWhileSwitchingProject(msg)
		}
		// A burst of keys from one terminal read is handled key by key (#7015).
		if burst := m.splitNavKeyBurst(msg); burst != nil {
			return m.handleKeyBurst(msg, burst)
		}
		return m.handleKeyInput(msg)
	case tea.WindowSizeMsg:
		return m, m.updateHandleWindowSizeEvent(msg)
	case error:
		return m, m.handleError(msg)
	case runOnEventLoopMsg:
		// Invoked only by test harnesses — lets them read model state from
		// the tea goroutine so it doesn't race with Update mutations.
		msg.fn(m)
		close(msg.done)
		return m, nil
	case enterInteractiveMsg:
		// Deferred by the first-time interactive help screen's dismiss cmd
		// (#1089 PR 2); the pane pointer is re-validated inside.
		cmd := m.activateInteractive(msg.pane)
		// The replay forwards the transition keystroke INTO the pane when — and
		// only when — that key is a plain printable character (#4722 Option 3).
		// Typing a letter at a focused pane enters interactive mode AND types
		// the letter, which is #1576's "start typing immediately" intent kept.
		// Enter — the explicit switch key — is not printable, so it is consumed
		// by the transition and can never again submit whatever sits on the
		// input line. Guarding at this sink rather than at each producer means
		// no future replay source can leak a non-printable key: the
		// host-reserved exit key, control chords and pastes all fail the same
		// check by construction, so the #2413 class (the overlay's own named
		// key replayed into the mode it exits) cannot re-enter here either.
		if msg.replay && m.interactive && isSwitchTypingKey(msg.replayKey) {
			_, replayCmd := m.handleInteractiveKey(msg.replayKey)
			cmd = tea.Batch(cmd, replayCmd)
		}
		return m, cmd
	case beginAttachMsg:
		if msg.run == nil {
			m.attachTransitioning = false
			return m, nil
		}
		return m, msg.run()
	case startKillMsg:
		// The row was already flipped to Deleting synchronously by the kill
		// confirmation; dispatch the slow teardown off the event loop (#844).
		return m, m.killInstanceCmd(msg.target)
	case instanceKilledMsg:
		return m.handleInstanceKilled(msg)
	case killLossCheckedMsg:
		// The kill confirmation's git checks finished off the event loop (#4848);
		// complete the dialog they were started for, if it is still open.
		return m.handleKillLossChecked(msg)
	case daemonRestartRequestedMsg:
		// The restart confirm was accepted; run it off the event loop (it stops a
		// daemon and respawns one), mirroring the kill/archive async dispatch.
		return m, m.restartDaemonCmd()
	case daemonRestartedMsg:
		return m.handleDaemonRestarted(msg)
	case startArchiveMsg:
		// Archive confirmed; run the daemon teardown+move off the event loop
		// (#1028), mirroring the kill dispatch.
		return m, m.archiveInstanceCmd(msg.target)
	case startRestoreMsg:
		// Reprovisioning restore confirmed (#2489); run the daemon restore off the
		// event loop, mirroring the archive dispatch.
		return m, m.restoreInstanceCmd(msg.target)
	case instanceArchivedMsg:
		return m.handleInstanceArchived(msg)
	case startHandoffMsg:
		// Handoff confirmed; run the daemon swap off the event loop, mirroring the
		// kill/archive dispatch — it stops one agent process and starts another.
		// Recheck identity at this final event-loop boundary: a snapshot can land
		// after confirmation produced the message but before Update receives it.
		if m.resolveSessionActionTarget(msg.target) == nil {
			return m, nil
		}
		return m, m.handoffCmd(msg.request)
	case handoffDoneMsg:
		return m.handleHandoffDone(msg)
	case moveCheckedMsg:
		return m.handleMoveChecked(msg)
	case startMoveMsg:
		// The confirm action resolved the target on this same tick.
		return m, m.moveCmd(msg.request)
	case moveDoneMsg:
		return m.handleMoveDone(msg)
	case webListenerNoticeMsg:
		return m.handleWebListenerNotice(msg)
	case instanceRestoredMsg:
		return m.handleInstanceRestored(msg)
	case startDeleteProjectMsg:
		// Delete-project confirmed; run the daemon archive-then-remove off the
		// event loop (#1735), mirroring the archive dispatch. Re-check the one
		// view-completeness guard here too (#6986): a skip that landed between
		// the confirm opening and its answer still refuses the run.
		if err := m.skippedReposGuardRefusal(); err != nil {
			return m, m.handleNotice(fmt.Errorf("delete of project %q refused: %w", msg.name, err))
		}
		return m, m.deleteProjectCmd(msg)
	case projectDeletedMsg:
		return m.handleProjectDeleted(msg)
	case projectAddedMsg:
		return m.handleProjectAdded(msg)
	case projectReboundMsg:
		return m.handleProjectRebound(msg)
	case rebindConflictSnapshotMsg:
		return m.handleRebindConflictSnapshot(msg)
	case limitRetriedMsg:
		return m.handleLimitRetried(msg)
	case attentionDismissedMsg:
		return m.handleAttentionDismissed(msg)
	case questionLoadedMsg:
		return m.handleQuestionLoaded(msg)
	case questionAnsweredMsg:
		return m.handleQuestionAnswered(msg)
	case answeredQuestionsLoadedMsg:
		return m.handleAnsweredQuestionsLoaded(msg)
	case proposalsLoadedMsg:
		return m.handleProposalsLoaded(msg)
	case proposalActedMsg:
		return m.handleProposalActed(msg)
	case movedUnderMsg:
		return m.handleMovedUnder(msg)
	case docsDetailMsg:
		return m.handleDocsDetail(msg)
	case docsTextMsg:
		return m.handleDocsText(msg)
	case handoffDeliveryConfirmedMsg:
		return m.handleHandoffDeliveryConfirmed(msg)
	case configAgentSpawnedMsg:
		return m.handleConfigAgentSpawned(msg)
	case configAgentDoneMsg:
		return m.handleConfigAgentDone(msg)
	case handoffAccountsLoadedMsg:
		return m.handleHandoffAccountsLoaded(msg)
	case accountsLoadedMsg:
		return m, m.handleAccountsLoaded(msg)
	case quotaLoadedMsg:
		m.handleQuotaLoaded(msg)
		return m, nil
	case hostCheckDoneMsg:
		m.handleHostCheckDone(msg)
		return m, nil
	case accountRegisteredMsg:
		return m, m.handleAccountRegistered(msg)
	case accountLoginStartedMsg:
		return m.handleAccountLoginStarted(msg)
	case accountLoginDoneMsg:
		return m.handleAccountLoginDone(msg)
	case repaintAfterDetachMsg:
		// Trigger an immediate repaint with whatever content is already
		// cached on the panes (rendered when bubbletea's main loop calls
		// View() after this Update returns), and kick off the async
		// preview/terminal refresh so fresh content lands within a few
		// milliseconds. selectionChanged() also dispatches the captures
		// off the event loop, so this handler returns instantly.
		detachTraceMark("repaintAfterDetachMsg-handler-entry")
		// The post-detach repaint must be immediate: reset the per-pane
		// capture throttle so every visible pane's capture dispatches now
		// instead of waiting out paneCaptureMinInterval (#1088 — the
		// single-pane path was unthrottled and repainted instantly).
		m.lastPaneCapture = make(map[int]time.Time)
		cmd, dispatchedCapture := m.selectionChangedCmds()
		detachTraceMark("repaintAfterDetachMsg-handler-exit")
		// The watchdog armed in attachOverlayCallback is normally ended when
		// the post-detach paint completes (panesRefreshedMsg). That msg is
		// only emitted by refreshPaneBindingCmd, which selectionChanged
		// dispatches only for visible open panes NOT rendered through a live
		// termpane attachment. With no pane to refresh — an empty workspace,
		// every pane pruned while the user was attached (#683), or every
		// visible pane live-skipped because the queued post-detach
		// previewTickMsg's syncLiveTermPane re-bound a live attachment to
		// each of them (#1089) — no panesRefreshedMsg ever arrives, and the
		// watchdog would fire a spurious goroutine dump after
		// slowDetachThreshold even though there was nothing to capture.
		// Cancel it here: a nil cmd, no visible panes, OR a panesRefresh
		// that dispatched no capture work means the detach already completed
		// everything it was going to paint. The last clause covers the case
		// the prior guard missed — a non-nil cmd whose only payload is a
		// non-capture notice timer from updatePanePreview's already-open-tab
		// branch (consumePaneAutoHideStatus); tea.Batch collapses that down
		// to the timer itself so the old cmd==nil / len==0 checks did not
		// fire and the watchdog stayed armed to dump at 2s (#4020).
		if cmd == nil || len(m.visiblePanes) == 0 || !dispatchedCapture {
			endDetachWatchdog()
		}
		return m, cmd
	case panesRefreshedMsg:
		// The refresh cmd already wrote captured content into the mutex-
		// guarded pane state. Returning here causes bubbletea to invoke
		// View() again, which renders the now-fresh content.
		detachTraceMark("panesRefreshedMsg-handler-entry")
		// End the slow-detach watchdog: the post-detach paint completed,
		// so any in-flight watchdog should stop. No-op when no detach is
		// currently in flight.
		endDetachWatchdog()
		m.syncScrollHint()
		return m, nil
	case panePreviewStaleExpiredMsg:
		m.expireStalePanePreview(msg)
		return m, nil
	case backendCatalogMsg:
		// The naming form's backend field asked the daemon which backends this repo
		// can use (#1933); open the picker over the answer, if the form is still open.
		if m.deferNamingReply(msg, msg.naming) {
			return m, nil
		}
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleBackendCatalog(msg) })
	case accountRegistryMsg:
		// The naming form's account field asked the daemon which credential accounts
		// it holds (#3844); open the picker over the answer, if the form is still
		// open ON THE SAME PROGRAM — see handleAccountRegistry.
		if m.deferNamingReply(msg, msg.naming) {
			return m, nil
		}
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleAccountRegistry(msg) })
	case accountDefaultMsg:
		// The naming form asked which account this PROJECT would apply to a create
		// that names none (#3386); preselect it, so the default is visible and
		// changeable rather than applied in silence.
		if m.deferNamingReply(msg, msg.naming) {
			return m, nil
		}
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleAccountDefault(msg) })
	case remoteDefaultMsg:
		// A remote target's form opened with the LOCAL default as a guess; this
		// reply carries the daemon's resolved default_program for the project
		// (#4889 review), so the field can show the program the implicit create
		// will actually run.
		if m.deferNamingReply(msg, msg.naming) {
			return m, nil
		}
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleRemoteDefault(msg) })
	case instanceStartedMsg:
		// A create that answers after the TUI switched away from its project is
		// applied to that project, not this one (#7381).
		if msg.repoID != m.repoID {
			return m.handleCreateInOtherProject(msg)
		}
		// The user may have navigated elsewhere while the instance was
		// starting. Don't yank their selection or pop a modal onto them. A
		// pending project switch is the user leaving this project, whatever is
		// still selected (#7379).
		userStillWatching := !m.leavingProject() && m.state == stateDefault && m.sidebar.GetSelectedInstance() == msg.instance

		if msg.err != nil {
			// Remove the *specific* instance that failed, by title. The old
			// code did m.sidebar.Kill() after SelectInstance(msg.instance),
			// which would have killed whatever the user was currently
			// looking at if we skipped the re-select. Backend.Start already
			// cleans up tmux/worktree on failure (see backend_local.go
			// defer), so there is nothing more to tear down here.
			//
			// Capture the user's current selection before the remove so we
			// can restore it afterwards. RemoveInstanceByTitle shifts the
			// instances slice, which can bump selectedIdx onto a different
			// row when the removed instance preceded the selected one.
			priorSelection := m.sidebar.GetSelectedInstance()
			m.store.RemoveInstanceByTitle(msg.instance.Title)
			if priorSelection != nil && priorSelection != msg.instance {
				m.sidebar.SelectInstance(priorSelection)
			}
			// No instances.json write: the failed instance was a Loading
			// placeholder, which is never persisted, and the daemon is the sole
			// writer (#960 PR 4). Removing the in-memory row is the whole cleanup.

			// The create may have landed with only its reply lost (#4820). The
			// draft is NOT re-armed — resubmitting it would create a second
			// session — and the removed placeholder is not a claim either way:
			// the next snapshot poll adds the session back if the daemon made it.
			if mutationMayHaveLanded(msg.err) {
				action, where := m.outcomeScope(fmt.Sprintf("creating session %q", msg.instance.Title), msg.repoID, msg.repoRoot)
				return m, tea.Batch(m.handleError(mutationOutcomeError(action, where, msg.err)),
					m.selectionChanged())
			}

			var restoreCmd tea.Cmd
			if msg.draft != nil {
				m.keepFailedCreate(&msg)
				if userStillWatching {
					_, restoreCmd = m.restoreFailedCreate()
				}
			}
			detail := "Your input is retained. " + msg.err.Error()
			action := "Press any key to return to the form."
			if !userStillWatching {
				where := "this project"
				if m.leavingProject() {
					// This lands on the bar beside "Loading <other>…", and can
					// outlast the switch: name the project it belongs to.
					where = filepath.Base(m.repoRoot)
				}
				detail += " The next create in " + where + " reopens the failed draft."
				action = "Press any key to continue."
			}
			return m, tea.Batch(m.showSessionRecovery(msg.instance.Title, msg.repoID, msg.repoRoot, "Cannot create session", detail, action, msg.err), m.selectionChanged(), restoreCmd)
		}

		started := msg.instance
		if msg.started != nil {
			started = msg.started
		}
		// A successful Replace now maintains the repos map itself (#971: it
		// decrements the outgoing row's repo and registers the replacement's), so
		// the explicit RegisterRepoForInstance below must be skipped on that path or
		// it would double-count. The other paths (in-place start of an already-present
		// Loading row, or a fresh add) need the explicit registration: the placeholder
		// was added before it was started, so its AddInstance finalize registered
		// nothing (RepoName fails until started), and no presence-changing primitive
		// runs here to register it now.
		swapped := false
		if started != msg.instance {
			if m.store.ReplaceInstance(msg.instance, started) {
				swapped = true
			} else if !m.store.ContainsInstance(started) {
				// The Loading placeholder may have been swapped for a
				// disk-built copy of this same session by a background sync
				// while the start RPC was in flight; both Replace and
				// Contains are pointer-based and miss it. Adding
				// unconditionally would leave two sidebar rows — and two
				// persisted records — for one session (#808), so replace any
				// same-title row instead.
				if m.store.ReplaceInstanceByTitle(started.Title, started) {
					swapped = true
				} else {
					m.store.AddInstance(started)
				}
			}
		} else if !m.store.ContainsInstance(started) {
			m.store.AddInstance(started)
		}

		_ = started.Transition(session.ConfirmLive())
		if !swapped && started.Capabilities().Workspace == session.WorkspaceLocalWorktree {
			m.store.RegisterRepoForInstance(started)
		}
		// Version skew on the account field (#3844 constraint 5): a daemon predating
		// account support drops it silently, and the row is about to be shown — and
		// reported by every later surface — as the session the user asked for. Raised
		// AFTER the row is in the store on purpose: the session EXISTS, so the message
		// names it as something to remove rather than pretending the create failed.
		// Batched into whichever return path runs below, including the one for a user
		// who has navigated away: a wrong identity is not a message to skip because
		// the user is looking elsewhere.
		var accountSkew tea.Cmd
		if err := accountSkewRefusal(msg.account, started); err != nil {
			accountSkew = m.handleError(err)
		}
		if !userStillWatching {
			// User moved on — update status silently and keep their current
			// focus. The instance flips from Loading to Running in the
			// sidebar on its own.
			return m, tea.Batch(accountSkew, tea.WindowSize(), m.selectionChanged())
		}

		// Re-pin the sidebar cursor onto the started session after the swap,
		// mirroring the snapshot-reconcile swap path's pre-pin in app/sync.go.
		// ReplaceInstance silently re-points the display binding to the
		// replacement and then re-sorts by the daemon-assigned CreatedAt
		// (#1144), which can move the row off the cursor's stale flat index
		// when another session was created during the RPC flight. The
		// cursor-follow (followCursorRow) searches by pointer only, so the
		// swapped-out placeholder misses and the stale flat index is left
		// naming a neighbor — which the trailing selectionChanged()'s
		// pushSelection would then commit as the display binding, drifting
		// the preview target, menu hints, rail highlight, and row-verb
		// resolution onto a session the user never selected. SelectInstance
		// re-pins the cursor through moveCursorToInstance and feeds the
		// trailing sync a correct selection instead of the drifted one.
		// Gated on userStillWatching so a cursor that genuinely moved
		// elsewhere is not yanked back (the rule ReplaceInstance's silent
		// re-point was written for).
		m.store.SelectInstance(started)

		m.menu.SetState(ui.StateDefault)
		// A fresh session with an empty workspace opens its agent pane
		// (#1088): the pre-N-pane TUI showed the new session immediately, and
		// an empty workspace after `n` would read as a failed create. A
		// workspace that already has panes is left alone — the new session is
		// one `s` away.
		if m.store.NumOpenPanes() == 0 {
			m.initialPaneOpened = true
			m.openPaneWindow(started, 0)
			m.relayout()
		}
		if accountSkew != nil {
			// The create succeeded, on the WRONG identity. The start-help modal would
			// cover the message saying so — and it explains how to work in a session
			// the user has just been told to remove — so the refusal takes the screen
			// instead. The pane above is still opened: the session is real, and seeing
			// it is how the user confirms what it is running as.
			return m, tea.Batch(accountSkew, tea.WindowSize(), m.selectionChanged())
		}
		m.showHelpScreen(helpStart(started), nil)

		return m, tea.Batch(tea.WindowSize(), m.selectionChanged())
	}
	return m, nil
}

// handleMenuHighlighting underlines the menu hint for a mapped key and returns
// the tick that clears it. The action itself runs in the same Update, right
// after (handleKeyPress): the underline is paint only — Menu.keyDown has no
// reader but the menu renderer — so nothing needs it on screen before the
// action runs.
//
// It used to split each mapped keypress into two Update passes — paint the
// highlight, then re-emit the key through the command pipeline and act on the
// replay. The next physical key could beat that replay onto the event loop and
// run in the pre-action state ("/" then "p" lost the "p" before search opened,
// #4828), and every guard against that race added a new one. One pass has no
// replay to race. returnEarly reports a key consumed here that must not reach
// the state dispatch.
func (m *home) handleMenuHighlighting(msg tea.KeyMsg) (cmd tea.Cmd, returnEarly bool) {
	// A form action while a promised backend picker is still loading answers
	// with a notice instead of acting: its catalog would otherwise open the
	// picker over a create the action already submitted or left.
	if m.state == stateNew && m.backendPickerPending {
		switch msg.Type {
		case tea.KeyEnter, tea.KeyTab, tea.KeyShiftTab, tea.KeyCtrlR, tea.KeyCtrlO:
			return m.showTransientMessage("Loading backends…"), true
		case tea.KeyEsc:
			// Let handleStateNew cancel synchronously, before a late catalog
			// can turn this key into merely closing the backend picker.
			return nil, false
		}
	}
	// While naming a new instance the menu only shows the submit-name (enter),
	// change-program (tab), and cancel (esc) options, so those keys are the only ones
	// that should drive the highlight animation. Every other key is naming
	// text and must pass through untouched — matching on msg.String() rather
	// than GlobalKeyStringsMap also keeps "o" (a KeyEnter alias) usable as a
	// literal name character. See #691: stateNew used to sit in the
	// early-return filter below, which made this remapping unreachable.
	if m.state == stateNew {
		var name keys.KeyName
		switch msg.String() {
		case "enter":
			name = keys.KeySubmitName
		case "tab":
			name = keys.KeyChangeProgram
		case "shift+tab":
			// The initial-prompt hint (#1936) swaps its verb once a prompt is
			// attached, so highlight whichever variant the bar is showing.
			name = keys.KeySetPrompt
			if strings.TrimSpace(m.pendingPrompt) != "" {
				name = keys.KeyEditPrompt
			}
		case "ctrl+r":
			// Same swap for the backend hint (#1933).
			name = keys.KeySetBackend
			if m.backendPicked() {
				name = keys.KeyEditBackend
			}
		case "ctrl+o":
			// Same swap for the account hint (#3844).
			name = keys.KeySetAccount
			if m.pendingAccount != ambientAccount {
				name = keys.KeyEditAccount
			}
		case "ctrl+t":
			// The checkout toggle (#8449) flips on this key, so highlight the
			// variant the bar is about to show.
			name = keys.KeyEditInPlace
			if m.pendingInPlace {
				name = keys.KeySetInPlace
			}
		case "esc":
			name = keys.KeyCancelName
		default:
			return nil, false
		}
		return m.keydownCallback(name), false
	}
	// Any other modal state (help/confirm/search/select-program/hooks): the
	// overlay owns the keyboard, so no hint highlighting — without this guard
	// mapped keys typed into an overlay would underline hints the overlay
	// hides. A blanket non-default check (rather than enumerating
	// states) can't silently miss a future modal state (Greptile on #1083).
	if m.state != stateDefault {
		return nil, false
	}
	// Don't highlight when a focused bottom rail section (automations or
	// projects) has the keyboard — its own cursor keys own the input.
	if active := m.ring.Active(); active == layout.RegionAutomations || active == layout.RegionProjects {
		return nil, false
	}
	name, ok := keys.GlobalKeyStringsMap[msg.String()]
	if !ok {
		return nil, false
	}

	if name == keys.KeyShiftDown || name == keys.KeyShiftUp {
		return nil, false
	}
	if name == keys.KeyErrorDetails {
		return nil, false
	}
	// Skip sidebar nav keys from menu highlighting
	if name == keys.KeyLeft || name == keys.KeyRight || name == keys.KeyNextSection || name == keys.KeyPrevSection {
		return nil, false
	}

	return m.keydownCallback(name), false
}

func (m *home) handleKeyPress(msg tea.KeyMsg) (mod tea.Model, cmd tea.Cmd) {
	// Interactive mode owns the keyboard before anything else — menu
	// highlighting, quit keys, the global key map (#1089 PR 2, RFC §2.3).
	// The state gate matters: an overlay opened by an async event (e.g. the
	// instance-started help screen) is modal and keeps the keyboard until
	// dismissed, exactly as in nav mode.
	if m.interactive && m.state == stateDefault {
		return m.handleInteractiveKey(msg)
	}

	highlight, returnEarly := m.handleMenuHighlighting(msg)
	if returnEarly {
		return m, highlight
	}
	mod, cmd = m.dispatchKeyAction(msg)
	return mod, tea.Batch(highlight, cmd)
}

// dispatchKeyAction runs a key's action for the current state — the half of
// handleKeyPress after the menu highlight.
func (m *home) dispatchKeyAction(msg tea.KeyMsg) (mod tea.Model, cmd tea.Cmd) {
	// The details key goes first, so the status bar's hint and this dispatch
	// answer from the same function (#4940).
	if mod, cmd, opened := m.openNoticeDetails(msg); opened {
		return mod, cmd
	}
	// Dispatch to state-specific handlers
	switch m.state {
	case stateHelp:
		return m.handleHelpState(msg)
	case stateNew:
		return m.handleNamingFormKey(msg)
	case stateConfirm:
		return m.handleStateConfirm(msg)
	case stateSearch:
		return m.handleStateSearch(msg)
	case stateSwitchProject:
		return m.handleStateSwitchProject(msg)
	case stateSelectProgram:
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleStateSelectProgram(msg) })
	case stateSelectTabKind:
		return m.handleStateSelectTabKind(msg)
	case statePromptInput:
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleStateInitialPrompt(msg) })
	case stateJumpTab:
		return m.handleStateJumpTab(msg)
	case stateRenameTab:
		return m.handleStateRenameTab(msg)
	case stateSelectHandoffAgent:
		return m.handleStateSelectHandoffAgent(msg)
	case stateSelectHandoffResolve:
		return m.handleStateSelectHandoffResolve(msg)
	case stateFilterRail:
		return m.handleStateFilterRail(msg)
	case stateAnswerQuestion:
		return m.handleStateAnswerQuestion(msg)
	case stateAnsweredQuestions:
		return m.handleStateAnsweredQuestions(msg)
	case stateSelectProposal:
		return m.handleStateSelectProposal(msg)
	case stateMoveUnder:
		return m.handleStateMoveUnder(msg)
	case stateNameProposal:
		return m.handleStateNameProposal(msg)
	case stateDocsView:
		return m.handleStateDocsView(msg)
	case stateSelectBackend:
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleStateSelectBackend(msg) })
	case stateSelectAccount:
		return m.pinningNamingNotice(func() (tea.Model, tea.Cmd) { return m.handleStateSelectAccount(msg) })
	case stateHooks:
		return m.handleStateHooks(msg)
	case stateTasks:
		return m.handleStateTasks(msg)
	case stateConfigEditor:
		return m.handleStateConfigEditor(msg)
	}

	// The focused in-rail automations section owns its cursor keys; Enter/Esc
	// route here too (open the manager overlay / return to the tree), while
	// Tab/Shift-Tab, quit, and the global overlay keys (S/H/?) fall through.
	if mod, cmd, consumed := m.handleAutomationsFocus(msg); consumed {
		return mod, cmd
	}

	// The focused bottom Projects section owns its cursor keys; Enter switches
	// the rail to the cursor's project and Esc returns to the tree, while
	// Tab/Shift-Tab, quit, and the global overlay keys fall through (#1588
	// follow-up).
	if mod, cmd, consumed := m.handleProjectsFocus(msg); consumed {
		return mod, cmd
	}

	// Ctrl+C is an always-on hard exit — never rebindable, so it stays a
	// hardcoded check ahead of contextual handlers and the keymap. The quit
	// VERB (default q, or whatever [keys].quit rebinds it to) dispatches
	// through the generated table like every other rebindable action, via
	// keys.KeyQuit in handleDefaultKeyPress (#1026).
	if msg.String() == "ctrl+c" {
		return m.handleQuit()
	}

	// Pane-local nav shortcuts are contextual: LEFT/RIGHT switch visible
	// workspace panes only while a pane owns focus. With tree focus, those
	// same physical arrows continue through the global map as collapse/expand.
	if mod, cmd, consumed := m.handlePaneFocusKey(msg); consumed {
		return mod, cmd
	}

	// Exit scrolling mode when ESC is pressed (each pane keeps its own
	// scroll state, #1088)
	if msg.Type == tea.KeyEsc {
		if pane, bound := m.focusedContentPane(); pane != nil && pane.IsInScrollMode() {
			if err := pane.ResetToNormalMode(bound); err != nil {
				return m, m.handleError(err)
			}
			if m.panePreviewTxn != nil {
				m.suppressActivePanePreview()
				m.cancelPanePreview(true)
				refresh, _ := m.panesRefresh(m.attached.Load())
				return m, refresh
			}
			return m, m.selectionChanged()
		}
		if m.panePreviewTxn != nil {
			m.suppressActivePanePreview()
			m.cancelPanePreview(true)
			refresh, _ := m.panesRefresh(m.attached.Load())
			return m, refresh
		}
	}

	// Number-key tab jump (1-9): jump directly to that tab of the selected
	// instance (#930 PR 4). Handled here, before the GlobalKeyStringsMap
	// lookup, because digits are dispatched manually rather than mapped to a
	// KeyName. Gated on the focus region, not just on the strip having
	// consumed the key above: the jump belongs to the tree/workspace, so a
	// digit with the automations strip focused must never retarget the
	// selection — the pre-cutover ContentModeTasks behavior (Greptile on
	// #1083; the strip's task list does consume digits today, but this gate
	// must not depend on that).
	if active := m.ring.Active(); active == layout.RegionTree || layout.IsPaneRegion(active) {
		if len(msg.Runes) == 1 {
			if r := msg.Runes[0]; r >= '1' && r <= '9' {
				return m.handleTabJump(int(r - '0'))
			}
		}
	}

	name, ok := keys.GlobalKeyStringsMap[msg.String()]
	if !ok {
		// An unbound key that is a plain printable character is an implicit
		// switch into the focused pane's interactive mode — and it types itself
		// on the way in (#4722 Option 3). This keeps #1576's "start typing
		// immediately" for every unbound rune while the explicit switch key,
		// Enter, is consumed. Every bound key already ran its nav action above
		// (no shortcut is stolen), and an unbound non-printable stays inert —
		// it is not a typing gesture, and on a pane that cannot embed there is
		// nothing to type into (enterPane drops it before the attach fallback).
		// A burst of runes from one read never gets here as one key: Update
		// splits it first (handleKeyBurst, #7015). So a miss here is a key that
		// really is unbound, never a burst of bound ones like "kk".
		if p := m.focusedOpenPane(); p != nil && isSwitchTypingKey(msg) {
			return m.enterPane(p, &msg)
		}
		return m, nil
	}

	return m.handleDefaultKeyPress(msg, name)
}
