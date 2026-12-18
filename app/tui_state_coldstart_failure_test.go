package app

import (
	"context"
	"errors"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

// saveTwoPaneLayout writes a two-pane saved layout (alpha/agent + beta/shell)
// to the repo's TUI state file and returns it. It is the user's saved workspace
// that must survive a launch during a daemon outage.
func saveTwoPaneLayout(t *testing.T, h *home, alpha, beta *session.Instance) config.TUIRepoViewState {
	t.Helper()
	shellKey := tuiPaneKeyForInstance(beta, "shell")
	state := config.TUIRepoViewState{
		Selected: &config.TUIStateTarget{
			InstanceID: beta.ID, Title: beta.Title, TabName: "shell",
		},
		ActiveTab: &config.TUIStateTarget{
			InstanceID: beta.ID, Title: beta.Title, TabName: "shell",
		},
		Focus: &config.TUIStateFocus{Region: tuiFocusRegionPane, PaneKey: shellKey},
		OpenPanes: []config.TUIStateOpenPane{
			{
				Key:        tuiPaneKeyForInstance(alpha, "agent"),
				InstanceID: alpha.ID, Title: alpha.Title, TabName: "agent", FocusRank: 1,
			},
			{
				Key:        tuiPaneKeyForInstance(beta, "shell"),
				InstanceID: beta.ID, Title: beta.Title, TabName: "shell", FocusRank: 2,
			},
		},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))
	loaded, ok := config.LoadTUIRepoViewState(h.repoID)
	require.True(t, ok, "premise: the two-pane layout is on disk")
	require.Len(t, loaded.OpenPanes, 2, "premise: the saved layout has two panes")
	return state
}

// stubSnapshotBuilder makes reconcileSnapshot build live, tabbed instances from
// snapshot records carrying the same identity (ID/title) the saved layout
// references, so the deferred restore can resolve its panes once the daemon
// recovers.
func stubSnapshotBuilder(t *testing.T) {
	t.Helper()
	t.Cleanup(SetInstanceBuilderForTest(func(d session.InstanceData) (*session.Instance, error) {
		inst := tuiStateTestInstance(t, d.Title)
		inst.ID = d.ID
		inst.CreatedAt = d.CreatedAt
		return inst, nil
	}))
}

// coldStartFailureHome is a home whose launch cold start hard-failed against an
// unavailable daemon, with a two-pane layout already saved to disk. It is the
// shared setup for both repro variants.
func coldStartFailureHome(t *testing.T) (*home, *session.Instance, *session.Instance) {
	t.Helper()
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	beta := tuiStateTestInstance(t, "beta")
	saveTwoPaneLayout(t, h, alpha, beta)

	// The cold-start snapshot fetch hard-fails: a wedged-but-accepting socket,
	// a mid-restart window, a failed spawn, or an unreachable remote target.
	h.snapshotFetcher = func(_ context.Context, _ string) (daemon.SnapshotResponse, error) {
		return daemon.SnapshotResponse{}, errors.New("connection refused")
	}
	require.Error(t, h.coldStartFromSnapshot(), "premise: the cold start hard-failed")
	require.True(t, h.snapshotUnavailable, "premise: the outage screen is armed")
	// newTestHome's wireTestPanes pre-seeds the persistence baseline for test
	// determinism, but production newHome does NOT call rememberTUIViewState
	// before restoreTUIViewStateOnLaunch — the restore is what first seeds it.
	// Reset to mirror production so the deferred path's "does not seed a
	// degraded baseline" guarantee is observable.
	h.lastTUIViewState = config.TUIRepoViewState{}
	h.hasLastTUIViewState = false
	return h, alpha, beta
}

// persistAfter drives the same persist path Update's defer runs, through the
// production message gate, using a non-skipped message so it actually persists
// when not gated out.
func persistAfter(h *home, msg tea.Msg) {
	h.persistTUIViewStateAfter(msg)
}

// TestTUIViewStateColdStartFailureDeferredRestore pins the deferred-restore
// half of the fix: when the cold-start snapshot fails, the saved view state is
// NOT applied against the empty store. Instead it is stashed on
// pendingTUIRestoreState, the persistence baseline is left unseeded, and the
// auto-open latch stays open. Nothing is written to disk while the outage
// lasts, so the saved two-pane layout is preserved verbatim.
func TestTUIViewStateColdStartFailureDeferredRestore(t *testing.T) {
	h, _, _ := coldStartFailureHome(t)

	restored := h.restoreTUIViewStateOnLaunch()
	require.Zero(t, restored, "no panes resolve against the empty store")
	require.NotNil(t, h.pendingTUIRestoreState, "the saved layout is stashed for re-apply")
	require.False(t, h.hasLastTUIViewState, "the degraded empty-store capture is NOT seeded as the baseline")
	require.False(t, h.initialPaneOpened, "the auto-open latch stays open")

	// A direct persist must NOT write while the restore is deferred — pre-fix
	// this seeded/wrote the degraded (empty) capture over the saved layout.
	h.persistTUIViewStateIfChanged()
	loaded, ok := config.LoadTUIRepoViewState(h.repoID)
	require.True(t, ok)
	require.Len(t, loaded.OpenPanes, 2, "the saved two-pane layout survives a persist during the outage")

	// An actual Update message (the recovery poll itself, which the skip list
	// does not exclude) must also not persist before the re-restore. A failed
	// poll keeps the outage armed and must not consume the pending restore.
	_, _ = h.Update(snapshotFetchedMsg{err: errors.New("still down"), repoID: h.repoID})
	loaded, ok = config.LoadTUIRepoViewState(h.repoID)
	require.True(t, ok)
	require.Len(t, loaded.OpenPanes, 2, "the saved layout survives a failed recovery poll")
	require.NotNil(t, h.pendingTUIRestoreState, "a failed poll must not consume the pending restore")
}

