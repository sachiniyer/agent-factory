package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
)

type committedArchiveWarningTestError struct{}

func (committedArchiveWarningTestError) Error() string {
	return "archive committed, but on-archive hook \"prune\" failed"
}
func (committedArchiveWarningTestError) MutationCommitted() bool { return true }

// archiveActionInstance builds a started, mock-backed instance at the given
// status for the archive/restore action tests.
func archiveActionInstance(t *testing.T, title string, status session.Status) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(status)
	return inst
}

// TestHandleArchive_LiveRowConfirms: archiving a live session opens the
// confirmation overlay (archive is significant — tmux down + worktree moved) and
// does not immediately dispatch the RPC.
func TestHandleArchive_LiveRowConfirms(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Ready)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	called := false
	prev := archiveSessionThroughDaemon
	archiveSessionThroughDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, error) {
		called = true
		return "", nil, nil
	}
	defer func() { archiveSessionThroughDaemon = prev }()

	model, _ := h.handleArchive()
	h = model.(*home)

	require.Equal(t, stateConfirm, h.state, "archiving a live session must ask for confirmation")
	require.False(t, called, "the archive RPC must not fire before confirmation")
}

// Startup uncertainty vetoes every operation that would reuse the unconfirmed
// runtime binding, but it must not veto explicit teardown. Otherwise the retained
// row is visible yet cannot be removed from either interactive client.
func TestHandleKill_StartupUnknownStillConfirms(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "uncertain", session.Ready)
	inst.MarkStartupStateUnknown()
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	model, _ := h.handleKill()
	h = model.(*home)

	require.Equal(t, stateConfirm, h.state, "startup-unknown row must remain killable")
	require.NotNil(t, h.confirmationOverlay)
}

// TestHandleArchive_ConfirmationUsesEffectiveRestoreKey: the archive confirmation
// tells the user how to bring the session back, so it must name the effective
// RESTORE key (#1605), not the archive key — and it must track a [keys] rebind of
// `restore`.
func TestHandleArchive_ConfirmationUsesEffectiveRestoreKey(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overrides map[string][]string
		wantKey   string
		notKey    string
	}{
		{name: "default", wantKey: "with r.", notKey: "with R."},
		{name: "pinned restore key", overrides: map[string][]string{"restore": {"R"}}, wantKey: "with R.", notKey: "with r."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, keys.ApplyOverrides(tc.overrides))
			t.Cleanup(func() { require.NoError(t, keys.ApplyOverrides(nil)) })

			h := newTestHome(t)
			inst := archiveActionInstance(t, "worker", session.Ready)
			h.store.AddInstance(inst)
			h.sidebar.SetSelectedInstance(0)

			model, _ := h.handleArchive()
			h = model.(*home)

			require.Equal(t, stateConfirm, h.state)
			require.NotNil(t, h.confirmationOverlay)
			rendered := strings.Join(strings.Fields(h.confirmationOverlay.Render()), " ")
			require.Contains(t, rendered, "Restore with")
			require.Contains(t, rendered, tc.wantKey)
			require.NotContains(t, rendered, tc.notKey)
		})
	}
}

// TestHandleArchive_ConfirmationNamesDroppedTabs: archive drops a session's
// shell and process tabs for good — restore re-creates only the agent tab
// (web and VS Code tabs ride back on the record, #1028/#1809). The
// confirmation must say so before the user consents (#7091).
func TestHandleArchive_ConfirmationNamesDroppedTabs(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Ready)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	model, _ := h.handleArchive()
	h = model.(*home)

	require.Equal(t, stateConfirm, h.state)
	require.NotNil(t, h.confirmationOverlay)
	rendered := strings.Join(strings.Fields(h.confirmationOverlay.Render()), " ")
	require.Contains(t, rendered, "Shell and process tabs are not restored")
}

