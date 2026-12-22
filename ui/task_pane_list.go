package ui

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/task"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
)

// This file keeps the task pane's LIST-mode rendering: the row summaries
// (watchTaskStatus, taskEnabledGlyph, taskTriggerSummary, taskDeliverySummary,
// promptSnippet), the list renderer itself, and the click-zone row map it
// reports. The pane struct, the create/edit form, key handling, and the
// String dispatcher stay in task_pane.go; edit-mode rendering is in
// task_pane_edit.go; the recovery render and the hint row are in
// task_pane_recovery.go; the draft-label row header is in
// task_pane_unsaved.go.

// watchTaskStatus derives the supervision state shown for a watch task from
// the fields the daemon persists (#782 phase 2): the watcher supervisor
// records "stopped" (script exited 0) and "errored" (crash loop) in
// LastRunStatus — since #797 the latter as "errored: <why>", which the
// errored detail row renders in full; any other value on an enabled watch
// task means the daemon (re-)arms its watcher on start/reload, i.e.
// "watching". A disabled watch task has no watcher, so it reads "stopped".
func watchTaskStatus(tsk task.Task) string {
	if !tsk.Enabled {
		return "stopped"
	}
	switch {
	case tsk.LastRunStatus == "stopped":
		return "stopped"
	case tsk.LastRunStatus == "errored" || strings.HasPrefix(tsk.LastRunStatus, "errored:"):
		return "errored"
	}
	return "watching"
}

// taskEnabledGlyph is a task's enabled state as the list row shows it. The
// edit form's x toggle hint carries the same glyph (#7135), so the two read
// alike.
func taskEnabledGlyph(enabled bool) string {
	if enabled {
		return "[✓]"
	}
	return "[✗]"
}

// taskTriggerSummary is the one-line trigger column for a list row: the cron
// expression, or the watch command with its supervision status.
func taskTriggerSummary(tsk task.Task) string {
	if tsk.IsWatch() {
		return fmt.Sprintf("watch: %s [%s]", tsk.WatchCmd, watchTaskStatus(tsk))
	}
	if tsk.CronExpr == "" {
		return "No trigger"
	}
	return tsk.CronExpr
}

// taskDeliverySummary is the one-line delivery column: where a fire lands.
func taskDeliverySummary(tsk task.Task) string {
	if tsk.TargetSession != "" {
		return "→ " + tsk.TargetSession
	}
	return "new session"
}

func (s *TaskPane) renderListMode() string {
	out, _ := s.renderListModeRows()
	return out
}

