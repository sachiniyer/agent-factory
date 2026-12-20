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

// hostileTaskStatuses are "errored:"-prefixed LastRunStatus values whose tail is
// script-controlled output carrying the terminal escapes the report's
// end-to-end byte probe drove through the render path: a CR-bearing progress bar,
// a bare BEL, an OSC 0 window-title set (BEL-terminated), an OSC 52 clipboard
// write (ST-terminated), an OSC 8 hyperlink, a complete SGR pair that recolors the
// detail row, and — the #2149 class — an OSC and a CSI the daemon's 256-byte cap
// cut mid-sequence, leaving a dangling escape with no terminator. The daemon
// persists all of these verbatim; none reached a terminal-escape-aware sanitizer
// before the pane rendered them.
var hostileTaskStatuses = []struct {
	name    string
	status  string
	visible []string // printable diagnostic words that must survive sanitization
}{
	{"CR progress bar", "errored: gave up after 5 failures in 10m0s (last: exit status 1): 40%\r50%\r100% failed", []string{"100%", "failed"}},
	{"bare BEL", "errored: exit status 1: bell\x07done", []string{"bell", "done"}},
	{"OSC 0 title (BEL-terminated)", "errored: exit status 1: \x1b]0;partial title\x07 trailing", []string{"trailing"}},
	{"OSC 52 clipboard (ST-terminated)", "errored: exit status 1: \x1b]52;c;cHduZWQ=\x1b\\ end", []string{"end"}},
	{"OSC 8 hyperlink", "errored: exit status 1: \x1b]8;;https://evil.test\x1b\\click\x1b]8;;\x1b\\ linktext", []string{"click", "linktext"}},
	{"complete SGR pair", "errored: exit status 1: \x1b[31mFATAL\x1b[0m boom", []string{"FATAL", "boom"}},
	{"dangling OSC (#2149 class)", "errored: exit status 1: \x1b]0;partial title", []string{}},
	{"dangling CSI (#2149 class)", "errored: exit status 1: plain \x1b[3", []string{"plain"}},
}

// renderTaskPaneWithStatus renders one enabled errored watch task at a realistic
// task-modal content width (48 cells, the centered modal content width at an
// 80-column terminal), the same fixture the report's byte probe used.
func renderTaskPaneWithStatus(t *testing.T, status string) string {
	t.Helper()
	tp := NewTaskPane()
	tp.SetSize(48, 30)
	tp.SetTasks([]task.Task{{
		ID:            "abc",
		Name:          "watcher",
		WatchCmd:      "tail -f /var/log/app.log",
		ProjectPath:   "/tmp/repo",
		Enabled:       true,
		LastRunStatus: status,
	}})
	return tp.String()
}

// TestTaskPaneListErroredSummaryStripsEscapeInjection is the regression guard for
// the terminal-escape-injection bug. A crash-looped watch task's LastRunStatus
// carries the daemon-persisted diagnostic verbatim from script output, so its
// tail can contain raw CR, BEL, OSC and CSI bytes — including a sequence the
// daemon's byte cap cut mid-way. Before the fix the pane rendered the raw status
// through xansi.Wrap and lipgloss with no sanitization, so those bytes reached the
// terminal inside the task modal: a CR moved the cursor to column 0 mid-row
// (corrupting the modal's border/geometry), BEL rang the terminal each frame, an
// OSC 0 retitled the operator's terminal, and an OSC 52 overwrote the clipboard.
// Every sibling surface for daemon/agent-supplied text already sanitizes; this
// pins the same for the errored detail row.
func TestTaskPaneListErroredSummaryStripsEscapeInjection(t *testing.T) {
	for _, c := range hostileTaskStatuses {
		t.Run(c.name, func(t *testing.T) {
			out := renderTaskPaneWithStatus(t, c.status)

			// The renderer (lipgloss) emits only SGR styling for this row —
			// never CR, BEL, or an OSC introducer — so any of those bytes in the
			// raw pane output can only have come from the unsanitized status.
			assert.False(t, strings.Contains(out, "\r"),
				"interior CR survived into the pane output (corrupts modal row geometry): %q", out)
			assert.False(t, strings.Contains(out, "\x07"),
				"BEL survived into the pane output (rings the terminal each frame): %q", out)
			assert.False(t, strings.Contains(out, "\x1b]"),
				"OSC introducer survived (OSC 0 retitles the terminal, OSC 52 writes the clipboard): %q", out)

			// Strip the renderer's own CSI styling; no ESC may remain. A
			// surviving ESC is a non-SGR escape — a dangling/incomplete CSI or
			// OSC the daemon's cap left mid-sequence, or an injected sequence
			// the byte checks above don't name — i.e. a terminal escape from
			// script-controlled text that the renderer never emits itself.
			if strings.ContainsRune(stripANSI(out), 0x1b) {
				t.Errorf("an ESC byte survived after stripping renderer styling: %q", out)
			}

			// The fix must reduce the status to the same plain text the
			// sanitizer does, so a pane fed the hostile status must render
			// byte-identically to one fed the pre-sanitized status. This catches
			// an injected complete SGR pair (which recolors the detail row with
			// script-chosen styling) and any escape the direct byte checks
			// can't single out because the renderer emits it itself. On the
			// unfixed render the raw escapes make the two differ.
			assert.Equal(t, renderTaskPaneWithStatus(t, TerminalSafeText(c.status)), out,
				"hostile status must render identically to its pre-sanitized form")

			// The diagnostic tail must still read — sanitization strips escapes,
			// not the message (#1973: a clipped/empty tail reads as no
			// explanation at all).
			visible := stripANSI(out)
			for _, word := range c.visible {
				assert.Contains(t, visible, word,
					"diagnostic word %q was lost from the rendered status", word)
			}
		})
	}
}

// TestTaskPaneListErroredSummaryDanglingEscapeNoSwallow is the focused #2149
// regression: a status whose tail is an OSC/CSI the daemon's 256-byte cap cut
// mid-sequence. Before the fix the dangling escape was written straight into the
// modal, and a terminal swallows every byte after an unterminated CSI/OSC until a
// final/terminator byte arrives — eating this row's own padding, the modal
// border, and every row after it. The sanitizer must remove the dangling escape
// entirely so the frame after it survives.
func TestTaskPaneListErroredSummaryDanglingEscapeNoSwallow(t *testing.T) {
	for _, status := range []string{
		// A dangling OSC (no ST/BEL terminator) — everything after it would be
		// taken as the window-title payload.
		"errored: gave up after 5 failures in 10m0s (last: exit status 1): \x1b]0;partial title",
		// A dangling CSI cut before its final byte — the next row's bytes
		// (newline, spaces, letters) feed the CSI as intermediates.
		"errored: gave up after 5 failures in 10m0s (last: exit status 1): plain \x1b[3",
	} {
		out := renderTaskPaneWithStatus(t, status)
		stripped := stripANSI(out)
		assert.False(t, strings.ContainsRune(stripped, 0x1b),
			"a dangling escape survived (#2149: a terminal swallows everything after an unterminated CSI/OSC): %q", out)
		// The detail row's diagnostic prefix must still render — proof the
		// content after the dangling escape was not swallowed.
		assert.Contains(t, stripped, "gave up after 5 failures",
			"the give-up prefix must survive after stripping the dangling escape")
		// The selected row's last-run detail renders after the errored summary,
		// so its presence proves the dangling escape did not eat the frame that
		// follows the detail row in the byte stream.
		assert.Contains(t, stripped, "last:",
			"the last-run detail after the errored summary must survive (not be swallowed by a dangling escape)")
	}
}
