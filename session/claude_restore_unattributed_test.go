package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// #8670: Claude has no conversation follow, so a conversation the pane moves
// to (a /clear, a /resume, a resume that forks) is never recorded. In a
// directory af does not own — an in-place row such as the adopted root, an
// adopted worktree — a newer conversation there may be a sibling's, so the
// restore still resumes the record (#7209 R1). It must not do that silently:
// af cannot prove the record is what the pane was last in, and says so.
func TestAnInPlaceClaudeRestoreNamesANewerConversationItCannotAttribute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newer  bool
		notice bool
	}{
		{name: "a newer conversation in the directory", newer: true, notice: true},
		{name: "control: the record is the newest", newer: false, notice: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", configDir)
			workDir, project, _ := claudeRestoreWorktree(t)
			past := time.Now().Add(-time.Hour)
			setModTime(t, writeCarryFile(t, configDir, filepath.Join(project, carryTestID+".jsonl"), claudeRecordLine(t, workDir)), past)
			if tc.newer {
				setModTime(t, writeCarryFile(t, configDir, filepath.Join(project, newerConversationID+".jsonl"), claudeRecordLine(t, workDir)), past.Add(time.Minute))
			}
			inst := claudeRestoreInstance(t, workDir, carryTestID)
			inst.inPlace = true

			rewritten, ok, decline := prepareExactResumeConversation(inst, "claude")
			require.True(t, ok, "an in-place row still resumes its record: %+v", decline)
			require.Equal(t, "claude --resume "+carryTestID, rewritten)
			if tc.notice {
				require.Equal(t, newerUnattributedClaudeReason, decline.notice,
					"resuming the record over a newer conversation af cannot attribute must be said, not silent")
			} else {
				require.Empty(t, decline.notice, "nothing newer: nothing to say")
			}
		})
	}
}
