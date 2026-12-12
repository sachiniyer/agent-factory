package tmux

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cmd_test "github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// The old-wording safety picker mid-paint: message and option rows painted,
// footer not yet drawn. The new-wording equivalent is
// codexCurrentSafetyBufferingPartialRedraw in doc_trust_prompt_test.go.
const codexSafetyBufferingPartialRedraw = `  Additional safety checks
  This request requires additional safety checks, which can take extra time.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.

› 1. Retry with a faster model
  2. Keep waiting
  3. Learn more`

// The new-wording safety picker mid-paint with only the first option row
// painted — the second and third have not landed yet.
const codexCurrentSafetyBufferingPartialFirstOption = `  Our systems are thinking a bit more about this request before responding.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.

› 1. Retry with a faster model`

// The new-wording safety picker mid-paint with a partially painted footer —
// the footer text has begun but is not yet complete.
const codexCurrentSafetyBufferingPartialFooter = `  Our systems are thinking a bit more about this request before responding.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.

› 1. Retry with a faster model
  2. Dismiss and keep waiting
  3. Learn more
  No action is required. Codex will keep w`

// runTrustPromptFrameWithCursor drives one CheckAndHandleTrustPrompt call
// against a single capture whose cursor state is explicitly controlled. It
// returns the verdict and every tmux command issued, mirroring
// runTrustPromptCheck but with cursor visibility under test control.
func runTrustPromptFrameWithCursor(t *testing.T, content string, cursorVisible bool) (handled bool, cmds []string) {
	t.Helper()
	var cursor string
	if cursorVisible {
		cursor = "0 0 1"
	} else {
		cursor = "0 0 0"
	}
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			cmds = append(cmds, strings.Join(c.Args, " "))
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte(cursor), nil
			}
			return []byte(content), nil
		},
	}
	session := newTmuxSession(toTmuxName("trust", ""), ProgramCodex, NewMockPtyFactory(t), cmdExec)
	return session.CheckAndHandleTrustPrompt(), cmds
}

// runTrustPromptFrameWithCursorError drives one CheckAndHandleTrustPrompt call
// where the cursor query (display-message) returns an error, simulating an
// unreadable pane cursor state.
func runTrustPromptFrameWithCursorError(t *testing.T, content string) (handled bool, cmds []string) {
	t.Helper()
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			cmds = append(cmds, strings.Join(c.Args, " "))
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return nil, errors.New("display-message refused")
			}
			return []byte(content), nil
		},
	}
	session := newTmuxSession(toTmuxName("trust", ""), ProgramCodex, NewMockPtyFactory(t), cmdExec)
	return session.CheckAndHandleTrustPrompt(), cmds
}

// The core bug: a mid-paint safety-picker frame — message and option rows
// painted, footer not yet drawn — on fresh state with a hidden cursor. The
// fresh-state clear path must fail closed and hold, not release the pane as
// "clear", because the delivery that follows would paste the user's prompt
// into the live picker whose trailing Enter confirms the preselected
// "Retry with a faster model" row — the #2181/#2220 failure every other
// Codex dialog branch was hardened against.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialRedrawFreshStateHolds(t *testing.T) {
	handled, cmds := runTrustPromptFrameWithCursor(t,
		codexCurrentSafetyBufferingPartialRedraw, false)

	require.True(t, handled,
		"a mid-paint safety picker with a hidden cursor must hold, not release the pane as clear")
	require.Empty(t, sentKeystrokes(cmds),
		"no key may be sent on a mid-paint frame with no safe navigation target; got %v", cmds)
}

// The old-wording equivalent: the same mid-paint shape with the "Additional
// safety checks" message and the old option set. The fresh-state hold must
// cover both wordings the picker is rendered in.
func TestCheckAndHandleTrustPrompt_CodexSafetyBufferingPartialRedrawFreshStateHolds(t *testing.T) {
	handled, cmds := runTrustPromptFrameWithCursor(t,
		codexSafetyBufferingPartialRedraw, false)

	require.True(t, handled,
		"the old-wording mid-paint safety picker must hold just like the new wording")
	require.Empty(t, sentKeystrokes(cmds),
		"no key may be sent on a mid-paint frame; got %v", cmds)
}

