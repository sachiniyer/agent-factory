package tmux

import (
	"errors"
	"io"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
)

// goneSubmitPane is the smallest pane model that drives sendKeysPasteBuffer to
// the tmux command under test. The submit path treats a failed command as
// evidence first (#8025): the caller then decides "the session is gone" ONLY
// from tmux's conclusive absence answers — "can't find session: <name>", a
// definitive no-server, or an unclassified exit 1 the server's own `ls` listing
// corroborates. Every other failure keeps its cause but must name the session,
// so no user-facing path prints a bare "exit status 1".
type goneSubmitPane struct {
	mu      sync.Mutex
	loaded  string
	pasted  bool
	pastErr error
}

// pane renders the pasted payload the way a live composer would, so the
// delivery confirmation above the boundary exits immediately on success and
// the failure under test — never a confirmation timeout — is what fails.
func (m *goneSubmitPane) frame() string {
	if m.pasted {
		return "› " + m.loaded + "\n"
	}
	return "› \n"
}

// goneSubmitExec answers every tmux command the submit path issues. Targeted
// answers are per-fate fields; the liveness evidence (has-session, ls) is
// answered the way tmux's own server does, because the classification under
// test must come from tmux's conclusive absence answer, not from a guess.
type goneSubmitFate struct {
	loadErr     error  // load-buffer's answer (nil loads stdin into the pane model)
	pasteErr    error  // paste-buffer's answer (nil lands the paste)
	boundaryErr error  // the Enter boundary queue's answer (nil emits sentinel + frame)
	hasSession  error  // has-session -t=<name> (nil = tmux says it is there)
	lsNames     string // `ls -F #{session_name}` output: the server's own listing
	lsErr       error  // non-nil makes `ls` a read that did not answer
}

func (m *goneSubmitPane) exec(fate goneSubmitFate) cmd_test.MockCmdExec {
	return cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			if c.Stdin != nil {
				b, _ := io.ReadAll(c.Stdin)
				m.mu.Lock()
				m.loaded = string(b)
				m.mu.Unlock()
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			switch {
			case hasArg(c.Args, "load-buffer"):
				return fate.loadErr
			case hasArg(c.Args, "paste-buffer"):
				if fate.pasteErr != nil {
					return fate.pasteErr
				}
				m.pasted = true
				return nil
			case hasArg(c.Args, "delete-buffer"):
				return nil
			}
			// send-keys C-u and any other fire-and-forget write.
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			switch {
			case isDeliveryBoundaryCommand(c):
				if fate.boundaryErr != nil {
					return nil, fate.boundaryErr
				}
				return []byte(deliveryBoundarySentinel + "\n" + m.frame()), nil
			case hasArg(c.Args, "has-session"):
				return nil, fate.hasSession
			case hasArg(c.Args, "ls"):
				return []byte(fate.lsNames), fate.lsErr
			case hasArg(c.Args, "capture-pane"):
				return []byte(m.frame()), nil
			case hasArg(c.Args, "display-message"):
				return []byte("0 0 1"), nil
			}
			return []byte(""), nil
		},
	}
}

func sendToGonePane(t *testing.T, m *goneSubmitPane, fate goneSubmitFate) error {
	t.Helper()
	defer withPasteDeliveryTiming(30*time.Millisecond, time.Millisecond)()
	sess := newTmuxSession("af_gone", ProgramCodex, NewMockPtyFactory(t), m.exec(fate))
	_, err := sess.SendKeysCommandObserved("hello world prompt")
	return err
}

// TestSubmitPasteGoneSurfacesSessionGone is the #8025 race: paste-buffer fails
// because tmux itself answered "can't find session" — the conclusive absence
// answer the liveness poll uses. The failure must surface as ErrSessionGone so
// callers refuse with a named reason, never the bare exit status the daemon
// used to hand to `af sessions send-prompt` users.
func TestSubmitPasteGoneSurfacesSessionGone(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		pasteErr: cantFindSessionExitError("af_gone"),
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrSessionGone,
		"tmux's own can't-find answer is conclusive absence — the caller must see the sentinel, not 'exit status 1'")
	require.NotContains(t, err.Error(), "error pasting buffer",
		"the gone verdict replaces the raw paste failure, not wraps it")
}

// TestSubmitPasteGoneCorroboratedByListing pins the second conclusive shape:
// paste-buffer fails with an UNRECOGNIZED exit 1 (tmux's "no current target"
// when the server holds no sessions at all), and the server's own `ls` listing
// — a read that happened — does not contain the name. That corroboration is
// the same evidence tmuxProvedSessionAbsent trusts everywhere else.
func TestSubmitPasteGoneCorroboratedByListing(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		pasteErr: tmuxExitOneError(t, "no current target"),
		lsNames:  "af_other\n",
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrSessionGone,
		"an unclassified exit 1 corroborated by the server's own listing is conclusive absence")
}

// TestSubmitPasteLoadGoneSurfacesSessionGone covers load-buffer: the payload
// cannot even be staged when the server answers can't-find, and the same
// conclusive-absence verdict must replace the buffer error.
func TestSubmitPasteLoadGoneSurfacesSessionGone(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		loadErr: cantFindSessionExitError("af_gone"),
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrSessionGone)
	require.NotContains(t, err.Error(), "error loading paste buffer")
}

// TestSubmitEnterBoundaryGoneSurfacesSessionGone covers the narrowest race in
// #8025: the paste lands, the session dies before the Enter boundary queue
// runs, and tmux answers can't-find — an Enter never sent, so the send must
// report the gone verdict rather than the bare boundary error.
func TestSubmitEnterBoundaryGoneSurfacesSessionGone(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		boundaryErr: cantFindSessionExitError("af_gone"),
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrSessionGone)
}

// TestSubmitPasteFailureKeepsCauseAndNamesSession is the "every other paste
// failure" half of #8025 property 3: tmux answered, but not with absence —
// the server still lists the session, so "gone" would be a lie. The error
// keeps the underlying stderr cause and gains the session name, so a wrapper
// can refuse a live session only on tmux's word, never on a guess.
func TestSubmitPasteFailureKeepsCauseAndNamesSession(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		pasteErr:   tmuxExitOneError(t, "some other tmux failure"),
		hasSession: nil, // has-session answers: the session is still there
		lsNames:    "af_gone\naf_other\n",
	})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrSessionGone,
		"a non-absence paste failure with the session still listed must NOT read as gone")
	require.Contains(t, err.Error(), "af_gone", "every other paste failure gains the session name")
	require.Contains(t, err.Error(), "some other tmux failure",
		"the underlying tmux stderr cause is preserved, not flattened to the exit status")
}

// TestSubmitPasteUnanswerableProbeKeepsAttempt pins #8025 property 2 in the
// tmux layer: a corroboration listing that does not answer cannot prove
// absence, so the failure keeps its own cause — the verdict is the paste's
// error, not "gone".
func TestSubmitPasteUnanswerableProbeKeepsAttempt(t *testing.T) {
	m := &goneSubmitPane{}
	err := sendToGonePane(t, m, goneSubmitFate{
		pasteErr: tmuxExitOneError(t, "no current target"),
		lsErr:    exec.ErrNotFound, // the corroborating listing never ran
	})
	require.Error(t, err)
	if errors.Is(err, ErrSessionGone) {
		t.Fatalf("a listing that did not answer cannot corroborate absence; got gone: %v", err)
	}
	require.Contains(t, err.Error(), "af_gone")
	require.Contains(t, err.Error(), "no current target")
}
