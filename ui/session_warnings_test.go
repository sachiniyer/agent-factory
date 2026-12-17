package ui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

var paneANSI = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func warnedInstance(t *testing.T, data session.InstanceData) *session.Instance {
	t.Helper()
	base := session.InstanceData{
		ID: "warned", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "claude", BackendType: "ssh",
	}
	base.ArchiveWarning = data.ArchiveWarning
	base.CallbackUnavailable = data.CallbackUnavailable
	base.AgentConfigSkipped = data.AgentConfigSkipped
	base.SetupHookFailed = data.SetupHookFailed
	base.AccountRefresh = data.AccountRefresh
	inst, err := session.FromInstanceData(base)
	require.NoError(t, err)
	return inst
}

// liveInstance is a running fake-backend session, so the pane shows its capture.
func liveInstance(t *testing.T) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: "feature", Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	return inst
}

func staticPreview(content string) PreviewSource {
	return func(*session.Instance, int, bool) (PreviewSnapshot, error) {
		return PreviewSnapshot{Content: content, Owner: ScrollOwnerHostHistory}, nil
	}
}

// The web banner's notices, in its order and under its prefixes (#8449 TP-6).
func TestSessionWarningsMirrorTheWebBanner(t *testing.T) {
	inst := warnedInstance(t, session.InstanceData{
		ArchiveWarning:      "restore completed with an incomplete archive",
		CallbackUnavailable: "no route back to this host",
		AgentConfigSkipped:  []string{" CLAUDE.md: outside the worktree ", ""},
		SetupHookFailed:     "entry 1 failed: exit status 3",
		AccountRefresh:      "login required: the provider no longer accepts the refresh token",
	})
	assert.Equal(t, []string{
		"restore completed with an incomplete archive",
		session.CallbackUnavailablePrefix + "no route back to this host",
		session.AgentConfigSkippedPrefix + "CLAUDE.md: outside the worktree",
		session.SetupHookFailedPrefix + "entry 1 failed: exit status 3",
		session.AccountRefreshPrefix + "login required: the provider no longer accepts the refresh token",
	}, sessionWarnings(inst))
	assert.Empty(t, sessionWarnings(warnedInstance(t, session.InstanceData{})))
	assert.Empty(t, sessionWarnings(nil))
}

// The pane leads with the whole sentence the rail truncates, wrapped rather
// than cut, between its header and the capture, which keeps its newest rows
// in what is left.
func TestTabbedWindowLeadsWithUntruncatedWarnings(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const verdict = "login required: the provider no longer accepts the refresh token (HTTP 400, invalid_grant); log in again with af accounts login claude work"
	inst := liveInstance(t)
	inst.ReconcileAccountRefresh(verdict)

	var capture []string
	for n := range 20 {
		capture = append(capture, "line "+string(rune('a'+n)))
	}
	w := NewTabbedWindow(NewTabPane(staticPreview(strings.Join(capture, "\n"))), nil)
	setWindowInstance(w, inst)
	w.SetRect(layout.Rect{W: 42, H: 15}) // content: 40x12 under the header
	require.NoError(t, w.UpdateContent(inst))
	rows := strings.Split(paneANSI.ReplaceAllString(w.String(), ""), "\n")
	require.Len(t, rows, 15, "the banner shares the pane's height, never adds to it")
	inner := func(row string) string { return strings.TrimRight(strings.Trim(row, "│"), " ") }

	assert.Contains(t, rows[1], "feature", "the header still leads the frame")
	assert.True(t, strings.HasPrefix(inner(rows[2]), "⚠ af account login required:"), "the banner follows the header: %q", rows[2])
	var banner []string
	for _, row := range rows[2:] {
		if strings.HasPrefix(inner(row), "line ") {
			break
		}
		banner = append(banner, strings.TrimSpace(strings.TrimPrefix(inner(row), "⚠ ")))
	}
	assert.Contains(t, strings.Join(banner, " "), "log in again with af accounts login claude work", "the whole verdict survives, wrapped")
	assert.NotContains(t, strings.Join(banner, " "), "…", "the banner wraps; it never truncates")
	assert.Equal(t, "line t", inner(rows[len(rows)-2]), "the capture keeps its newest row at the bottom")
	_, height := w.GetPreviewSize()
	assert.Equal(t, 12-len(banner), height, "the capture is sized to the rows the banner leaves")

	// The warning clears: the next frame gives the content its rows back.
	inst.ReconcileAccountRefresh("")
	out := paneANSI.ReplaceAllString(w.String(), "")
	assert.NotContains(t, out, "⚠")
	_, height = w.GetPreviewSize()
	assert.Equal(t, 12, height)
}