// TestTUIViewStateColdStartFailureQuitFlushWipesSavedLayout is variant B: a quit
// during the outage must NOT flush the empty capture over the saved layout.
// pre-fix flushTUIViewStateBestEffort wrote unconditionally, wiping the file to
// 0 panes.
func TestTUIViewStateColdStartFailureQuitFlushWipesSavedLayout(t *testing.T) {
	h, _, _ := coldStartFailureHome(t)
	require.Zero(t, h.restoreTUIViewStateOnLaunch())

	// The quit path (content_persistence.go handleQuit) calls this directly.
	h.flushTUIViewStateBestEffort()

	loaded, ok := config.LoadTUIRepoViewState(h.repoID)
	require.True(t, ok)
	require.Len(t, loaded.OpenPanes, 2, "quit during the outage must preserve the saved layout")
}

// TestTUIViewStateColdStartFailureRecoveryReappliesSavedLayout is variant A: once
// the daemon recovers, the first successful snapshot reconcile populates the
// store, applyPendingTUIRestore re-applies the saved layout, and a subsequent
// persist keeps the two-pane layout on disk. pre-fix the auto-open latch (still
// open) let maybeAutoOpenInitialPane open a single pane, and the very next
// non-skipped message overwrote the saved file with that single-pane capture.
func TestTUIViewStateColdStartFailureRecoveryReappliesSavedLayout(t *testing.T) {
	h, alpha, beta := coldStartFailureHome(t)
	require.Zero(t, h.restoreTUIViewStateOnLaunch())

	stubSnapshotBuilder(t)

	// The daemon recovers: the first successful poll carries the two saved
	// sessions (scoped to the active repo).
	recovered := snapshotFetchedMsg{
		data:   []session.InstanceData{alpha.ToInstanceData(), beta.ToInstanceData()},
		repoID: h.repoID,
	}
	changed := h.handleSnapshot(recovered)
	require.True(t, changed, "recovery reconciles instances and re-applies the saved layout")
	require.Nil(t, h.pendingTUIRestoreState, "the pending restore is consumed once the snapshot recovers")
	require.False(t, h.snapshotUnavailable, "the outage is cleared")
	require.Len(t, h.store.OpenPanes(), 2, "both saved panes are restored after recovery")
	require.True(t, h.initialPaneOpened, "the restored panes close the auto-open latch")

	// The post-recovery selectionChanged (the snapshot poll handler runs one
	// when changed) must NOT auto-open a third pane: the latch is closed and
	// both panes are already open.
	_ = h.selectionChanged()
	require.Len(t, h.store.OpenPanes(), 2, "no extra pane is auto-opened after recovery")

	// A real resize so the relayout applies the restored focus binding.
	resizeHome(h, 200, 40)

	// The post-recovery persist (the Update defer) compares against the restored
	// baseline, not a degraded one — so the two-pane layout stays on disk.
	persistAfter(h, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	loaded, ok := config.LoadTUIRepoViewState(h.repoID)
	require.True(t, ok)
	require.Len(t, loaded.OpenPanes, 2, "the saved two-pane layout survives recovery + persist")

	// And the saved focus/selection came back: the recovered workspace shows
	// beta's shell pane as the focused one. (The recovered instances are freshly
	// built by the snapshot builder, so they are compared by identity, not
	// pointer.)
	focused := h.focusedOpenPane()
	require.NotNil(t, focused)
	assert.Equal(t, beta.ID, focused.Instance().ID)
	assert.Equal(t, "beta", focused.Instance().Title)
	assert.Equal(t, 1, focused.Tab(), "the restored focus pane is beta's shell tab")
}

// TestTUIViewStateColdStartSuccessRestoresImmediately pins the no-regression
// half: when the cold start succeeds, the restore is NOT deferred. The saved
// layout applies against the populated store exactly as before, no
// pendingTUIRestoreState is set, and persistence is armed from the restored
// baseline.
func TestTUIViewStateColdStartSuccessRestoresImmediately(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	stubSnapshotBuilder(t)
	alpha := tuiStateTestInstance(t, "alpha")
	beta := tuiStateTestInstance(t, "beta")
	saveTwoPaneLayout(t, h, alpha, beta)

	// The cold start succeeds and populates the store with both instances.
	h.snapshotFetcher = func(_ context.Context, _ string) (daemon.SnapshotResponse, error) {
		return daemon.SnapshotResponse{
			Instances: []session.InstanceData{alpha.ToInstanceData(), beta.ToInstanceData()},
		}, nil
	}
	require.NoError(t, h.coldStartFromSnapshot())
	require.False(t, h.snapshotUnavailable)

	restored := h.restoreTUIViewStateOnLaunch()
	require.Equal(t, 2, restored, "the successful cold start restores both panes immediately")
	require.Nil(t, h.pendingTUIRestoreState, "no restore is deferred on a successful cold start")
	require.True(t, h.hasLastTUIViewState, "the restored capture seeds the persistence baseline")
	require.True(t, h.initialPaneOpened, "the restored panes close the auto-open latch")
	resizeHome(h, 200, 40)
	require.Len(t, h.store.OpenPanes(), 2)
}

// TestTUIViewStateColdStartFailureProjectSwitchDropsPendingRestore covers the
// project-switch edge of the cold-start failure fix (#8583): when repo A's
// launch cold start hard-failed and stashed A's saved layout on
// pendingTUIRestoreState, a switch to repo B before A's recovery poll succeeds
// must drop that pending restore. commitProjectSwitch already flushes A (gated
// to a no-op, protecting A's saved file) and resets the projection, but without
// the clear the next successful B snapshot poll's applyPendingTUIRestore would
// apply A's panes/selection/focus to B — resolveTUIStateInstance falls back to
// titles, so B's identically named sessions acquire them.
func TestTUIViewStateColdStartFailureProjectSwitchDropsPendingRestore(t *testing.T) {
	h := newTestHome(t)
	repoAID := h.repoID
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	beta := tuiStateTestInstance(t, "beta")
	saveTwoPaneLayout(t, h, alpha, beta)

	// Repo B is a fresh checkout that happens to run sessions named alpha/beta,
	// so a leaked pending restore would resolve against them by title.
	repoBRoot := t.TempDir()
	repoB := &config.RepoContext{Root: repoBRoot, ID: config.RepoIDFromRoot(repoBRoot)}
	repoBAlpha := tuiStateTestInstance(t, "alpha")
	repoBBeta := tuiStateTestInstance(t, "beta")
	repoBSessions := []session.InstanceData{repoBAlpha.ToInstanceData(), repoBBeta.ToInstanceData()}

	stubSnapshotBuilder(t)

	// The cold start (repo A) hard-fails; the switch fetch (repo B) succeeds
	// with no sessions yet, so commitProjectSwitch lands an empty B.
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			return daemon.SnapshotResponse{}, nil
		}
		return daemon.SnapshotResponse{}, errors.New("connection refused")
	}
	require.Error(t, h.coldStartFromSnapshot(), "premise: repo A's cold start hard-failed")
	require.True(t, h.snapshotUnavailable, "premise: the outage screen is armed for repo A")
	// Mirror production: the restore seeds the persistence baseline, not
	// newTestHome's wireTestPanes pre-seed (see coldStartFailureHome).
	h.lastTUIViewState = config.TUIRepoViewState{}
	h.hasLastTUIViewState = false

	require.Zero(t, h.restoreTUIViewStateOnLaunch(), "A's saved layout is deferred, not applied to the empty A store")
	require.NotNil(t, h.pendingTUIRestoreState, "premise: A's saved layout is stashed for re-apply")

	// Switch to repo B before A's recovery poll lands.
	switchProjectNow(t, h, repoB)
	require.Equal(t, repoB.ID, h.repoID, "the switch committed to repo B")
	require.Nil(t, h.pendingTUIRestoreState, "the outgoing repo's pending restore is dropped on switch")

	// A's saved layout survives on disk: the switch's flush stayed gated.
	loadedA, ok := config.LoadTUIRepoViewState(repoAID)
	require.True(t, ok)
	require.Len(t, loadedA.OpenPanes, 2, "A's saved two-pane layout survives the switch's gated flush")

	// B has no saved view state, so nothing is restored on switch: no panes open.
	require.Empty(t, h.store.OpenPanes(), "B opens no panes from A's pending restore")

	// The next successful B snapshot poll is where a leaked pending restore
	// would apply A's layout to B (by title fallback on the identically named
	// sessions that the reconcile just populated).
	h.handleSnapshot(snapshotFetchedMsg{data: repoBSessions, repoID: h.repoID})
	require.False(t, h.snapshotUnavailable, "the outage clears once B's snapshot succeeds")
	require.Nil(t, h.pendingTUIRestoreState, "no pending restore survives into B's poll")
	require.Empty(t, h.store.OpenPanes(), "A's panes/selection/focus do not leak into B")
}
