package tmux

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// The enumerated trust-prompt frames (#8671 survey, entry 3).
//
// The suites here enumerate dialogs at every width, option, paint step and
// stale composer, thousands of frames in all, and each one used to drive the
// whole handler over four polls under -race: 554 s of session/tmux's 769 s.
// The property each frame pins is "held, and never a key", and it does not
// depend on the poll count. A hold is claudeTrustDecide's verdict on the
// frame, and the handler returns from a hold before answerClaudeTrustPrompt,
// the only Claude path that sends a key, on every poll alike.
//
// So every frame is swept through claudeTrustDecide once, the exact decision
// the handler makes, and must be a hold. That is stronger than the old check
// on keys: a frame that reached the answer path now fails even when the
// answer would have refused to press anything. The first frame of each test
// function still drives the whole handler over four polls, so every family
// keeps one end-to-end check, and TestClaudeTrustDecideAgreesWithTheHandler
// pins handler and decision together on real captures.

// claudeTrustFrameDecision is the handler's decision on content, for the
// session pollStaticPane drives: one af did not launch.
func claudeTrustFrameDecision(content string) claudeTrustDecision {
	return claudeTrustDecide(claudeScreenOf(content), content, false)
}

func (a claudeTrustAction) String() string {
	switch a {
	case claudeTrustClear:
		return "clear"
	case claudeTrustHold:
		return "hold"
	case claudeTrustAnswer:
		return "answer"
	}
	return fmt.Sprintf("claudeTrustAction(%d)", int(a))
}

// sweptFamilies records, per test function and expected verdict, whether its
// first frame has driven the whole handler yet.
var sweptFamilies sync.Map

func firstFrameOfFamily(t *testing.T, want claudeTrustAction) bool {
	family := strings.SplitN(t.Name(), "/", 2)[0] + "\x00" + want.String()
	_, seen := sweptFamilies.LoadOrStore(family, true)
	return !seen
}

// requireDecidedHold asserts the handler holds content and sends it no key:
// its decision is a hold, and, for the first frame of the test function, four
// polls of the whole handler hold it without a key.
func requireDecidedHold(t *testing.T, content, why string) {
	t.Helper()
	if d := claudeTrustFrameDecision(content); d.action != claudeTrustHold {
		require.Failf(t, "the frame is not held",
			"%s: the handler's decision is %s, not hold, so the pane reads clear or gets a key:\n%s", why, d.action, content)
	}
	if firstFrameOfFamily(t, claudeTrustHold) {
		handled, cmds := pollStaticPane(t, content, 4)
		require.True(t, handled, "%s (whole handler, 4 polls):\n%s", why, content)
		require.Empty(t, sentKeystrokes(cmds), "%s (whole handler, 4 polls):\n%s", why, content)
	}
}

// requireDecidedClear asserts the handler reads content clear and sends it no
// key, the same way.
func requireDecidedClear(t *testing.T, content, why string) {
	t.Helper()
	if d := claudeTrustFrameDecision(content); d.action != claudeTrustClear {
		require.Failf(t, "the frame does not read clear",
			"%s: the handler's decision is %s, not clear:\n%s", why, d.action, content)
	}
	if firstFrameOfFamily(t, claudeTrustClear) {
		handled, cmds := pollStaticPane(t, content, 4)
		require.False(t, handled, "%s (whole handler, 4 polls):\n%s", why, content)
		require.Empty(t, sentKeystrokes(cmds), "%s (whole handler, 4 polls):\n%s", why, content)
	}
}

// TestClaudeTrustDecideAgreesWithTheHandler pins the sweep to the handler on
// every real capture in testdata: dialogs af answers, dialogs it holds,
// composers and other agents' screens. Driven over four polls, the handler
// presses a key only where the decision is answer, holds without a key where
// it is hold, and reads clear without a key where it is clear.
func TestClaudeTrustDecideAgreesWithTheHandler(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*.ansi"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	seen := map[claudeTrustAction]int{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		content := string(raw)
		d := claudeTrustFrameDecision(content)
		seen[d.action]++
		handled, cmds := pollStaticPane(t, content, 4)
		keys := sentKeystrokes(cmds)
		name := filepath.Base(f)
		if len(keys) > 0 {
			require.Equal(t, claudeTrustAnswer, d.action, "%s: the handler pressed %v, but the decision is %s", name, keys, d.action)
		}
		switch d.action {
		case claudeTrustHold:
			require.True(t, handled, "%s: decided hold, but the handler read it clear", name)
			require.Empty(t, keys, "%s: decided hold, but the handler pressed a key", name)
		case claudeTrustClear:
			require.False(t, handled, "%s: decided clear, but the handler held it", name)
			require.Empty(t, keys, "%s: decided clear, but the handler pressed a key", name)
		case claudeTrustAnswer:
			require.True(t, handled, "%s: decided answer, but the handler read it clear", name)
		}
	}
	for _, a := range []claudeTrustAction{claudeTrustHold, claudeTrustClear, claudeTrustAnswer} {
		require.Positive(t, seen[a], "no capture decided %s, so the agreement is not exercised for it", a)
	}
	t.Logf("%d captures: %d hold, %d clear, %d answer", len(files), seen[claudeTrustHold], seen[claudeTrustClear], seen[claudeTrustAnswer])
}

// requireHeldSilently is requireDecidedHold for a hold that logs no refusal.
// A hold logs one exactly when its decision carries a refusal, so this checks
// that on every swept frame, not only on the frame that drives the handler.
func requireHeldSilently(t *testing.T, content, why string) {
	t.Helper()
	requireDecidedHold(t, content, why)
	if d := claudeTrustFrameDecision(content); d.refuse != nil {
		require.Failf(t, "the hold logs a refusal", "%s: this hold should be silent:\n%s", why, content)
	}
}

// requireHandlerHeld drives the whole handler over four polls on content, for
// a test that checks what the handler logs; it checks the decision too.
func requireHandlerHeld(t *testing.T, content, why string) {
	t.Helper()
	if d := claudeTrustFrameDecision(content); d.action != claudeTrustHold {
		require.Failf(t, "the frame is not held", "%s: the handler's decision is %s, not hold:\n%s", why, d.action, content)
	}
	handled, cmds := pollStaticPane(t, content, 4)
	require.True(t, handled, "%s:\n%s", why, content)
	require.Empty(t, sentKeystrokes(cmds), "%s:\n%s", why, content)
}
