package ui

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/assert"
)

// TestTaskPaneListErroredSummaryWrapsLongStatus is the regression guard for the
// #1431 truncation: a crash-loop summary longer than the pane width must
// word-wrap across detail lines (preserving the diagnostic tail the daemon
// keeps) rather than ellipsis-clipping the single row that held it. The bug
// report shows the always-on errored detail was passed through fitLine, which
// cut off the consequential tail — "gave up after N failures" with no reason
// why — exactly the failure mode #1973 calls out as unacceptable for the sibling
// list notice.
func TestTaskPaneListErroredSummaryWrapsLongStatus(t *testing.T) {
	const status = "errored: gave up after 5 failures in 10m0s (last: exit status 1): BlockingIOError: [Errno 11] Resource temporarily unavailable while reading config"
	// The arming-refusal shape (short prefix, tail cause) flows through the
	// same render path and is even more tail-heavy, so cover both shapes.
	const refusal = "errored: not armed — target session is archived as read-only and cannot receive a fire"

	for _, c := range []struct {
		name   string
		status string
	}{
		{"crash loop summary", status},
		{"arming refusal", refusal},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp := NewTaskPane()
			// A realistic pane width: the task pane renders inside a centered
			// modal overlay whose content width is ~48 cells at an 80-column
			// terminal; the 6-space detail indent leaves ~42 for the summary,
			// far short of the status length. Before the fix fitLine clipped
			// the diagnostic here.
			tp.SetSize(48, 30)
			tp.SetTasks([]task.Task{{
				ID:            "abc",
				Name:          "watcher",
				WatchCmd:      "tail -f /var/log/app.log",
				ProjectPath:   "/tmp/repo",
				Enabled:       true,
				LastRunStatus: c.status,
			}})

			out := tp.String()
			// Every word of the persisted summary — including the diagnostic
			// tail — must survive in the rendered pane; wrapping breaks on
			// word boundaries, so no word is dropped (a clipped summary loses
			// the tail words entirely).
			for _, word := range strings.Fields(c.status) {
				assert.Contains(t, out, word,
					"the full failure summary must render — word %q was clipped", word)
			}
			// The very last word is the part fitLine used to cut — it must
			// survive (it sat past the ellipsis in the buggy render).
			tailWord := strings.Fields(c.status)
			assert.Contains(t, out, tailWord[len(tailWord)-1],
				"the diagnostic tail word must not be ellipsis-clipped")

			// The summary must wrap onto more than one detail line at this
			// width; a single line would mean it was truncated to fit.
			lines := strings.Split(stripANSI(out), "\n")
			summaryLines := 0
			for _, l := range lines {
				trimmed := strings.TrimSpace(l)
				if trimmed != "" && (strings.Contains(l, "errored") ||
					strings.Contains(l, "failures") || strings.Contains(l, "BlockingIOError") ||
					strings.Contains(l, "Resource") || strings.Contains(l, "reading config") ||
					strings.Contains(l, "archived") || strings.Contains(l, "receive a fire")) {
					summaryLines++
				}
			}
			assert.Greater(t, summaryLines, 1,
				"the long summary must word-wrap across multiple detail lines, not fit one row")
		})
	}
}

// TestTaskPaneListErroredSummaryShortStatusUnwrapped pins the no-regression
// counterpart: a short summary that already fits needs no wrapping and must
// still render on a single detail line (the wrapping change must not splinter
// the existing short-status surface).
func TestTaskPaneListErroredSummaryShortStatusUnwrapped(t *testing.T) {
	tp := NewTaskPane()
	tp.SetSize(120, 24)
	tp.SetTasks([]task.Task{{
		ID:            "abc",
		Name:          "gh-issues",
		WatchCmd:      "gh-issue-watch.sh",
		ProjectPath:   "/tmp/repo",
		Enabled:       true,
		LastRunStatus: "errored: exit status 1: WARN lock held",
	}})

	lines := strings.Split(stripANSI(tp.String()), "\n")
	count := 0
	for _, l := range lines {
		if strings.Contains(l, "errored: exit status 1: WARN lock held") {
			count++
		}
	}
	assert.Equal(t, 1, count,
		"a short summary that fits must render on a single detail line, not be split")
}
