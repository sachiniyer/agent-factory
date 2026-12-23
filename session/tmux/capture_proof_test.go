package tmux

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cmdpkg "github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// #6976: the status poll's capture of a bound generation reads, in the same
// tmux process, who answered at its $id. Only an answer naming the bound
// generation, at this session's exact name, with a live pane proves the
// session live — the proof that lets the daemon skip its idle has-session.

// identitySession is a session bound to gen whose tmux answers the poll's
// chained identity+capture with identity, and the pane below it.
func identitySession(t *testing.T, gen *tmuxGeneration, identity string) *TmuxSession {
	t.Helper()
	var s *TmuxSession
	exe := cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			args := strings.Join(c.Args, " ")
			require.Contains(t, args, "capture-pane", "only the chained capture may run")
			require.Contains(t, args, captureIdentityPrefix)
			return []byte(captureIdentityPrefix + identity + "\nidle pane\n"), nil
		},
	}
	s = newTmuxSession(toTmuxName("capture-proof", ""), "claude", NewMockPtyFactory(t), exe)
	// The identity probe is not due, so the capture is the poll's only call.
	s.monitor = &statusMonitor{generation: gen, lastGenerationProbe: time.Now()}
	return s
}

func TestStatusCaptureProvesOnlyTheBoundLiveSession(t *testing.T) {
	gen := &tmuxGeneration{sessionID: "$5", serverPID: "111", created: "222"}
	name := toTmuxName("capture-proof", "")
	for _, tc := range []struct {
		name, identity string
		proved         bool
	}{
		{"bound generation at its name, live pane", "111 222 0 " + name, true},
		{"dead pane", "111 222 1 " + name, false},
		{"id answered under another name", "111 222 0 af_someone_else", false},
		{"short answer", "111 222", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := identitySession(t, gen, tc.identity)
			_, _, content, _, captured, _ := s.HasUpdatedObserved(nil)
			require.True(t, captured)
			require.Equal(t, "idle pane\n", content, "the identity line is never pane content")
			require.Equal(t, tc.proved, s.CaptureProvedLive())
		})
	}

	// A reissued id — another server lifetime answering at $5 — is the bound
	// generation's death, reported on this poll rather than at the next
	// identity probe, and its foreign pane is never handed back.
	s := identitySession(t, gen, "999 222 0 "+name)
	_, _, content, _, captured, _ := s.HasUpdatedObserved(nil)
	require.False(t, captured)
	require.Empty(t, content)
	require.False(t, s.CaptureProvedLive())
	require.True(t, s.monitor.dead, "a reissued id is the bound generation's death")
}

// On a real tmux server: a live session's poll proves it, and a session killed
// and recreated under the same name is not mistaken for it — its old $id no
// longer answers, so the capture fails and proves nothing, leaving the daemon's
// own probe in place exactly as before.
func TestStatusCaptureProofOnRealTmux(t *testing.T) {
	testguard.IsolateTmux(t)
	s := newTmuxSession(toTmuxName("capture-proof-real", ""), "sh -c 'echo ready; sleep 300'", MakePtyFactory(), cmdpkg.MakeExecutor())
	require.NoError(t, s.Start(t.TempDir()))
	t.Cleanup(func() { _, _ = s.Close() })

	require.Eventually(t, func() bool {
		_, _, content, _, captured, _ := s.HasUpdatedObserved(nil)
		return captured && strings.Contains(content, "ready") && !strings.Contains(content, captureIdentityPrefix)
	}, 5*time.Second, 50*time.Millisecond)
	require.True(t, s.CaptureProvedLive(), "a live bound session's capture proves it")

	require.NoError(t, exec.Command("tmux", "kill-session", "-t", ExactTarget(s.sanitizedName)).Run())
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", s.sanitizedName, "sleep 300").Run())
	_, _, _, _, captured, _ := s.HasUpdatedObserved(nil)
	require.False(t, captured, "the recreated session must not answer for the bound generation")
	require.False(t, s.CaptureProvedLive())
}
