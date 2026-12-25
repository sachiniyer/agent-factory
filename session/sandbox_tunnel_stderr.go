package session

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sachiniyer/agent-factory/internal/credscrub"
	"github.com/sachiniyer/agent-factory/internal/watchlifeline"
)

// tunnelStderrKeep is how much of a tunnel's stderr is kept: enough for the
// last few lines ssh writes before it gives up, bounded for a tunnel that
// lives for days and writes a warning now and then.
const tunnelStderrKeep = 4 << 10

// tunnelStderrTail keeps the end of what a tunnel generation writes to
// stderr, so a forward that never comes up can say why (#7121). Both spawn
// paths used to send it to /dev/null, and then a tunnel that could not log in
// failed with nothing but a timeout, while the operator's sandbox.ssh worked by
// hand through a ControlMaster the tunnel never uses.
//
// It is the command's Stderr, so os/exec copies into it on its own goroutine.
// The lifeline passes its stdio to the shell it runs, so the tunnel's ssh
// writes here on that path too.
type tunnelStderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tunnelStderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - tunnelStderrKeep; over > 0 {
		t.buf = append([]byte(nil), t.buf[over:]...)
	}
	return len(p), nil
}

// lastLine is the last non-blank line written so far, stripped of terminal
// control characters, scrubbed of anything shaped like a credential (a
// ProxyCommand wrapper may print one), and shortened to one readable line.
func (t *tunnelStderrTail) lastLine() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := bytes.Split(bytes.TrimRight(t.buf, "\r\n\t "), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(dropControls(string(lines[i])))
		if line == "" {
			continue
		}
		line = credscrub.Scrub(line)
		const max = 300
		if r := []rune(line); len(r) > max {
			line = string(r[:max]) + "…"
		}
		return line
	}
	return ""
}

// dropControls removes terminal control characters — C0 except tab, DEL and
// C1 — so a line headed for daemon.log cannot clear the screen, retitle the
// window or overwrite itself with a carriage return for whoever tails it.
// The ssh client or a ProxyCommand wrapper wrote it, not af.
func dropControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// withTunnelStderr adds the last line child's ssh wrote to err, when there is
// one. A generation started before stderr was kept, or one that wrote
// nothing, leaves err as it is.
func withTunnelStderr(err error, child *tunnelChild) error {
	if err == nil || child == nil || child.cmd == nil {
		return err
	}
	tail, ok := child.cmd.Stderr.(*tunnelStderrTail)
	if !ok {
		return err
	}
	if line := tail.lastLine(); line != "" {
		return fmt.Errorf("%w; the tunnel's ssh last wrote: %s", err, line)
	}
	return err
}

// errTunnelRecycled is the "went down" reason for a generation af killed
// itself because its local socket was gone (recycleMissingTunnelSocket).
var errTunnelRecycled = errors.New("af recycled the tunnel itself because its local socket was gone")

// tunnelExitErr is why an exited generation ended, for the supervisor's "went
// down" line (#8823): af's own recycle when it was that; otherwise ssh's own
// status, which under the lifeline is the one the lifeline reported on its ack
// pipe — the lifeline's wait status is always SIGKILL, by its own hand, once
// ssh has exited — plus the last line ssh wrote to stderr. Call it before
// killTunnel closes the lifeline's pipes.
func tunnelExitErr(child *tunnelChild) error {
	if child.recycled.Load() {
		return errTunnelRecycled
	}
	err := child.err
	if child.ll != nil {
		err = child.ll.sshResult(err)
	}
	return withTunnelStderr(err, child)
}

// sshResult turns the reaped lifeline's wait result into ssh's, from the ack
// pipe's second line, the same line the task watcher reads (#5329). The
// lifeline is reaped and alone held the write end, so the read ends at once;
// the deadline only bounds a broken invariant.
func (l *tunnelLifeline) sshResult(waitErr error) error {
	_ = l.ackR.SetReadDeadline(time.Now().Add(time.Second))
	line, _ := l.acks.ReadString('\n')
	code, sig, ok := watchlifeline.ParseExit(line)
	switch {
	case !ok:
		// No status line: the lifeline died before ssh did, so something
		// other than its own clean-up killed it.
		return fmt.Errorf("the tunnel's lifeline was killed before ssh exited (lifeline %v)", waitErr)
	case sig != 0:
		return fmt.Errorf("ssh was killed by signal %d (%v)", int(sig), sig)
	}
	return fmt.Errorf("ssh exited with status %d", code)
}
