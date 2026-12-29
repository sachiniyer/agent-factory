package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
)

// TestRestoredPaneShowsCaptureBeforeTheStreamPaints is #8938: after a relaunch
// a restored pane painted its frame over a blank body for seconds. The
// "Reconnecting…" text #8711 put in its TabPane was never drawn, because the
// first preview tick bound a live stream, the window rendered that stream's
// still-empty grid instead, and panesRefresh skipped capture for a live pane.
//
// Nothing here waits: every step is driven by hand. Without the fix the bound
// stream's blank grid covers the pane and no capture is taken for it, so no
// amount of waiting would show the capture either.
func TestRestoredPaneShowsCaptureBeforeTheStreamPaints(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	// A started local instance on mock tmux: its agent tab has a tmux name,
	// so the pane is eligible for a live stream, as a real restored pane is.
	alpha := startedLocalInstance(t, "alpha")
	h.store.AddInstance(alpha)
	agentTab := alpha.GetTabs()[0]
	captures := 0
	// The fetcher is read when the pane window is built, so it goes in first.
	h.previewFetcher = func(daemon.PreviewRequest) (daemon.PreviewResponse, error) {
		captures++
		return testPreviewResponse("BANNER-8938 $"), nil
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{{
			Key:        tuiPaneKeyForInstance(alpha, agentTab.Name),
			InstanceID: alpha.ID,
			Title:      alpha.Title,
			TabID:      agentTab.ID,
			TabName:    agentTab.Name,
			FocusRank:  1,
		}},
	}))
	require.Equal(t, 1, h.restoreTUIViewStateOnLaunch())

	// Frames before the first tick: static text, never an empty body.
	resizeHome(h, 200, 40)
	assert.Contains(t, h.View(), "Reconnecting…", "the restored pane says it is reconnecting")
	require.Zero(t, captures)

	// The first tick binds the live stream and takes the pane's one capture
	// right away, in the same tick. Until the stream paints, its grid is
	// blank, so the capture stands in, marked in the header.
	var fakes []*fakeLiveTerm
	orig := newLiveTermPaneFn
	newLiveTermPaneFn = func(apiclient.StreamSession, string, int, int, int) liveTermAttachment {
		f := newFakeLiveTerm()
		f.unpainted = true
		fakes = append(fakes, f)
		return f
	}
	t.Cleanup(func() { newLiveTermPaneFn = orig })
	// The preview tick's two steps, in its order.
	h.syncLiveTermPane()
	cmd, dispatched := h.panesRefresh(false)
	require.Len(t, fakes, 1, "the restored pane binds a live stream")
	require.True(t, dispatched, "the bind's one capture goes out in the same tick")
	drainCmd(t, cmd, time.Second)
	require.Equal(t, 1, captures, "one capture at launch")
	view := h.View()
	assert.Contains(t, view, "BANNER-8938", "an unpainted stream does not cover the capture")
	assert.Contains(t, view, "connecting…", "the header marks the stand-in")
	_, dispatched = h.panesRefresh(false)
	assert.False(t, dispatched, "and only one: no polling while the stream warms up")

	fakes[0].unpainted = false
	assert.Contains(t, h.View(), "FAKE-LIVE-GRID", "the stream takes over once it paints")
}
