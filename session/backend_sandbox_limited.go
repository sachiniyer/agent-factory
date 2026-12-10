package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"github.com/sachiniyer/agent-factory/internal/execgroup"
)

// ErrOutputOverLimit reports that a remote command produced more output than the
// caller allowed. The command was killed the moment the limit was crossed; nothing
// past the limit was ever held.
var ErrOutputOverLimit = errors.New("remote command output exceeded its limit")

// limitedShell is the optional capability of a sandboxShell that can bound a
// command's stdout while it streams (#5865). The host is untrusted by W7.3's own
// design, so a response that is read in full before it is checked bounds nothing.
type limitedShell interface {
	// RunLimited runs script with stdin and returns its stdout, holding at
	// most limit bytes. Past the limit the command is killed and
	// ErrOutputOverLimit is returned.
	RunLimited(timeout time.Duration, script string, stdin io.Reader, limit int64) ([]byte, error)
}

// limitWriter accepts at most limit bytes, then cancels the command and refuses
// the rest. It never buffers beyond the limit.
type limitWriter struct {
	limit    int64
	buf      bytes.Buffer
	exceeded bool
	cancel   context.CancelFunc
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.exceeded {
		return 0, ErrOutputOverLimit
	}
	room := w.limit - int64(w.buf.Len())
	if int64(len(p)) > room {
		w.buf.Write(p[:room])
		w.exceeded = true
		w.cancel()
		return int(room), ErrOutputOverLimit
	}
	return w.buf.Write(p)
}

// RunLimited satisfies limitedShell over the operator's ssh invocation, with the
// same command composition, process group and deadline as Run.
func (p *sandboxProvisioner) RunLimited(timeout time.Duration, script string, stdin io.Reader, limit int64) ([]byte, error) {
	if p.runCommandFn != nil {
		// A test seam that returns whole buffers cannot stream; it is bounded after
		// the fact, which is all a seam can honestly do.
		out, err := p.runCommandFn(timeout, script, stdin, false)
		if err == nil && int64(len(out)) > limit {
			return nil, ErrOutputOverLimit
		}
		return p.scrubRunDiag(out, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := p.buildRunCommand(ctx, script, stdin)
	out := &limitWriter{limit: limit, cancel: cancel}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &boundedBuffer{buf: &stderr, max: 4096}
	canceled := execgroup.WatchCancel(cmd)
	// execgroup.Run, not cmd.Run: the same ssh in the same group as runCommand,
	// so the same straggler. One still holding a pipe past WaitDelay is SIGKILLed,
	// and only such a one, as runCommand's capture does (#7108, #7121, #7241).
	err := execgroup.Run(cmd)
	// RunLimited sets cmd.Stderr itself (the boundedBuffer), which disables
	// execgroup's own attachment of captured stderr to an *exec.ExitError (that
	// happens only when cmd.Stderr is unset). Attach the bounded bytes here, the
	// same way execgroup.Output and tmux's probe_liveness do, so the ssh/remote
	// diagnostics the host printed travel with the failure instead of being
	// captured and then dropped on every return path.
	if ee, ok := err.(*exec.ExitError); ok && stderr.Len() > 0 {
		ee.Stderr = stderr.Bytes()
	}
	if out.exceeded {
		return nil, ErrOutputOverLimit
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil && canceled() {
		// The timeout replaces the command's own error, and with it the
		// *exec.ExitError the stderr was attached to above. Carry the bytes on the
		// replacement: a command that wrote its reason and then stalled until the
		// deadline (a remote tar, an ssh auth prompt) is the failure whose
		// diagnostic matters most (#7323).
		timedOut := fmt.Errorf("%q timed out after %s: %w", p.sshCmd, timeout, ctx.Err())
		if stderr.Len() > 0 {
			return p.scrubRunDiag(out.buf.Bytes(), &capturedStderrError{err: timedOut, stderr: stderr.Bytes()})
		}
		return p.scrubRunDiag(out.buf.Bytes(), timedOut)
	}
	return p.scrubRunDiag(out.buf.Bytes(), err)
}

// capturedStderrError carries the bounded stderr of a command whose failure is
// not an *exec.ExitError — RunLimited's timeout. It adds nothing to the message
// and unwraps to the error it carries, so errors.Is(err, context.DeadlineExceeded)
// holds exactly as it did; accountReadBackStderr reads the bytes back.
type capturedStderrError struct {
	err    error
	stderr []byte
}

func (e *capturedStderrError) Error() string { return e.err.Error() }
func (e *capturedStderrError) Unwrap() error { return e.err }

// boundedBuffer keeps the first max bytes written and discards the rest, so a
// chatty stderr cannot grow the daemon either.
type boundedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}
