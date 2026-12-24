package tmux

import (
	"context"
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
// generation, at this session's exact name, with a live pane, whose incarnation
// the liveness probe already cleared as this home's (#8109), proves the session
// live — the proof that lets the daemon skip its idle has-session.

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
	// The liveness probe has cleared the bound incarnation as this home's.
	s.home.incarnation = gen.sessionID + " " + gen.serverPID + " " + gen.created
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
			_, _, content, _, captured, _ := s.HasUpdatedObserved(nil, false)
			require.True(t, captured)
			require.Equal(t, "idle pane\n", content, "the identity line is never pane content")
			require.Equal(t, tc.proved, s.CaptureProvedLive())
		})
	}

	// No home verdict yet, or one refusing the incarnation, proves nothing:
	// the poll's own has-session runs and decides.
	for _, tc := range []struct {
		name, incarnation string
		err               error
	}{
		{name: "no verdict yet"},
		{name: "another home's", incarnation: "$5 111 222", err: errSessionNotThisHomes},
		{name: "another incarnation's", incarnation: "$4 111 222"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := identitySession(t, gen, "111 222 0 "+name)
			s.home.incarnation, s.home.err = tc.incarnation, tc.err
			_, _, _, _, captured, _ := s.HasUpdatedObserved(nil, false)
			require.True(t, captured)
			require.False(t, s.CaptureProvedLive())
		})
	}

	// A reissued id — another server lifetime answering at $5 — is the bound
	// generation's death, reported on this poll rather than at the next
	// identity probe, and its foreign pane is never handed back.
	s := identitySession(t, gen, "999 222 0 "+name)
	_, _, content, _, captured, _ := s.HasUpdatedObserved(nil, false)
	require.False(t, captured)
	require.Empty(t, content)
	require.False(t, s.CaptureProvedLive())
	require.True(t, s.monitor.dead, "a reissued id is the bound generation's death")
}

// On a real tmux server: a live session's poll proves it only once its own
// liveness probe has cleared the incarnation as this home's, so a poll before
// that still probes; a session killed and recreated under the same name is not
// mistaken for it — its old $id no longer answers, and the chained command
// exits non-zero — and a same-named session of another af home never proves.
func TestStatusCaptureProofOnRealTmux(t *testing.T) {
	testguard.IsolateTmux(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	s := newTmuxSession(toTmuxName("capture-proof-real", ""), "sh -c 'echo ready; sleep 300'", MakePtyFactory(), cmdpkg.MakeExecutor())
	require.NoError(t, s.Start(t.TempDir()))
	t.Cleanup(func() { _, _ = s.Close() })

	require.Eventually(t, func() bool {
		_, _, content, _, captured, _ := s.HasUpdatedObserved(nil, false)
		return captured && strings.Contains(content, "ready") && !strings.Contains(content, captureIdentityPrefix)
	}, 5*time.Second, 50*time.Millisecond)
	s.home.mu.Lock()
	s.home.incarnation, s.home.err = "", nil // as before any liveness probe
	s.home.mu.Unlock()
	s.HasUpdatedObserved(nil, false)
	require.False(t, s.CaptureProvedLive(), "no home verdict yet: the poll still probes")
	exists, known, notOurs := s.ProbeSessionLiveness()
	require.True(t, exists && known)
	require.NoError(t, notOurs)
	s.HasUpdatedObserved(nil, false)
	require.True(t, s.CaptureProvedLive(), "a live bound session of this home proves itself")

	s.monitorMu.Lock()
	gen := s.monitor.generation
	s.monitorMu.Unlock()
	require.NoError(t, exec.Command("tmux", "kill-session", "-t", ExactTarget(s.sanitizedName)).Run())
	_, err := s.capturePaneContentTarget(context.Background(), gen.sessionID, gen, true)
	require.Error(t, err, "display-message answers a dead $id, but the chained command must fail")
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", s.sanitizedName, "sleep 300").Run())
	_, _, _, _, captured, _ := s.HasUpdatedObserved(nil, false)
	require.False(t, captured, "the recreated session must not answer for the bound generation")
	require.False(t, s.CaptureProvedLive())
}

// A session of another af home under this session's exact name, bound by its
// $id, captures but never proves: the home check refuses its incarnation.
func TestStatusCaptureNeverProvesAnotherHomesSession(t *testing.T) {
	testguard.IsolateTmux(t)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	name := toTmuxName("capture-proof-foreign", "")
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", name, "-e", EnvMarkerHome+"="+t.TempDir(), "sleep 300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
	out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(name), "#{session_id} #{pid} #{session_created}").Output()
	require.NoError(t, err)
	f := strings.Fields(string(out))
	require.Len(t, f, 3)

	s := newTmuxSession(name, "sh", MakePtyFactory(), cmdpkg.MakeExecutor())
	s.monitor = &statusMonitor{generation: &tmuxGeneration{sessionID: f[0], serverPID: f[1], created: f[2]}, lastGenerationProbe: time.Now()}
	_, _, notOurs := s.ProbeSessionLiveness()
	require.Error(t, notOurs, "premise: the home check refuses another home's session")
	_, _, _, _, captured, _ := s.HasUpdatedObserved(nil, false)
	require.True(t, captured)
	require.False(t, s.CaptureProvedLive(), "another home's session never skips the probe")
}
