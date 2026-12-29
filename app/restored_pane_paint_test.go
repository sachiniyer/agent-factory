package app

import (
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
)

// TestRestoredPaneShowsCaptureBeforeTheStreamPaints is #8938: after a relaunch
// a restored pane painted its frame over a blank body for seconds. The
// "Reconnecting…" text #8711 put in its TabPane was never drawn, because the
// first preview tick bound a live stream, the window rendered that stream's
// still-empty grid instead, and panesRefresh skipped capture for a live pane.
//
// Nothing here waits: every step is driven by hand. Without the fix the first
// layout requests no capture and the bound stream's grid covers the pane, so
// no amount of waiting would show the capture either.
func TestRestoredPaneShowsCaptureBeforeTheStreamPaints(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	h.store.AddInstance(alpha)
	captures := 0
	// The fetcher is read when the pane window is built, so it goes in first.
	h.previewFetcher = func(daemon.PreviewRequest) (daemon.PreviewResponse, error) {
		captures++
		return testPreviewResponse("BANNER-8938 $"), nil
	}
	fakes, _ := stubLiveTermFactory(t)
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{{
			Key:        tuiPaneKeyForInstance(alpha, "agent"),
			InstanceID: alpha.ID,
			Title:      alpha.Title,
			TabName:    "agent",
			FocusRank:  1,
		}},
	}))
	require.Equal(t, 1, h.restoreTUIViewStateOnLaunch())

	// First frame: static text, never an empty body. The capture goes out with
	// the first sized layout instead of waiting for the first preview tick.
	cmd := h.updateHandleWindowSizeEvent(tea.WindowSizeMsg{Width: 200, Height: 40})
	assert.Contains(t, h.View(), "Reconnecting…", "the first frame says the pane is reconnecting")
	drainCmd(t, cmd, time.Second)
	require.Equal(t, 1, captures, "the first layout captures the restored pane at once")
	assert.Contains(t, h.View(), "BANNER-8938", "the capture shows without a tick")

	// The first tick binds the live stream. Until it paints, its grid is
	// blank, so the pane keeps showing its capture.
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1, "the restored pane binds a live stream")
	(*fakes)[0].unpainted = true
	view := h.View()
	assert.Contains(t, view, "BANNER-8938", "an unpainted stream does not cover the capture")
	assert.NotContains(t, view, "FAKE-LIVE-GRID")

	// A fresh stream gets exactly one capture, then the pane waits for the
	// stream: no polling while it warms up.
	refresh, dispatched := h.panesRefresh(false)
	require.True(t, dispatched, "a newly bound stream takes one fresh capture")
	drainCmd(t, refresh, time.Second)
	require.Equal(t, 2, captures)
	_, dispatched = h.panesRefresh(false)
	assert.False(t, dispatched, "and only one")

	(*fakes)[0].unpainted = false
	assert.Contains(t, h.View(), "FAKE-LIVE-GRID", "the stream takes over once it paints")
}