// The same partial frame with a VISIBLE cursor: the ordinary composer owns
// the pane, and the picker text is quoted transcript above it. The pane must
// be released — the same anti-false-positive behavior the footer gate already
// preserves for complete-frame quoted text. No key is sent either way: a
// visible cursor fails open only by falling through to return false.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialRedrawFreshStateVisibleCursorReleases(t *testing.T) {
	handled, cmds := runTrustPromptFrameWithCursor(t,
		codexCurrentSafetyBufferingPartialRedraw, true)

	require.False(t, handled,
		"a visible cursor means the composer is active, not a mid-paint picker")
	require.Empty(t, sentKeystrokes(cmds),
		"no key may be sent on a frame the pane gate released as clear; got %v", cmds)
}

// A cursor-read failure on a partial frame fails closed, mirroring the
// complete-modal branch and inspectCodexSafetyPrompt: blocking costs one
// poll, but returning false would let the delivery path paste the briefing
// into a real modal af failed to confirm (#3302). No keystroke is sent.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialRedrawFreshStateCursorReadErrorFailsClosed(t *testing.T) {
	handled, cmds := runTrustPromptFrameWithCursorError(t,
		codexCurrentSafetyBufferingPartialRedraw)

	require.True(t, handled,
		"a cursor-read error on a mid-paint safety picker must fail closed, not release the pane")
	require.Empty(t, sentKeystrokes(cmds),
		"no key may be sent when the partial frame's cursor state cannot be confirmed; got %v", cmds)
}

// End-to-end at the trust-prompt gate: a partial mid-paint frame on fresh
// state holds long enough for the next poll to observe the complete picker,
// which is then navigated and accepted normally. The poll after that sees
// the released composer and verifies the model unchanged. This proves the
// hold is a temporary fail-closed, not a permanent block — the safety
// operation completes exactly as it does without the mid-paint frame.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialRedrawFreshStateThenCompleteResolves(t *testing.T) {
	info, _, errors := captureTrustPromptLogs(t)
	const normalPane = "gpt-5.6-sol max · ~/agent-factory"
	session, commands := runTrustPromptFrames(t, ProgramCodex,
		trustPromptFrame{content: normalPane},
		trustPromptFrame{content: codexCurrentSafetyBufferingPartialRedraw},
		trustPromptFrame{content: codexCurrentSafetyBufferingDialog},
		trustPromptFrame{content: codexCurrentSafetyBufferingWaitSelected},
		trustPromptFrame{content: normalPane},
	)

	require.False(t, session.CheckAndHandleTrustPrompt(),
		"a normal pane establishes the pre-dialog model baseline")
	require.True(t, session.CheckAndHandleTrustPrompt(),
		"the mid-paint frame on fresh state must hold, not release the pane as clear")
	require.Empty(t, sentKeystrokes(*commands),
		"no key may be sent on the mid-paint frame; got %v", *commands)

	require.True(t, session.CheckAndHandleTrustPrompt(),
		"the complete dialog is handled on the next poll")
	require.Equal(t, []string{
		"tmux send-keys -t =af_trust: Down",
		"tmux send-keys -t =af_trust: Enter",
	}, sentKeystrokes(*commands),
		"the complete frame must navigate to and accept the wait label exactly as without the mid-paint frame")

	require.False(t, session.CheckAndHandleTrustPrompt(),
		"the following poll verifies the unchanged model and reports the pane clear")
	require.Empty(t, errors.String())
	require.Contains(t, info.String(), "verified model unchanged: gpt-5.6-sol max")
}

