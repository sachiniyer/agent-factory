package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Records the new account appends after a move: the delivered prompt, a turn
// it was served, and the API's answers that are no turn (#8758 review).
const (
	codexPromptRecord    = `{"type":"event_msg","payload":{"type":"user_message","message":"continue"}}` + "\n"
	codexServedRecord    = `{"type":"event_msg","payload":{"type":"agent_message","message":"Picking up where I left off."}}` + "\n"
	codexWallRecord      = `{"type":"event_msg","payload":{"type":"error","message":"You've hit your usage limit."}}` + "\n"
	claudePromptRecord   = `{"type":"user","message":{"role":"user","content":"continue"}}` + "\n"
	claudeServedRecord   = `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-4-1","content":[{"type":"text","text":"Picking up."}]}}` + "\n"
	claudeLoginRecord    = `{"type":"assistant","isApiErrorMessage":true,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"Invalid API key · Please run /login"}]}}` + "\n"
	claudeTornServedTail = `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-4-1"`
)

// The verify pass's transcript check (#6776 PR 6) holds only when the target's
// copy starts with every byte of the source's, never writes, and reports
// growth only for a turn the new account was served.
func TestCarriedTranscriptHolds(t *testing.T) {
	// The real refusal shape Claude writes at a usage limit.
	claudeWall := string(claudeLimitRecord(t, "2026-12-23T12:00:00Z", 1798000000)) + "\n"
	for _, tc := range []struct {
		name   string
		agent  string
		target func(src string) string // "" writes no target copy
		holds  bool
		grew   bool
	}{
		{name: "codex: the prompt and a served reply", agent: tmux.ProgramCodex,
			target: func(src string) string { return src + codexPromptRecord + codexServedRecord }, holds: true, grew: true},
		{name: "codex: the prompt and an instant usage-limit wall", agent: tmux.ProgramCodex,
			target: func(src string) string { return src + codexPromptRecord + codexWallRecord }, holds: true},
		{name: "codex: the prompt alone", agent: tmux.ProgramCodex,
			target: func(src string) string { return src + codexPromptRecord }, holds: true},
		{name: "codex: the copy exactly", agent: tmux.ProgramCodex, target: func(src string) string { return src }, holds: true},
		{name: "codex: a copy shorter than the source", agent: tmux.ProgramCodex, target: func(src string) string { return src[:len(src)/2] }},
		{name: "codex: a copy that diverges", agent: tmux.ProgramCodex, target: func(src string) string { return "X" + src[1:] }},
		{name: "codex: no copy", agent: tmux.ProgramCodex, target: func(string) string { return "" }},
		{name: "claude: the prompt and a served reply", agent: tmux.ProgramClaude,
			target: func(src string) string { return src + claudePromptRecord + claudeServedRecord }, holds: true, grew: true},
		{name: "claude: the prompt and an expired login", agent: tmux.ProgramClaude,
			target: func(src string) string { return src + claudePromptRecord + claudeLoginRecord }, holds: true},
		{name: "claude: the prompt and an instant usage-limit wall", agent: tmux.ProgramClaude,
			target: func(src string) string { return src + claudePromptRecord + claudeWall }, holds: true},
		{name: "claude: a served reply still being written", agent: tmux.ProgramClaude,
			target: func(src string) string { return src + claudePromptRecord + claudeTornServedTail }, holds: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carryAmbientProviderHomes(t)
			inst, targetHome := carrySwapInstance(t, tc.agent)
			source := registerAccount(t, tc.agent, "old")
			rel, src := codexRolloutRel(carryTestID), codexRollout(inst.GetWorktreePath())
			if tc.agent == tmux.ProgramClaude {
				rel, src = claudeTranscriptRel(inst.GetWorktreePath(), carryTestID), claudePromptRecord+claudeServedRecord
			}
			writeCarryFile(t, source, rel, src)
			var dstPath, dst string
			if dst = tc.target(src); dst != "" {
				dstPath = writeCarryFile(t, targetHome, rel, dst)
			}
			reason, grew := inst.CarriedTranscriptHolds("old", "work", carryTestID)
			require.Equal(t, tc.holds, reason == "", "reason %q", reason)
			require.Equal(t, tc.grew, grew, "only a turn the new account was served counts as one")
			if dstPath != "" {
				require.Equal(t, dst, readCarryFile(t, dstPath), "the check never writes")
			}
		})
	}
}