// renderListModeRows draws the task list and reports, for each line it draws,
// the index of the task shown there or -1 — header and detail lines alike, from
// the one pass and the one window, so a click zone always names the task the
// frame drew on that line (#7175).
func (s *TaskPane) renderListModeRows() (string, []int) {
	if s.unavailable != "" {
		return s.renderListRecovery("Cannot load tasks", "The last loaded tasks are retained. "+s.unavailable, "Check the task file.", true), nil
	}
	if len(s.tasks) == 0 {
		return s.renderListRecovery("No tasks", "", "Press n to create one.", false), nil
	}
	t := CurrentTheme()
	tStyle := DialogTitleStyle()
	selectedStyle := lipgloss.NewStyle().Bold(true).Background(t.SurfaceRaised).Foreground(t.Ink)
	enabledStyle := lipgloss.NewStyle().Foreground(t.Ink)
	disabledStyle := lipgloss.NewStyle().Foreground(t.Ink)
	detailStyle := lipgloss.NewStyle().Foreground(t.InkMuted)
	erroredStyle := lipgloss.NewStyle().Foreground(t.Dead)

	var b strings.Builder
	b.WriteString(tStyle.Render("Tasks"))
	b.WriteString("\n\n")

	// Width available to the indented detail lines under the selected row.
	detailWidth := s.width - 8
	if detailWidth < 1 {
		detailWidth = 1
	}

	selectedStart, selectedEnd := 2, 2
	var sourceRows []int
	for i, tsk := range s.tasks {
		rowStart := strings.Count(b.String(), "\n")
		if i == s.selectedIdx {
			selectedStart = rowStart
		}
		status := taskEnabledGlyph(tsk.Enabled)
		style := enabledStyle
		if !tsk.Enabled {
			style = disabledStyle
		}

		// Names and the next occurrence lead; mechanical details expand only
		// beneath the selected task.
		parts := []string{status}
		if tsk.Name != "" {
			parts = append(parts, tsk.Name)
		}
		if tsk.Enabled && tsk.NextRunAt != nil {
			parts = append(parts, "next "+nextRunLabel(tsk, s.now()))
		}
		header := s.listRowHeader(parts, tsk)

		isSelected := i == s.selectedIdx
		if isSelected && s.hasFocus {
			b.WriteString(fitLine(SelectionMarker("▸ ")+selectedStyle.Render(header), s.width))
		} else {
			b.WriteString(fitLine(style.Render("  "+header), s.width))
		}
		b.WriteString("\n")

		// An errored task gets its full failure summary on a detail line — the
		// only always-on detail, and only when errored. Originally watch-only for
		// a crash-looped watcher's #797 summary; a cron task's failure is just as
		// actionable, and an arming refusal (#2929) may be the ONLY thing a task
		// ever reports, since a task that never armed never runs to write a
		// status of its own.
		//
		// The summary's tail is the diagnostic the daemon kept (a crash-loop's
		// last output line, or the arming-refusal cause), so it word-wraps
		// across detail lines rather than ellipsis-clipping the single row that
		// holds it — a clipped tail reads as no explanation at all (#1973, the
		// same rationale as the list notice below).
		//
		// The daemon persists that tail verbatim from script output and only
		// byte-caps it, so an "errored:" status can carry raw CR, BEL, OSC and
		// CSI bytes — including a sequence the cap cut mid-way (#2149 class).
		// Reduce it to plain text before wrapping/rendering, the same as every
		// sibling surface for daemon/agent-supplied text (sanitizeError,
		// TerminalSafeText, sanitizeRowDiagnostic): an interior \r corrupts the
		// modal's row geometry, BEL rings every frame, and an unterminated
		// OSC/CSI inside this modal swallows the frame — or, via OSC 52,
		// overwrites the clipboard. A terminal escape injection from a
		// script-controlled field.
		if strings.HasPrefix(tsk.LastRunStatus, "errored:") {
			status := TerminalSafeText(tsk.LastRunStatus)
			for _, line := range strings.Split(xansi.Wrap(status, detailWidth, ""), "\n") {
				b.WriteString(erroredStyle.Render("      " + line))
				b.WriteString("\n")
			}
		}

		// The selected row expands with prompt + agent + last-run detail.
		if isSelected {
			for _, detail := range []string{taskTriggerSummary(tsk), taskDeliverySummary(tsk)} {
				b.WriteString(detailStyle.Render(fitLine("      "+detail, s.width)) + "\n")
			}
			if snippet := promptSnippet(tsk.Prompt, detailWidth); snippet != "" {
				b.WriteString(detailStyle.Render("      " + snippet))
				b.WriteString("\n")
			}
			lastRun := "never"
			if tsk.LastRunAt != nil {
				lastRun = tsk.LastRunAt.Format("Jan 02 15:04")
			}
			programLabel := tsk.Program
			if programLabel == "" {
				programLabel = programDefaultLabel
			}
			detail := fmt.Sprintf("      %s · last: %s", programLabel, lastRun)
			if tsk.LastRunStatus != "" {
				// The full errored summary already has its own line above;
				// keep this column short.
				statusLabel := tsk.LastRunStatus
				if strings.HasPrefix(statusLabel, "errored:") {
					statusLabel = "errored"
				}
				detail += " · " + statusLabel
			}
			b.WriteString(detailStyle.Render(fitLine(detail, s.width)))
			b.WriteString("\n")
		}
		// The task's own lines — header and details, not the blank separator.
		for line := rowStart; line < strings.Count(b.String(), "\n"); line++ {
			sourceRows = tagLine(sourceRows, line, i)
		}
		b.WriteString("\n")
		if isSelected {
			selectedEnd = strings.Count(b.String(), "\n")
		}
	}

	// A refused action reports directly above the hint row, styled like the
	// editor's inline field error so the two surfaces read the same. It is
	// word-wrapped rather than ellipsized: the consequential half of this
	// message is its tail, and a clipped tail reads as no explanation at all
	// (#1973). pinnedFooter keeps the notice on screen with the hint when a
	// long task list would otherwise scroll it off.
	pinnedFooter := 1
	if s.listNotice != "" {
		noticeStyle := lipgloss.NewStyle().Foreground(t.Dead).Bold(true)
		noticeWidth := s.width - 4
		if noticeWidth < 1 {
			noticeWidth = 1
		}
		for i, line := range strings.Split(xansi.Wrap(s.listNotice, noticeWidth, ""), "\n") {
			// The "! " marker leads the first line; continuations align under
			// the text rather than under the marker.
			indent := "    "
			if i == 0 {
				indent = "  ! "
			}
			b.WriteString(noticeStyle.Render(fitLine(indent+line, s.width)))
			b.WriteString("\n")
			pinnedFooter++
		}
	}

	b.WriteString(ActionHint(fitLine(s.listModeHint(), s.width)))

	text := b.String()
	plan := fitTaskListPlan(text, s.height, pinnedFooter, selectedStart, selectedEnd)
	return renderFitPlan(strings.Split(text, "\n"), plan, s.width), planRows(plan, sourceRows)
}

// promptSnippet collapses a prompt to a single line truncated to maxWidth,
// for the selected list row's detail line.
func promptSnippet(prompt string, maxWidth int) string {
	fields := strings.Fields(prompt)
	if len(fields) == 0 {
		return ""
	}
	line := strings.Join(fields, " ")
	runes := []rune(line)
	if maxWidth > 1 && len(runes) > maxWidth {
		return string(runes[:maxWidth-1]) + "…"
	}
	return line
}
