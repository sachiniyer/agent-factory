package ui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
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
// than cut, and the capture below keeps its newest rows in what is left.
func TestTabPaneLeadsWithUntruncatedWarnings(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	const verdict = "login required: the provider no longer accepts the refresh token (HTTP 400, invalid_grant); log in again with af accounts login claude work"
	inst := liveInstance(t)
	inst.ReconcileAccountRefresh(verdict)

	var capture []string
	for n := range 20 {
		capture = append(capture, "line "+strings.Repeat("x", n%3)+string(rune('a'+n)))
	}
	p := NewTabPane(staticPreview(strings.Join(capture, "\n")))
	p.SetSize(40, 12)
	require.NoError(t, p.UpdateContent(inst, 0))
	out := paneANSI.ReplaceAllString(p.String(), "")
	rows := strings.Split(out, "\n")
	require.Len(t, rows, 12, "the banner shares the pane's height, never adds to it")

	assert.True(t, strings.HasPrefix(rows[0], "⚠ af account login required:"), "the banner leads: %q", rows[0])
	joined := ""
	for _, row := range rows {
		if strings.HasPrefix(row, "⚠ ") || strings.HasPrefix(row, "  ") {
			joined += " " + strings.TrimSpace(strings.TrimPrefix(row, "⚠ "))
		}
	}
	assert.Contains(t, joined, "log in again with af accounts login claude work", "the whole verdict survives, wrapped")
	assert.NotContains(t, out, "…", "the banner wraps; it never truncates")
	assert.Equal(t, strings.TrimRight(capture[len(capture)-1], " "), strings.TrimRight(rows[len(rows)-1], " "),
		"the capture keeps its newest row at the bottom")

	// A session with nothing to say gets the whole pane, as before.
	inst.ReconcileAccountRefresh("")
	require.NoError(t, p.UpdateContent(inst, 0))
	out = paneANSI.ReplaceAllString(p.String(), "")
	assert.NotContains(t, out, "⚠")
	assert.True(t, strings.HasPrefix(out, "line "), "no banner, no offset: %q", out)
}

// A fallback (a lost session, here) is centred below the banner, and a
// pending kill owns the pane outright.
func TestTabPaneWarningBannerYieldsToTeardown(t *testing.T) {
	log.Initialize(false)
	defer log.Close()

	inst := liveInstance(t)
	inst.ReconcileSetupHookFailed("entry 1 failed: exit status 3")
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLost)))
	p := NewTabPane(staticPreview(""))
	p.SetSize(60, 10)
	require.NoError(t, p.UpdateContent(inst, 0))
	out := paneANSI.ReplaceAllString(p.String(), "")
	assert.True(t, strings.HasPrefix(out, "⚠ "+session.SetupHookFailedPrefix), "banner first: %q", out)
	assert.Contains(t, out, "Session lost")

	inst.MarkUserKilled()
	require.NoError(t, p.UpdateContent(inst, 0))
	out = paneANSI.ReplaceAllString(p.String(), "")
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
	assert.Len(t, warningBanner(inst, 30, 4), 3)
	assert.Empty(t, warningBanner(inst, 30, 1))
	assert.Empty(t, warningBanner(inst, 2, 10))
	full := warningBanner(inst, 30, 100)
	assert.Equal(t, "", full[len(full)-1], "a blank row sets the content apart")
}
