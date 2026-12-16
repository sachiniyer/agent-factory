package task

import (
	"os"
	"testing"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// AwaitingInputContent is the idle-pause evaluator's suspend-time proof
// (#8317): the pane itself must show the agent's between-turns frame — the
// liveness verdict is a cached read that can sit Ready through a whole tool
// call. For every agent the contract is positive evidence, never silence.
func TestAwaitingInputContent(t *testing.T) {
	tests := []struct {
		fixture string
		agent   string
		want    bool
	}{
		// claude: the live composer WITHOUT the in-turn chrome is awaiting;
		// a spinner/status row or "esc to interrupt" is a turn in flight.
		{"testdata/claude_idle_fresh.ansi", tmux.ProgramClaude, true},
		{"testdata/claude_idle_after_turn.ansi", tmux.ProgramClaude, true},
		{"testdata/claude_idle_draft.ansi", tmux.ProgramClaude, true},
		{"testdata/claude_working_turn_start.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_working_thinking.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_working_tool.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_working_tip.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_working_long.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_working_api_retry.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_remote_tool_call.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_remote_effort_hint.ansi", tmux.ProgramClaude, false},
		{"testdata/claude_remote_update_notice.ansi", tmux.ProgramClaude, false},
		// A permission dialog replaces the composer — the turn is parked
		// mid-flight, not awaiting the next prompt: no provable idle frame.
		{"testdata/claude_permission_prompt.ansi", tmux.ProgramClaude, false},
		// opencode: composer frame present, the "esc interrupt" hint below
		// it is the turn in flight.
		{"testdata/opencode_ready.ansi", tmux.ProgramOpencode, true},
		{"testdata/opencode_finished.ansi", tmux.ProgramOpencode, true},
		{"testdata/opencode_working.ansi", tmux.ProgramOpencode, false},
		{"testdata/opencode_booting.ansi", tmux.ProgramOpencode, false},
		{"testdata/opencode_blank.ansi", tmux.ProgramOpencode, false},
		// amp: the bottom rule carries the status segment only while a turn
		// streams; a plain rule is the idle frame.
		{"testdata/amp_ready.ansi", tmux.ProgramAmp, true},
		{"testdata/amp_idle_after_turn.ansi", tmux.ProgramAmp, true},
		{"testdata/amp_working_streaming.ansi", tmux.ProgramAmp, false},
		{"testdata/amp_working_thinking.ansi", tmux.ProgramAmp, false},
		{"testdata/amp_loading.ansi", tmux.ProgramAmp, false},
	}
	for _, tc := range tests {
		t.Run(tc.fixture, func(t *testing.T) {
			raw, err := os.ReadFile(tc.fixture)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			if got := AwaitingInputContent(string(raw), tc.agent); got != tc.want {
				t.Errorf("AwaitingInputContent(%s, %s) = %v, want %v", tc.fixture, tc.agent, got, tc.want)
			}
		})
	}
}

// A claude frame quoted into another agent's pane, an unknown program, and
// the empty pane must never answer "awaiting input" — absence of evidence is
// not evidence of idle.
func TestAwaitingInputContentRefusesUnknownAndForeign(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude_idle_fresh.ansi")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	for _, agent := range []string{tmux.ProgramGemini, "custom-thing", ""} {
		if AwaitingInputContent(string(raw), agent) {
			t.Errorf("AwaitingInputContent(claude idle pane, %q) = true, want false", agent)
		}
	}
	if AwaitingInputContent("", tmux.ProgramClaude) {
		t.Error("AwaitingInputContent(empty, claude) = true, want false")
	}
}

// The #8317 shape verbatim: a claude pane mid-Bash-tool — spinner row and
// "esc to interrupt" on screen — must never read as awaiting input even if
// the liveness poll misclassified it idle.
func TestAwaitingInputContentClaudeMidToolCall(t *testing.T) {
	pane := claudePane("✻ Flibbertigibbeting… (23s · ↓ 625 tokens)", "❯ ",
		"  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt · ← 2 agents")
	if AwaitingInputContent(pane, tmux.ProgramClaude) {
		t.Error("a mid-turn claude pane (spinner + esc-to-interrupt) read as awaiting input")
	}
}