// The quoted-picker-in-output false-positive guard: the safety message and
// complete option rows appear in the pane, but arbitrary trailing text after
// the footer proves the picker is quoted transcript, not a live modal. Even
// with a hidden cursor (runTrustPromptCheck's default), the partial candidate
// must decline, because the trailing content is not a prefix of the picker's
// option-and-footer stream. This is the regression guard for the existing
// TestCheckAndHandleTrustPrompt_CodexSafetyFixtureInOutputInjectsNothing,
// confirming the fix's partial check does not over-fire.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialCandidateDoesNotMatchTrailingText(t *testing.T) {
	content := codexSafetyBufferingDialog + `

The block above is a fixture quoted in source, not an active picker.`
	handled, cmds := runTrustPromptCheck(t, ProgramCodex, content)

	require.False(t, handled,
		"trailing output after the picker proves it is quoted transcript, not a live modal")
	require.Empty(t, sentKeystrokes(cmds),
		"no key may be sent on quoted transcript; got %v", cmds)
}

// Table-driven unit test for codexSafetyPartialCandidate. The function is a
// pure text predicate, so these tests cover it directly without driving the
// full CheckAndHandleTrustPrompt path.
func TestCodexSafetyPartialCandidate(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		// Mid-paint frames the full candidate declines (footer absent) —
		// the pane carries picker-shaped trailing rows.
		{"new wording partial redraw", codexCurrentSafetyBufferingPartialRedraw, true},
		{"old wording partial redraw", codexSafetyBufferingPartialRedraw, true},
		{"new wording first option only", codexCurrentSafetyBufferingPartialFirstOption, true},
		{"new wording partial footer", codexCurrentSafetyBufferingPartialFooter, true},
		{"new wording message only, no options", `  Our systems are thinking a bit more about this request before responding.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.`, true},
		// Complete frames the full candidate handles — the partial check must
		// decline so it never competes with the authoritative full-candidate
		// path.
		{"complete new dialog", codexCurrentSafetyBufferingDialog, false},
		{"complete old dialog", codexSafetyBufferingDialog, false},
		{"complete old dialog with model footer", codexSafetyBufferingDialog + "\n\n  gpt-5.6-sol max · ~/agent-factory", false},
		// Quoted transcript: the safety message is present but arbitrary
		// trailing output after the picker proves it is not a live modal.
		{"old dialog with trailing prose", codexSafetyBufferingDialog + "\n\nThe block above is quoted, not active.", false},
		{"new dialog with trailing prose", codexCurrentSafetyBufferingDialog + "\n\nSome unrelated output follows.", false},
		// Panes with no safety message at all.
		{"empty pane", "", false},
		{"normal pane", "gpt-5.6-sol max · ~/agent-factory", false},
		{"ordinary composer", "› Ask Codex to do anything\n  gpt-5.6-sol max · ~/agent-factory", false},
		{"directory-trust dialog", codexDirectoryTrustDialog, false},
		// Safety message followed by non-picker content (model status line,
		// not option rows) is not a mid-paint frame.
		{"message plus model line without options", `  Our systems are thinking a bit more about this request before responding.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.

  gpt-5.6-sol max · ~/agent-factory`, false},
		// A numbered list that is not the picker — the safety message is
		// present but the trailing numbered rows do not match the picker's
		// known option labels.
		{"message plus unrelated numbered list", `  Our systems are thinking a bit more about this request before responding.
  Hang tight or retry with a faster model for a quicker response, though it
  may be less capable of handling complex requests.

1. First point
2. Second point`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := codexSafetyPartialCandidate(tt.content); got != tt.want {
				t.Errorf("codexSafetyPartialCandidate() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The partial candidate must not respond to the safety message above an
// ordinary pane in a non-Codex agent: the safety dialog is a Codex-only
// artifact, and the hold belongs to the Codex branch alone. This test drives
// the full gate (which routes by program), confirming the non-Codex paths
// are unaffected.
func TestCheckAndHandleTrustPrompt_CodexSafetyPartialRedrawDoesNotAffectNonCodexPrograms(t *testing.T) {
	for _, program := range []string{ProgramClaude, ProgramAider, ProgramGemini} {
		handled, cmds := runTrustPromptCheck(t, program, codexCurrentSafetyBufferingPartialRedraw)
		require.False(t, handled, "%s must not inherit the Codex safety picker hold", program)
		require.Empty(t, sentKeystrokes(cmds), "%s received Codex-specific input", program)
	}
}