// TestHandleRestore_LostRowRestoresWithoutConfirmation: `r` on a Lost row
// restores it directly (no confirmation) via the dedicated restore verb (#1605).
func TestHandleRestore_LostRowRestoresWithoutConfirmation(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Lost)
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)

	var gotRequest daemon.RestoreSessionRequest
	prev := restoreSessionThroughDaemon
	restoreSessionThroughDaemon = func(request daemon.RestoreSessionRequest) (string, error) {
		gotRequest = request
		return "/worktree/path", nil
	}
	defer func() { restoreSessionThroughDaemon = prev }()

	model, cmd := h.handleRestore()
	h = model.(*home)

	require.Equal(t, stateDefault, h.state, "restoring a Lost session must not open a confirmation")
	require.Equal(t, session.OpRestoring, inst.GetInFlightOp(), "Lost restore should show an in-flight restore state")
	require.NotNil(t, cmd, "Lost restore must dispatch the restore command")

	msg := cmd()
	require.Equal(t, daemon.RestoreSessionRequest{ID: inst.ID, Title: "worker", RepoID: h.repoID}, gotRequest)
	done, ok := msg.(instanceRestoredMsg)
	require.True(t, ok, "the command must emit instanceRestoredMsg")
	require.NoError(t, done.err)
	require.Equal(t, inst.ID, done.target.id)
}

// TestHandleArchive_RestingRowAnswersWithNotice: after the #1605 clean break,
// `a` on an archived/lost/dead row archives nothing — restore moved to `r`.
// It must not open a confirmation or mark a restore op, and — rather than
// no-op silently — it answers with the #5373-style transient notice pointing
// at the restore key (`a` pressed on a resting row IS an answerable press,
// whether the cursor landed there through navigation or through a rebuild
// drifting it past the live tail, #7551).
func TestHandleArchive_RestingRowAnswersWithNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
	}{
		{"archived", session.Archived},
		{"lost", session.Lost},
		{"dead", session.Dead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			h := newTestHome(t)
			inst := archiveActionInstance(t, "worker", status)
			h.store.AddInstance(inst)
			h.sidebar.SetSelectedInstance(0)

			model, cmd := h.handleArchive()
			h = model.(*home)

			require.Equal(t, stateDefault, h.state, "`a` on a resting row must not open any overlay")
			require.Equal(t, session.OpNone, inst.GetInFlightOp(), "`a` on a resting row must not start a restore")
			require.NotNil(t, cmd, "the notice schedules its auto-clear (#5373)")
			text, _ := h.errBox.RetainedNotice()
			require.Contains(t, text, "is not live",
				"`a` on a resting row must say why nothing happened and name the way back")
		})
	}
}

// TestHandleRestore_LiveRowIsNoOp: `r` on a live row restores nothing —
// archive stays on `a` (#1605) — but the dead key is no longer silent: it
// lands the #5373 transient notice instead of dispatching.
func TestHandleRestore_LiveRowIsNoOp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
	}{
		{"ready", session.Ready},
		{"running", session.Running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			h := newTestHome(t)
			inst := archiveActionInstance(t, "worker", status)
			h.store.AddInstance(inst)
			h.sidebar.SetSelectedInstance(0)

			model, cmd := h.handleRestore()
			h = model.(*home)

			require.Equal(t, stateDefault, h.state, "`r` on a live row must not open any overlay")
			require.Equal(t, session.OpNone, inst.GetInFlightOp(), "`r` on a live row must not start a restore")
			require.NotNil(t, cmd, "the notice schedules its auto-clear (#5373)")
			text, _ := h.errBox.RetainedNotice()
			require.Contains(t, text, "Session 'worker' is live — nothing to restore",
				"`r` on a live row must say why nothing happened")
		})
	}
}

// TestArchiveInstanceCmd_CallsDaemon: the archive command invokes the daemon
// seam and reports completion.
func TestArchiveInstanceCmd_CallsDaemon(t *testing.T) {
	h := newTestHome(t)

	var gotRequest daemon.ArchiveSessionRequest
	prev := archiveSessionThroughDaemon
	archiveSessionThroughDaemon = func(request daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, error) {
		gotRequest = request
		return "/archive/path", nil, nil
	}
	defer func() { archiveSessionThroughDaemon = prev }()

	target := sessionActionTarget{id: "session-id", title: "worker", repoID: h.repoID}
	msg := h.archiveInstanceCmd(target)()
	require.Equal(t, daemon.ArchiveSessionRequest{ID: target.id, Title: target.title, RepoID: target.repoID}, gotRequest,
		"the archive command must preserve the captured stable identity")
	done, ok := msg.(instanceArchivedMsg)
	require.True(t, ok, "the command must emit instanceArchivedMsg")
	require.NoError(t, done.err)
	require.Equal(t, target, done.target)
}

