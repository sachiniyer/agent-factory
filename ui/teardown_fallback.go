package ui

import (
	"github.com/charmbracelet/lipgloss"

	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// teardownFallback is what a tab shows for a session that is going away, "" for
// one that is not. A kill whose attempts fail says so, with the whole cause and
// way out that the rail's single line truncates (#8381).
func teardownFallback(instance *session.Instance) string {
	const tearingDown = "Tearing down session…"
	if instance.IsTearingDown() {
		return tearingDown
	}
	pending := instance.KillPendingSnapshot()
	if pending == nil {
		return ""
	}
	if pending.Failures == 0 {
		return tearingDown
	}
	lines := []string{capitalize(pending.Summary(time.Now()))}
	if pending.Remedy != "" {
		lines = append(lines, capitalize(pending.Remedy)+".")
	}
	if pending.LastCause != "" {
		lines = append(lines, "Last failure: "+pending.LastCause)
	}
	return strings.Join(lines, "\n\n")
}

// notStartedFallback is what a tab with nothing started behind it shows: an
// inert row's reason in full (#8449 TP-10) — "Cannot be opened · startup
// could not be confirmed." — where the rail's detail line truncates it, and
// otherwise the slot's ordinary copy.
func notStartedFallback(instance *session.Instance, otherwise string) string {
	if reason := instance.InertReason(); reason != "" {
		return capitalize(reason) + "."
	}
	return otherwise
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// paneWarningStyle colours the pane's warning banner; applyThemeStyles sets it.
var paneWarningStyle = lipgloss.NewStyle()

// sessionWarnings are the selected session's standing notices, whole: the
// incomplete-archive warning, the callback-absence advisory, the skipped
// agent-config list, the setup-hook failure and the account-refresh verdict,
// in the web banner's order and under the same cross-surface prefixes
// (web/src/status.ts sessionWarningText). The rail carries each as one
// truncated ⚠ line; the pane leads with the full sentences (#8449 TP-6).
func sessionWarnings(instance *session.Instance) []string {
	if instance == nil {
		return nil
	}
	var out []string
	if w := strings.TrimSpace(instance.ArchiveWarning()); w != "" {
		out = append(out, w)
	}
	if w := strings.TrimSpace(instance.CallbackUnavailable()); w != "" {
		out = append(out, session.CallbackUnavailablePrefix+w)
	}
	var skipped []string
	for _, entry := range instance.AgentConfigSkipped() {
		if entry = strings.TrimSpace(entry); entry != "" {
			skipped = append(skipped, entry)
		}
	}
	if len(skipped) > 0 {
		out = append(out, session.AgentConfigSkippedPrefix+strings.Join(skipped, "; "))
	}
	if w := strings.TrimSpace(instance.SetupHookFailed()); w != "" {
		out = append(out, session.SetupHookFailedPrefix+w)
	}
	if w := strings.TrimSpace(instance.AccountRefresh()); w != "" {
		out = append(out, session.AccountRefreshPrefix+w)
	}
	return out
}

// warningBanner renders an open question's row (questionBanner), then
// sessionWarnings wrapped to width, each led by ⚠ with
// a hanging indent, then one blank row to set the pane's own content apart.
// It returns no rows when there is nothing to say, when a teardown owns the
// pane (the kill's own fallback outranks every standing notice), or when the
// pane is too short to keep at least one row of its own content. A banner
// taller than height-1 keeps its first rows: the earliest notice is the one
// the web banner leads with too.
//
// answerKey is forwarded to questionBanner: the banner advertises the answer
// key only when the pane's effective instance is the session the key targets.
func warningBanner(instance *session.Instance, width, height int, answerKey bool) []string {
	if instance == nil || width < 3 || height < 2 || teardownFallback(instance) != "" {
		return nil
	}
	rows := questionBanner(instance, width, answerKey)
	warnings := sessionWarnings(instance)
	if len(warnings) == 0 && len(rows) == 0 {
		return nil
	}
	const glyph, indent = "⚠ ", "  "
	wrap := paneWarningStyle.Width(width - lipgloss.Width(glyph))
	for _, warning := range warnings {
		for n, row := range strings.Split(wrap.Render(warning), "\n") {
			lead := indent
			if n == 0 {
				lead = glyph
			}
			rows = append(rows, paneWarningStyle.Render(lead)+row)
		}
	}
	rows = append(rows, "")
	if limit := height - 1; len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}
