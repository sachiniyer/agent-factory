package daemon

// The mail default's composer rule (#8685 item 2): mail the default stored is
// nudged through text with the cursor at the input start — Claude's undimmed
// ghost text in the light themes and under NO_COLOR — and held by text with
// the cursor past it; explicit mail keeps the strict rule. Driven by the real
// Claude Code 2.1.358 captures in session/tmux/testdata.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// readComposerCapture judges one real capture with its recorded cursor.
func readComposerCapture(t *testing.T, name string) tmux.ComposerReading {
	t.Helper()
	base := filepath.Join("..", "session", "tmux", "testdata", name)
	raw, err := os.ReadFile(base + ".ansi")
	require.NoError(t, err)
	cur, err := os.ReadFile(base + ".cursor")
	require.NoError(t, err)
	var col, row int
	_, err = fmt.Sscanf(strings.TrimSpace(string(cur)), "%d,%d", &col, &row)
	require.NoError(t, err)
	return tmux.ReadComposer(string(raw), col, row, true)
}

// defaultRun stores one run of a task with no stored choice to "me", a local
// claude session, exactly as the scheduler's delivery does.
func (f *mailFixture) defaultRun(t *testing.T) {
	t.Helper()
	req := f.mailReq("me", "review the diff")
	req.Deliver = ""
	status, _, _, _, err := f.mgr.deliverPromptWithOutcome(req)
	require.NoError(t, err)
	require.Equal(t, TaskStatusMailed, status)
}

// TestTaskMailDefault_ReachesTheTargetInEveryTheme is item 5's end-to-end
// check. A default task runs into an idle claude target whose composer is
// each real capture: a fresh hint and a post-turn suggestion (nobody typed)
// are nudged, so the run reaches the target; a typed draft holds, naming the
// draft; a draft whose cursor was moved home is nudged, landing in front of
// it as today's typed delivery would. The same captures under an explicit
// mail hold, as before.
func TestTaskMailDefault_ReachesTheTargetInEveryTheme(t *testing.T) {
	for _, theme := range []string{"light", "light_daltonized", "light_ansi", "dark_no_color"} {
		for _, tc := range []struct {
			state   string
			reached bool
		}{
			{"fresh_try_hint", true},
			{"prompt_suggestion", true},
			{"typed_draft", false},
			{"typed_draft_cursor_home", true},
		} {
			name := fmt.Sprintf("claude_2_1_358_%s_%s_120x40", theme, tc.state)
			t.Run(name, func(t *testing.T) {
				useRealDeliveryDefault(t)
				f := newMailFixture(t)
				p := stubPump(t, f)
				reading := readComposerCapture(t, name)
				p.reading = &reading
				f.me.SetStatusForTest(session.Ready)

				f.defaultRun(t)
				f.mgr.pumpTaskMail()
				if tc.reached {
					require.Len(t, p.sends, 1, "the default run reaches the target")
					assert.Equal(t, "You have 1 new af message. Run: af mail check", p.sends[0].Prompt)
					return
				}
				assert.Empty(t, p.sends, "a person's draft holds the run")
				assert.Equal(t, taskMailHeldComposer, f.mgr.taskMailHeldReason(f.repoA, f.me))
			})
			t.Run(name+"/explicit_mail", func(t *testing.T) {
				f := newMailFixture(t)
				p := stubPump(t, f)
				reading := readComposerCapture(t, name)
				p.reading = &reading
				f.me.SetStatusForTest(session.Ready)

				f.taskMail(t, "me", "work") // explicit mail: no default payload
				f.mgr.pumpTaskMail()
				assert.Empty(t, p.sends, "explicit mail keeps the strict rule")
				assert.Equal(t, taskMailHeldComposer, f.mgr.taskMailHeldReason(f.repoA, f.me))
			})
		}
	}
}

// The default's runs carry the default payload; an explicit mail's do not.
// A batch with any explicit message keeps the strict rule.
func TestTaskMailDefault_StampsItsMailAndAMixedBatchIsStrict(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	p := stubPump(t, f)
	at := tmux.ComposerAtInputStart
	p.reading = &at
	f.me.SetStatusForTest(session.Ready)

	f.defaultRun(t)
	got := f.mailTo(t, f.repoA, "me")
	require.Len(t, got, 1)
	assert.True(t, isDefaultTaskMail(got[0]))
	explicit := f.taskMail(t, "me", "work")
	assert.False(t, isDefaultTaskMail(explicit))

	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends, "one explicit message in the batch keeps the strict rule")
}

// No composer row, or a cursor outside it, holds the mail with its own
// reason, never the draft's (#8685 item 2, point 3).
func TestTaskMailDefault_UnreadableComposerHasItsOwnReason(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	p := stubPump(t, f)
	unreadable := tmux.ComposerUnreadable
	p.reading = &unreadable
	setTaskMailAttentionAfter(t, 0)
	f.me.SetStatusForTest(session.Ready)

	f.defaultRun(t)
	f.mgr.pumpTaskMail()
	assert.Empty(t, p.sends)
	assert.Equal(t, taskMailHeldUnreadable, f.mgr.taskMailHeldReason(f.repoA, f.me))
	a := f.me.Attention()
	require.NotNil(t, a)
	assert.Contains(t, a.Reason, "not nudged because af cannot read its input box")
}

// The send guard reads the composer again under the op lock (#8685 item 2,
// point 5): a person who starts typing between the pre-check and the send
// moves the cursor past the start, and nothing is typed.
func TestTaskMailDefault_GuardReadsTheComposerAgain(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	p := stubPump(t, f)
	f.me.SetStatusForTest(session.Ready)
	f.defaultRun(t)
	reads := 0
	mailPumpComposerRead = func(*session.Instance) tmux.ComposerReading {
		reads++
		if reads == 1 {
			return tmux.ComposerAtInputStart
		}
		return tmux.ComposerDraft
	}

	f.mgr.pumpTaskMail()
	assert.Equal(t, 2, reads, "read once for the pre-check and once in the guard")
	assert.Empty(t, p.sends)
}
