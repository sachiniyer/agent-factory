package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// tombstonedInstanceAtLiveReady mirrors the daemon's real kill-pending shape: a
// committed tombstone with pre-kill LiveReady liveness (the status poll
// short-circuits tombstoned rows and never rewrites liveness), a cleared op,
// and a teardown that keeps failing. This is the state the #8381 fallback was
// built for — and the state that, bound behind a live view, never reaches the
// TabPane that carries it.
func tombstonedInstanceAtLiveReady(t *testing.T) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: "stuck", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))
	inst.MarkUserKilled()
	inst.ReconcileKillPending(&session.KillPendingData{
		Since: time.Now().Add(-12 * time.Hour), State: session.KillPendingFailing, Failures: 118,
		LastCause: "timed out", Remedy: "once you have confirmed its sandbox is gone, run `af x`",
	})
	return inst
}

// TestKillPendingLiveViewHidesThePendingKill pins the gap the #8383 fix targets
// at the render layer: a live-bound pane renders the live grid, and the
// #8381 fallback (which is wired entirely into the TabPane capture path) never
// appears, even though teardownFallback(instance) is non-empty and the banner's
// defer-gate has therefore suppressed every standing notice. The fix lives in
// the binding layer (app.liveSessionName unbinds a tombstoned row), so this
// characterizes the live-bound branch the fix routes AROUND rather than the
// behavior after the fix.
func TestKillPendingLiveViewHidesThePendingKill(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst := tombstonedInstanceAtLiveReady(t)
	require.NotEmpty(t, teardownFallback(inst),
		"the kill-pending fallback is what the TabPane should render")

	w := NewTabbedWindow(NewTabPane(previewFromInstance), nil)
	setWindowInstance(w, inst)
	w.SetRect(layout.Rect{W: 80, H: 24})
	require.NoError(t, w.UpdateContent(inst))

	fake := &fakeLiveView{content: "LIVE-EMBEDDED-TERMINAL"}
	w.SetLive(fake)
	require.True(t, w.HasLive())

	out := w.String()
	assert.Contains(t, out, "LIVE-EMBEDDED-TERMINAL",
		"a live-bound pane renders the live grid")
	for _, needle := range []string{
		"Kill keeps failing",
		"Tearing down",
		"Once you have confirmed its sandbox is gone",
		"Last failure: timed out",
		"kill pending",
	} {
		assert.NotContains(t, out, needle,
			"the live-bound branch bypasses the TabPane that carries the #8381 fallback: %q", needle)
	}

	// The banner's defer-gate fires against text nobody draws: it returns zero
	// rows even though a standing notice would otherwise lead the pane.
	require.Empty(t, w.syncWarningBanner(),
		"warningBanner suppresses every notice in deference to fallback text the live grid never renders")

	// Contrast: the moment the live view is unbound (the shape the
	// app.liveSessionName fix drives the reconcile into), the very same window
	// renders the full #8381 contract through the TabPane capture path.
	// Binding reset the TabPane (#8938), and in the app capture resumes the
	// tick after the attachment closes; this is that capture.
	w.SetLive(nil)
	require.NoError(t, w.UpdateContent(inst))
	out = w.String()
	assert.Contains(t, out, "Kill keeps failing · 118 failed attempts in 12h")
	assert.Contains(t, out, "Once you have confirmed its sandbox is gone, run `af x`.")
	assert.Contains(t, out, "Last failure: timed out")
}

// TestKillPendingBannerDeferGateSuppressesStandingNotices pins the
// compounding effect: while teardownFallback(instance) is non-empty, the
// warning banner returns nil even when the session carries a standing notice,
// so a live-bound pane (which never renders the fallback) shows neither the
// notice nor the kill-pending text. This is why unbinding the live attachment
// — rather than rendering the fallback over the live grid — is the narrow
// fix: it makes the defer-gate truthful again (the TabPane then renders the
// fallback text the gate deferred to).
func TestKillPendingBannerDeferGateSuppressesStandingNotices(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst := tombstonedInstanceAtLiveReady(t)
	inst.ReconcileSetupHookFailed("entry 1 failed: exit status 3")

	// The standing notice is present on the session...
	assert.Contains(t, strings.Join(sessionWarnings(inst), " "), session.SetupHookFailedPrefix,
		"precondition: the session carries a standing notice")

	// ...but the banner defers to a fallback it does not render.
	assert.Empty(t, warningBanner(inst, 80, 24, false),
		"warningBanner suppresses the standing notice while the kill-pending fallback owns the pane")
}