// TestArchiveInstanceCmd_SurfacesError: a daemon rejection is carried back as an
// error on the completion message (handled into the error box).
func TestArchiveInstanceCmd_SurfacesError(t *testing.T) {
	h := newTestHome(t)
	prev := archiveSessionThroughDaemon
	archiveSessionThroughDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, error) {
		return "", nil, errors.New("cannot archive in-place session")
	}
	defer func() { archiveSessionThroughDaemon = prev }()

	msg := h.archiveInstanceCmd(sessionActionTarget{title: "worker", repoID: h.repoID})()
	done := msg.(instanceArchivedMsg)
	require.Error(t, done.err)
}

func TestArchiveInstanceCmdCommitsRowAndSurfacesHookWarning(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Ready)
	inst.SetInFlightOpForTest(session.OpArchiving)
	h.store.AddInstance(inst)
	target := captureSessionActionTarget(inst, h.repoID)

	prev := archiveSessionThroughDaemon
	archiveSessionThroughDaemon = func(daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, error) {
		return "/archive/worker", nil, committedArchiveWarningTestError{}
	}
	defer func() { archiveSessionThroughDaemon = prev }()

	msg := h.archiveInstanceCmd(target)()
	model, _ := h.handleInstanceArchived(msg.(instanceArchivedMsg))
	h = model.(*home)

	require.Equal(t, session.Archived, inst.GetStatus(),
		"a committed archive warning must still settle the optimistic row as archived")
	require.Contains(t, h.errBox.FullError(), "on-archive hook",
		"the nonfatal hook failure must remain visible in the TUI")
}

// TestRestoreInstanceCmd_CallsDaemon: the restore command invokes the daemon
// seam and reports completion.
func TestRestoreInstanceCmd_CallsDaemon(t *testing.T) {
	h := newTestHome(t)

	var gotRequest daemon.RestoreSessionRequest
	prev := restoreSessionThroughDaemon
	restoreSessionThroughDaemon = func(request daemon.RestoreSessionRequest) (string, error) {
		gotRequest = request
		return "/worktree/path", nil
	}
	defer func() { restoreSessionThroughDaemon = prev }()

	target := sessionActionTarget{id: "session-id", title: "worker", repoID: h.repoID}
	msg := h.restoreInstanceCmd(target)()
	require.Equal(t, target.restoreRequest(), gotRequest)
	done, ok := msg.(instanceRestoredMsg)
	require.True(t, ok, "the command must emit instanceRestoredMsg")
	require.NoError(t, done.err)
	require.Equal(t, target, done.target)
}

func TestHandleInstanceRestored_CommittedReportStaysVisibleWithoutRollback(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Archived)
	inst.SetInFlightOpForTest(session.OpRestoring)
	h.store.AddInstance(inst)
	target := captureSessionActionTarget(inst, h.repoID)

	model, _ := h.handleInstanceRestored(instanceRestoredMsg{
		target: target, err: committedArchiveWarningTestError{},
	})
	h = model.(*home)

	require.Equal(t, session.OpRestoring, inst.GetInFlightOp(),
		"a committed restore warning must not roll the optimistic row back to Archived")
	require.Contains(t, h.errBox.FullError(), "on-archive hook",
		"the durable report must remain visible while snapshot reconciliation completes")
	require.NotContains(t, h.errBox.FullError(), "failed to restore",
		"a committed restore must not be mislabeled as a failed mutation")
}

func TestHandleInstanceRestored_LostRowMarksLive(t *testing.T) {
	h := newTestHome(t)
	inst := archiveActionInstance(t, "worker", session.Lost)
	inst.SetInFlightOpForTest(session.OpRestoring)
	h.store.AddInstance(inst)

	target := captureSessionActionTarget(inst, h.repoID)
	model, _ := h.handleInstanceRestored(instanceRestoredMsg{target: target})
	h = model.(*home)

	require.Equal(t, session.Running, inst.GetStatus())
	require.Equal(t, session.OpNone, inst.GetInFlightOp())
}
