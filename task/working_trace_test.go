package task

import (
	"os"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The trace must name which half of the claude frame read failed (#8317), and
// must never quote the pane: it lands in the daemon log.
func TestWorkingVerdictTraceClaude(t *testing.T) {
	const secret = "sk-ant-api03-not-a-real-key"
	tests := []struct {
		name string
		pane string
		want []string
	}{
		{
			"mid-turn: every leg present",
			claudePane(secret+"\n✻ Flibbertigibbeting… (23s · ↓ 625 tokens)", "❯ ",
				"  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt"),
			[]string{"agent=claude", "working=true", "rules=2", "composer=true", "footer_hint=true",
				"status_row=true", "status_gap=1", "status_glyph=true", "status_ellipsis=true", "status_spinner=true"},
		},
		{
			"idle after a turn: no hint, finished row",
			claudePane("✻ Baked for 10m 46s · done 10:54 PM", "❯ ", "  ? for shortcuts"),
			[]string{"working=false", "composer=true", "footer_hint=false", "status_row=true",
				"status_glyph=true", "status_ellipsis=false", "status_spinner=false"},
		},
		{
			"rule pair without a prompt line",
			claudePane("✻ Flibbertigibbeting… (23s)", "> ", "  esc to interrupt"),
			[]string{"working=false", "rules=2", "composer=false", "prompt_line=false", "footer_hint=false", "status_row=false"},
		},
		{
			"no composer at all",
			"✻ Flibbertigibbeting… (23s)\n  esc to interrupt\n",
			[]string{"working=false", "rules=0", "composer=false", "status_row=false"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := WorkingVerdictTrace(tc.pane, tmux.ProgramClaude)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("trace %q lacks %q", got, w)
				}
			}
			for _, leaked := range []string{secret, "Flibbertigibbeting", "Baked", "shortcuts", "bypass"} {
				if strings.Contains(got, leaked) {
					t.Errorf("trace %q quotes pane text %q", got, leaked)
				}
			}
			if strings.Contains(got, "prompt_line") && strings.Contains(got, "composer=true") {
				t.Errorf("trace %q reports a prompt-line failure on a recognised composer", got)
			}
		})
	}
}

// The trace's working= field is IsWorkingContent's own verdict on every
// recorded fixture, so a log line can never contradict the decision it explains.
func TestWorkingVerdictTraceAgreesWithVerdict(t *testing.T) {
	fixtures := map[string]string{
		"testdata/claude_working_tool.ansi":      tmux.ProgramClaude,
		"testdata/claude_working_long.ansi":      tmux.ProgramClaude,
		"testdata/claude_idle_after_turn.ansi":   tmux.ProgramClaude,
		"testdata/claude_permission_prompt.ansi": tmux.ProgramClaude,
		"testdata/amp_working_streaming.ansi":    tmux.ProgramAmp,
		"testdata/amp_ready.ansi":                tmux.ProgramAmp,
		"testdata/opencode_working.ansi":         tmux.ProgramOpencode,
		"testdata/opencode_blank.ansi":           tmux.ProgramOpencode,
	}
	for path, agent := range fixtures {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		content := string(raw)
		got := WorkingVerdictTrace(content, agent)
		want := "working=false"
		if IsWorkingContent(content, agent) {
			want = "working=true"
		}
		if !strings.Contains(got, want) {
			t.Errorf("%s: trace %q disagrees with IsWorkingContent (%s)", path, got, want)
		}
	}
	if got := WorkingVerdictTrace("anything", ""); !strings.HasPrefix(got, "agent=none working=false") {
		t.Errorf("unresolved agent trace = %q", got)
	}
}