// The live terminal is sized to the rows under the banner, re-sized when the
// banner comes or goes, and its click zone starts below it.
func TestTabbedWindowSizesLiveViewUnderTheBanner(t *testing.T) {
	inst := liveInstance(t)
	w := NewTabbedWindow(NewTabPane(staticPreview("")), nil)
	setWindowInstance(w, inst)
	w.SetRect(layout.Rect{W: 42, H: 15})
	fake := &fakeLiveView{content: "LIVE"}
	w.SetLive(fake)
	require.Equal(t, [][2]int{{40, 12}}, fake.resizes)

	inst.ReconcileSetupHookFailed("entry 1 failed: exit status 3")
	out := paneANSI.ReplaceAllString(w.String(), "")
	assert.Contains(t, out, "⚠ "+session.SetupHookFailedPrefix)
	assert.Contains(t, out, "LIVE")
	want := 12 - len(warningBanner(inst, 40, 12, false))
	require.Len(t, fake.resizes, 2)
	assert.Equal(t, [2]int{40, want}, fake.resizes[1])

	_ = w.String()
	assert.Len(t, fake.resizes, 2, "an unchanged banner does not re-size the terminal")

	inst.ReconcileSetupHookFailed("")
	_ = w.String()
	require.Len(t, fake.resizes, 3)
	assert.Equal(t, [2]int{40, 12}, fake.resizes[2])
}

// A fallback (a lost session, here) is centred below the banner, and a
// pending kill owns the pane outright.
func TestTabPaneWarningBannerYieldsToTeardown(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst := liveInstance(t)
	inst.ReconcileSetupHookFailed("entry 1 failed: exit status 3")
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	w := NewTabbedWindow(NewTabPane(staticPreview("")), nil)
	setWindowInstance(w, inst)
	w.SetRect(layout.Rect{W: 62, H: 13})
	require.NoError(t, w.UpdateContent(inst))
	out := paneANSI.ReplaceAllString(w.String(), "")
	assert.Contains(t, out, "⚠ "+session.SetupHookFailedPrefix)
	assert.Contains(t, out, "Session lost")

	inst.MarkUserKilled()
	require.NoError(t, w.UpdateContent(inst))
	out = paneANSI.ReplaceAllString(w.String(), "")
	assert.Contains(t, out, "Tearing down session…")
	assert.NotContains(t, out, "⚠", "the kill's own fallback outranks every standing notice")
}

// The banner never takes the last row: a pane too short for it shows
// whatever rows fit and keeps one for its own content.
func TestWarningBannerLeavesAContentRow(t *testing.T) {
	inst := warnedInstance(t, session.InstanceData{
		CallbackUnavailable: strings.Repeat("long reason ", 20),
		SetupHookFailed:     "entry 1 failed",
	})
	assert.Len(t, warningBanner(inst, 30, 4, false), 3)
	assert.Empty(t, warningBanner(inst, 30, 1, false))
	assert.Empty(t, warningBanner(inst, 2, 10, false))
	full := warningBanner(inst, 30, 100, false)
	assert.Equal(t, "", full[len(full)-1], "a blank row sets the content apart")
}

// An inert row with nothing started behind it says why it cannot be opened,
// in full, where the rail's detail line truncates it (#8449 TP-10), on the
// agent tab and a shell tab alike.
func TestTabPaneNamesAnInertRowsReason(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "inert", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "claude", BackendType: "local", StartupStateUnknown: true,
	})
	require.NoError(t, err)
	require.False(t, inst.Started())
	p := NewTabPane(staticPreview(""))
	p.SetSize(80, 10)
	for tab := range 2 {
		require.NoError(t, p.UpdateContent(inst, tab))
		assert.Contains(t, p.String(), "Cannot be opened · startup could not be confirmed.")
	}
	assert.Equal(t, namingFallback, notStartedFallback(liveInstance(t), namingFallback))
}
