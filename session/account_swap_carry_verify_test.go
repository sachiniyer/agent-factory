package session

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The verify pass's transcript check (#6776 PR 6) holds only when the target's
// copy starts with every byte of the source's, and it never writes.
func TestCarriedTranscriptHolds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(src string) string // "" writes no target copy
		holds  bool
		grew   bool
	}{
		{name: "the copy plus the new account's own turn", target: func(src string) string { return src + `{"type":"event_msg"}` + "\n" }, holds: true, grew: true},
		{name: "the copy exactly", target: func(src string) string { return src }, holds: true},
		{name: "a copy shorter than the source", target: func(src string) string { return src[:len(src)/2] }},
		{name: "a copy that diverges", target: func(src string) string { return "X" + src[1:] }},
		{name: "no copy", target: func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carryAmbientProviderHomes(t)
			inst, targetHome := carrySwapInstance(t, tmux.ProgramCodex)
			source := registerAccount(t, tmux.ProgramCodex, "old")
			src := codexRollout(inst.GetWorktreePath())
			writeCarryFile(t, source, codexRolloutRel(carryTestID), src)
			var dstPath, dst string
			if dst = tc.target(src); dst != "" {
				dstPath = writeCarryFile(t, targetHome, codexRolloutRel(carryTestID), dst)
			}
			reason, grew := inst.CarriedTranscriptHolds("old", "work", carryTestID)
			require.Equal(t, tc.holds, reason == "", "reason %q", reason)
			require.Equal(t, tc.grew, grew, "only a copy past the source's bytes shows a turn on the new account")
			if dstPath != "" {
				require.Equal(t, dst, readCarryFile(t, dstPath), "the check never writes")
			}
		})
	}
}
