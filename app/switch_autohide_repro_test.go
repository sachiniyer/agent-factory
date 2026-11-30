package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// switchIntoThreeRestoredPanesAtNarrowWidth sets up the #1461 in-place project
// switch whose restore path the #1535 auto-hide baseline was written for: an
// outgoing project with already-visible panes (the precondition the cold-launch
// invariant does NOT hold for), and an incoming project whose persisted TUI view
// state restores three panes into a 120×30 terminal that fits only two (#1535).
//
// It returns the home in the switch-committed state — panes restored, the switch
// applied — so the caller can assert what the restore-time + bottom-of-commit
// relayouts left behind. The terminal is NOT resized after the switch; callers
// drive the re-delivered WindowSizeMsg themselves.
func switchIntoThreeRestoredPanesAtNarrowWidth(t *testing.T) (*home, *config.RepoContext) {
	t.Helper()
	h := newTestHome(t)
	t.Cleanup(SetInstanceBuilderForTest(func(d session.InstanceData) (*session.Instance, error) {
		return tuiStateTestInstance(t, d.Title), nil
	}))

	// Outgoing project (repo A) has two visible panes — the precondition for the
	// switch-path bug: commitProjectSwitch closes the outgoing panes but (pre-fix)
	// leaves m.visiblePanes pointing at them, so the restore-time relayout sees a
	// non-empty previousVisible and skips the baseline-consumption gate.
	repoARoot := t.TempDir()
	h.repoRoot = repoARoot
	aOne := tuiStateTestInstance(t, "a-one")
	aTwo := tuiStateTestInstance(t, "a-two")
	h.store.AddInstance(aOne)
	h.store.AddInstance(aTwo)
	resizeHome(h, 200, 40) // wide enough to open two panes side by side
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()
	openTestPane(t, h, aOne, 0)
	h.sidebar.SetSelectedInstance(1)
	_ = h.selectionChanged()
	openTestPane(t, h, aTwo, 0)
	require.Len(t, h.visiblePanes, 2, "precondition: the outgoing project has visible panes")

	// Narrow to a width that fits only two of the three panes the incoming
	// project will restore (MaxPanes==2 at 120 cols). Both outgoing panes stay
	// visible — the switch commits at this size.
	resizeHome(h, 120, 30)
	require.Equal(t, 2, h.lastLayout.PaneCount(), "precondition: two panes fit at 120 cols")

	// Incoming project (repo B): three sessions the daemon snapshot reports, and
	// three panes persisted in its TUI view state. Persist by TITLE so restore
	// resolves the freshly-built (new-ID) instances by title fall-back — the
	// same path a relaunch over a daemon-assigned id follows.
	repoBRoot := t.TempDir()
	repoB := &config.RepoContext{Root: repoBRoot, ID: config.RepoIDFromRoot(repoBRoot)}
	h.snapshotFetcher = func(_ context.Context, repoID string) (daemon.SnapshotResponse, error) {
		if repoID == repoB.ID {
			return daemon.SnapshotResponse{Instances: []session.InstanceData{
				{Title: "b-one", CreatedAt: time.Now()},
				{Title: "b-two", CreatedAt: time.Now()},
				{Title: "b-three", CreatedAt: time.Now()},
			}}, nil
		}
		return daemon.SnapshotResponse{}, nil
	}
	state := config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{
			{Key: tuiPaneKey("", "b-one", "agent"), Title: "b-one", TabName: "agent", FocusRank: 1},
			{Key: tuiPaneKey("", "b-two", "agent"), Title: "b-two", TabName: "agent", FocusRank: 2},
			{Key: tuiPaneKey("", "b-three", "agent"), Title: "b-three", TabName: "agent", FocusRank: 3},
		},
	}
	require.NoError(t, config.SaveTUIRepoViewState(repoB.ID, state))

	switchProjectNow(t, h, repoB)
	require.Equal(t, repoB.ID, h.repoID, "the switch committed to repo B")
	return h, repoB
}

