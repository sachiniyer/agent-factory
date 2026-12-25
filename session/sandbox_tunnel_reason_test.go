package session

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/watchlifeline"
)

// The ssh stand-in for #8823: what a real ssh does when its peer stops
// answering — one line on stderr, then exit 255. The trailing # comments out
// the tunnel's flags, as tunnelTestSleep does.
const tunnelTestExit255 = `echo 'Timeout, server sb.example not responding.' >&2; exit 255 #`

func waitTunnelExited(t *testing.T, child *tunnelChild) {
	t.Helper()
	select {
	case <-child.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel generation never exited")
	}
}

// TestSandboxTunnelWentDownLogsSSHStatusAndStderr drives the supervisor over a
// lifeline tunnel whose ssh exits 255 after a stderr line. Before #8823 the
// "went down" line printed the lifeline's own wait status, "signal: killed",
// for every ordinary ssh exit; it must carry ssh's status and its last line.
func TestSandboxTunnelWentDownLogsSSHStatusAndStderr(t *testing.T) {
	warnings := captureWarningLog(t)
	forceTunnelLifelineExe(t, os.Args[0])
	prev := waitForSandboxTunnelFn
	waitForSandboxTunnelFn = func(*sandboxProvisioner, time.Duration, time.Duration) error {
		return os.ErrDeadlineExceeded
	}
	t.Cleanup(func() { waitForSandboxTunnelFn = prev })

	p := &sandboxProvisioner{sshCmd: tunnelTestExit255}
	p.spec.Title = "reason-sb"
	child := spawnTestTunnel(t, p)
	require.NotNil(t, child.ll, "the tunnel must run under the lifeline")

	supervisor := p.newSupervisor()
	exited := make(chan struct{})
	go func() { defer close(exited); supervisor() }()
	t.Cleanup(func() {
		p.reapMu.Lock()
		p.stopTunnel()
		p.reapMu.Unlock()
		<-exited
	})

	var line string
	require.Eventually(t, func() bool {
		for l := range strings.SplitSeq(warnings.String(), "\n") {
			if strings.Contains(l, "ssh transport went down") {
				line = l
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond, "the supervisor must log the transport going down")
	assert.Contains(t, line, `session "reason-sb"`)
	assert.Contains(t, line, "ssh exited with status 255")
	assert.Contains(t, line, "the tunnel's ssh last wrote: Timeout, server sb.example not responding.")
	assert.NotContains(t, line, "signal: killed", "the lifeline's own ending is not why ssh went down")
}

// TestTunnelExitErrSSHKilledBySignal: an ssh that really is killed by a signal
// is named as such — ssh's signal, as the lifeline reported it, not the
// lifeline's own SIGKILL (which child.err holds either way).
func TestTunnelExitErrSSHKilledBySignal(t *testing.T) {
	forceTunnelLifelineExe(t, os.Args[0])
	// $$ is the sh the lifeline started: on a real tunnel, ssh or its sh.
	p := &sandboxProvisioner{sshCmd: `kill -TERM $$ #`}
	child := spawnTestTunnel(t, p)
	require.NotNil(t, child.ll)
	waitTunnelExited(t, child)

	require.EqualError(t, child.err, "signal: killed", "the lifeline always ends by its own group SIGKILL")
	assert.EqualError(t, tunnelExitErr(child), "ssh was killed by signal 15 (terminated)")
}

// TestTunnelExitErrNamesAFRecycle: a generation af killed itself to recycle a
// vanished socket says so, rather than report a kill the transport suffered.
func TestTunnelExitErrNamesAFRecycle(t *testing.T) {
	forceTunnelLifelineExe(t, os.Args[0])
	p := &sandboxProvisioner{sshCmd: tunnelTestSleep}
	child := spawnTestTunnel(t, p)
	require.NotNil(t, child.ll)
	p.reapMu.Lock()
	p.socketPath = filepath.Join(t.TempDir(), "gone.sock")
	p.reapMu.Unlock()
	child.ready.Store(true)

	p.recycleMissingTunnelSocket()
	waitTunnelExited(t, child)
	assert.ErrorIs(t, tunnelExitErr(child), errTunnelRecycled)
}

// TestTunnelExitErrDirectSpawnKeepsWaitStatus: on the no-lifeline fallback the
// wait status is ssh's (its sh's) own, so it stands, with the stderr line.
func TestTunnelExitErrDirectSpawnKeepsWaitStatus(t *testing.T) {
	forceTunnelLifelineExe(t, "")
	p := &sandboxProvisioner{sshCmd: tunnelTestExit255}
	child := spawnTestTunnel(t, p)
	require.Nil(t, child.ll)
	waitTunnelExited(t, child)
	assert.EqualError(t, tunnelExitErr(child),
		"exit status 255; the tunnel's ssh last wrote: Timeout, server sb.example not responding.")
}

// TestTunnelStderrLastLineDropsControls: the stderr line goes to daemon.log,
// so terminal controls a wrapper wrote must not reach whoever tails it — no
// screen clear, no window title, no carriage return hiding what came before.
func TestTunnelStderrLastLineDropsControls(t *testing.T) {
	var tail tunnelStderrTail
	_, _ = tail.Write([]byte("first\n\x1b[2J\x1b]0;pwned\x07red\x1b[31mX\rOVER\x7f\u009b\tend\n"))
	assert.Equal(t, "[2J]0;pwnedred[31mXOVER\tend", tail.lastLine())
}

// TestTunnelLifelineSSHResultReadsThroughAckReader pins the same-read case: an
// ssh that exits at once lands its status in the same read as the start ack,
// so it sits in the ack reader's buffer, not in the pipe. Reading the pipe
// afresh would lose it.
func TestTunnelLifelineSSHResultReadsThroughAckReader(t *testing.T) {
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = w.WriteString(watchlifeline.AckStarted + "\n" + watchlifeline.AckExited + "255\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	acks := bufio.NewReader(r)
	line, err := acks.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, watchlifeline.AckStarted+"\n", line)

	ll := &tunnelLifeline{ackR: r, acks: acks}
	assert.EqualError(t, ll.sshResult(errors.New("signal: killed")), "ssh exited with status 255")
}
