package task

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// WorkingVerdictTrace explains, without quoting the pane, what IsWorkingContent
// saw when it answered for content. It exists for #8317: a remote claude pane
// that visibly showed a running tool, its spinner row and "esc to interrupt"
// was settled Ready mid-turn, and no record said which half of the frame read
// failed. The trace names each structural fact the verdict depends on, so the
// next false idle edge says whether the composer, the footer or the status row
// went unrecognised.
//
// It reports shapes and counts only, never transcript text: a pane holds
// whatever the agent printed (code, secrets, prompts), and this lands in the
// daemon log. The status row is described by whether it starts with a known
// spinner glyph and carries an ellipsis, not by its words.
func WorkingVerdictTrace(content, agent string) string {
	lines := strings.Split(paneAnsiEscape.ReplaceAllString(content, ""), "\n")
	width := 0
	for _, line := range lines {
		if n := utf8.RuneCountInString(strings.TrimRight(line, " ")); n > width {
			width = n
		}
	}
	base := fmt.Sprintf("agent=%s working=%t lines=%d width=%d",
		agentLabel(agent), IsWorkingContent(content, agent), len(lines), width)
	switch agent {
	case tmux.ProgramClaude:
		return base + " " + claudeWorkingTrace(lines)
	case tmux.ProgramAmp:
		_, frame := ampFrameBottomRule(content)
		return fmt.Sprintf("%s frame=%t", base, frame)
	case tmux.ProgramOpencode:
		_, _, frame := opencodeFrameLines(content)
		return fmt.Sprintf("%s frame=%t", base, frame)
	default:
		return base
	}
}

func agentLabel(agent string) string {
	if agent == "" {
		return "none"
	}
	return agent
}

// claudeWorkingTrace mirrors isClaudeWorkingContent step by step: the composer
// (its rule pair and the "❯" line under the top rule), the footer's interrupt
// hint below it, and the status row above it.
func claudeWorkingTrace(lines []string) string {
	rules := 0
	for _, line := range lines {
		if claudeComposerRule.MatchString(strings.TrimRight(line, " ")) {
			rules++
		}
	}
	top, bottom, composer := claudeComposer(lines)
	trace := fmt.Sprintf("rules=%d composer=%t", rules, composer)
	if !composer {
		if rules >= 2 {
			// The rule pair is there, so the line under the top rule is
			// what failed to read as the prompt line.
			trace += " prompt_line=false"
		}
		return trace + " footer_hint=false status_row=false"
	}
	hint := false
	for _, line := range lines[bottom+1:] {
		if escToInterruptHint.MatchString(line) {
			hint = true
			break
		}
	}
	row, idx, found := claudeStatusRow(lines)
	trace += fmt.Sprintf(" footer_hint=%t status_row=%t", hint, found)
	if !found {
		return trace
	}
	first, _ := utf8.DecodeRuneInString(row)
	return trace + fmt.Sprintf(" status_gap=%d status_glyph=%t status_ellipsis=%t status_spinner=%t",
		top-idx, strings.ContainsRune("·✢✳✶✻✽*", first), strings.Contains(row, "…"),
		claudeSpinnerLine.MatchString(row))
}