// TestSwitchProjectAutoHideRepro is the #1535 regression for the in-place project
// switch path: when the incoming project's persisted view state restores more
// panes than the current terminal can fit, the "instance · tab hidden — too
// narrow" status must surface — exactly as it does at cold launch. Pre-fix the
// switch path left m.visiblePanes holding the (closed) outgoing panes, so the
// restore-time relayout's len(previousVisible)==0 gate never fired, the
// restoredPaneBaseline was never consumed, and the restored pane that did not
// fit vanished with no explanation — the exact symptom #1535 was filed for.
func TestSwitchProjectAutoHideRepro(t *testing.T) {
	h, _ := switchIntoThreeRestoredPanesAtNarrowWidth(t)

	require.Equal(t, 3, h.store.NumOpenPanes(), "all three restored panes are open")
	require.Equal(t, 2, h.lastLayout.PaneCount(), "only two panes fit at 120 cols")
	require.Len(t, h.visiblePanes, 2)

	// The restore-time relayout consumed the baseline: the gate fired on the
	// fresh (empty) previousVisible the switch path left behind, not on the
	// outgoing project's stale panes. Without the fix the baseline still holds
	// all three restored panes here, and the "X hidden — too narrow" notice is
	// never raised.
	assert.Empty(t, h.restoredPaneBaseline,
		"the switch-path restore must consume the auto-hide baseline (#1535)")

	// b-one was the least-recently-focused restored pane (FocusRank 1), so it is
	// the one auto-hidden — the notice must name it the way cold launch does.
	status := h.errBox.FullError()
	require.NotEmpty(t, status, "a restored pane that does not fit must surface a notice (not silently hide)")
	assert.Contains(t, status, "b-one · Agent hidden",
		"the notice names the restored pane that was auto-hidden (#1997 pane identity)")
	assert.Contains(t, status, "too narrow",
		"the notice states the reason the pane could not fit (#1535)")

	// Re-deliver the WindowSizeMsg the program sends after a switch
	// (commitProjectSwitch returns tea.WindowSize() ...): the notice must survive
	// it instead of being silently lost, and the baseline must stay consumed.
	resizeHome(h, 120, 30)
	assert.Empty(t, h.restoredPaneBaseline,
		"the baseline stays consumed after the re-delivered resize")
	assert.Contains(t, h.errBox.FullError(), "b-one · Agent hidden",
		"the auto-hide notice survives the post-switch WindowSizeMsg")
}

// TestSwitchStaleBaselineFalseNoticeRepro is the second half of the #1535 switch
// regression: the un-consumed baseline that the missing-notice bug left behind
// lingers, and a later fallback→recovery resize cycle consumes it against a
// relayout that hid nothing — raising a duplicate of the suppressed switch-time
// notice, naming a pane hidden since the switch landed rather than one the
// resize actually displaced. With the fix the baseline is consumed on the
// switch-path restore, so a fallback→recovery cycle that displaces no pane
// raises no notice at all.
func TestSwitchStaleBaselineFalseNoticeRepro(t *testing.T) {
	h, _ := switchIntoThreeRestoredPanesAtNarrowWidth(t)
	resizeHome(h, 120, 30) // the post-switch WindowSizeMsg the program re-delivers
	require.Equal(t, 3, h.store.NumOpenPanes())
	require.Len(t, h.visiblePanes, 2)
	noticeAtSwitch := h.paneAutoHideNoticeID
	visibleAtSwitch := append([]*store.OpenPane(nil), h.visiblePanes...)

	// Drive the terminal through fallback (no rects) and back. The fallback
	// zeros visiblePanes — which is exactly the state the un-consumed baseline
	// exploits: the next sized relayout then sees an empty previousVisible,
	// consumes the lingering baseline, and newlyAutoHiddenPane walks the
	// baseline order (the restored panes) rather than the panes actually
	// visible before the resize, naming a pane hidden since the switch.
	resizeHome(h, 39, 9)
	require.True(t, h.lastLayout.Fallback)
	require.Empty(t, h.visiblePanes, "fallback zeros the visible set")

	// Recover to the same size. No pane was newly displaced by this cycle — the
	// visible set is byte-identical to before the fallback — so no auto-hide
	// notice may fire here. With the stale baseline this relayout re-consumed it
	// and raised a fresh notice naming b-one (hidden since the switch): a
	// duplicate of the suppressed switch-time notice, naming a pane hidden since
	// the switch rather than one the resize actually displaced.
	resizeHome(h, 120, 30)
	require.Len(t, h.visiblePanes, 2)
	require.ElementsMatch(t, visibleAtSwitch, h.visiblePanes,
		"the recovery restored the same visible set — nothing was newly displaced")
	assert.Empty(t, h.restoredPaneBaseline,
		"the baseline is consumed on the switch-path restore, not re-consumed by a later resize")
	assert.Equal(t, noticeAtSwitch, h.paneAutoHideNoticeID,
		"a fallback→recovery resize that hid nothing must not raise a duplicate auto-hide notice (stale baseline)")

	// And the displaced-pane identity, should a notice ever bind one here, must
	// not be a pane that has been hidden since the switch landed: the stale
	// baseline named b-one (hidden since switch) against a resize that hid
	// nothing, misattributing the event.
	if h.paneAutoHideNoticeID != noticeAtSwitch {
		require.NotNil(t, h.paneAutoHidePane)
		hiddenName := ""
		if inst := h.paneAutoHidePane.Instance(); inst != nil {
			hiddenName = inst.Title
		}
		assert.NotEqual(t, "b-one", hiddenName,
			"a recovery that did not displace b-one must not name it (stale-baseline misattribution)")
	}
}
