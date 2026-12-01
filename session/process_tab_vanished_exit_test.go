package session

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A process tab whose tmux SESSION is killed out from under the daemon (the
// server stays alive — another session holds it) used to read as a
// still-running command forever: readPaneExit folded the killed session's
// pane-less reply (exit 0, every pane field empty) into known:true (alive), so
// RecordTabExits silently skipped it and Tab.Exit stayed null while the daemon
// was live. The fix classifies that reply as known:false and stamps the exit on
// a ProbeSessionStrict-PROVEN absence, mirroring the shell-tab path (#7944's
// process-tab gap): the row records that the session — and with it the
// unobservable command — ended, with an unknown status because the gone
// session reported none.

// vanishedProcessTabInstance builds a started local instance whose agent tab is
// alive and whose deploy process tab's session pane-query and has-session are
// answered by the supplied closures — so a test can model proven/unproven/live
// answers against the SAME fixture.
func vanishedProcessTabInstance(t *testing.T,
	paneReply func(target string) ([]byte, error),
	hasSession func(target string) ([]byte, error),
) *Instance {
	t.Helper()
	log.Initialize(false)
	t.Cleanup(log.Close)
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	t.Cleanup(tmux.SetNewSessionEnvSupportForTest(true))

	const agentName = "af_vanished_process"
	procName := agentName + tmuxTabSeparator + "deploy"
	cmdExec := cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			target := tmuxTarget(c)
			switch {
			case strings.Contains(s, "has-session"):
				return hasSession(target)
			case strings.Contains(s, "display-message") || strings.Contains(s, "list-panes"):
				return paneReply(target)
			}
			return nil, nil
		},
	}
	pty := persistPtyFactory{t: t, cmdExec: cmdExec}
	gw, err := git.NewGitWorktreeFromStorage("/tmp/vanished-process-repo", t.TempDir(), "vanished",
		"vanished-branch", "", false, true)
	require.NoError(t, err)
	return &Instance{
		Title:       "vanished",
		Path:        "/tmp/vanished-process-repo",
		Program:     "claude",
		backend:     &LocalBackend{},
		started:     true,
		gitWorktree: gw,
		Tabs: []*Tab{
			newAgentTab(tmux.NewTmuxSessionFromSanitizedNameWithDeps(agentName, "claude", pty, cmdExec)),
			{ID: "deploy", Name: "deploy", Kind: TabKindProcess, Command: "./deploy.sh",
				tmux: tmux.NewTmuxSessionFromSanitizedNameWithDeps(procName, "./deploy.sh", pty, cmdExec)},
		},
	}
}

// vanishedReply is the all-empty reply a missing session produces on a live
// tmux server (measured on tmux 3.5a): every pane-sourced field empty, only the
// server version and the command-equality digit ("1", empty==empty) filled.
const vanishedReply = "|||||3.5a||||1|\n"

// The deploy session's name, for matching pane-query and has-session targets.
const vanishedProcName = "af_vanished_process" + tmuxTabSeparator + "deploy"

// On a ProbeSessionStrict-PROVEN absence the vanished process tab is stamped:
// Tab.Exit records the session ended, with an unknown status (the gone session
// reported none) and the probe time. Before the fix this row stayed null
// forever while the daemon was live.
func TestRecordTabExitsStampsAProcessTabWhoseSessionVanished(t *testing.T) {
	inst := vanishedProcessTabInstance(t,
		func(target string) ([]byte, error) {
			if target == vanishedProcName {
				return []byte(vanishedReply), nil
			}
			return nil, nil
		},
		func(target string) ([]byte, error) {
			// The agent session exists; the deploy session is gone, and tmux
			// says so with its exact absence diagnostic.
			if target == vanishedProcName {
				return nil, tmuxAbsentExitErr(target)
			}
			return nil, nil
		},
	)

	require.Nil(t, inst.TabsData()[1].Exit, "the roster reports no exit until something looks")

	inst.RecordTabExits()

	after := inst.TabsData()
	require.NotNil(t, after[1].Exit,
		"a process tab whose tmux session was killed while the server stayed alive must record an exit")
	stamp := after[1].Exit
	assert.False(t, stamp.StatusKnown, "the killed session reported no status — it is gone, not exited-with-code")
	assert.Zero(t, stamp.Status)
	require.False(t, stamp.At.IsZero(), "the exit is stamped at probe time")
	assert.WithinDuration(t, time.Now(), stamp.At, time.Second)
}

// A vanished session whose absence ProbeSessionStrict CANNOT prove — here, a
// has-session that fails with a connect failure the strict classifier leaves
// unproven (EACCES / wrapper failure, the unrecognized shape that is unknown
// never dead, #7944) — must NOT be stamped. Unproven absence would fabricate
// the record this field exists to keep honest. The pane probe still reads
// known:false; the absence probe is the guard, exactly like the shell-tab path.
func TestRecordTabExitsDoesNotStampAProcessTabOnUnprovenAbsence(t *testing.T) {
	inst := vanishedProcessTabInstance(t,
		func(target string) ([]byte, error) {
			if target == vanishedProcName {
				return []byte(vanishedReply), nil
			}
			return nil, nil
		},
		func(target string) ([]byte, error) {
			if target == vanishedProcName {
				// Not tmux's exit-1 "can't find session": a connect failure the
				// strict classifier leaves unproven, never dead.
				return nil, errors.New("error connecting to /tmp/af.sock (Permission denied)")
			}
			return nil, nil
		},
	)

	inst.RecordTabExits()

	assert.Nil(t, inst.TabsData()[1].Exit,
		"unproven absence never stamps a process tab — the gone session's status stays unknown, not fabricated")
}

// A LIVE process tab (the pane probe answers known:true, dead:false) is never
// routed to the absence probe: an answered live pane short-circuits before it,
// so a session that happens to be unreachable on the strict probe cannot
// fabricate the live command's end either.
func TestRecordTabExitsLeavesALiveProcessTabUnstamped(t *testing.T) {
	// A live pane row: pane_dead "0", pane_pid populated. The absence probe is
	// stubbed to PROVE absence (the most tempting wrong answer), so the only
	// thing that can keep a live row unstamped is routing the live pane probe
	// before it.
	liveReply := "0||||6558|3.5a||||/dev/pts/1|1|\n"
	inst := vanishedProcessTabInstance(t,
		func(target string) ([]byte, error) {
			if target == vanishedProcName {
				return []byte(liveReply), nil
			}
			return nil, nil
		},
		func(target string) ([]byte, error) {
			// Stubbed to prove absence — would stamp wrongly if the live pane
			// probe did not short-circuit first.
			if target == vanishedProcName {
				return nil, tmuxAbsentExitErr(target)
			}
			return nil, nil
		},
	)

	inst.RecordTabExits()

	assert.Nil(t, inst.TabsData()[1].Exit,
		"a process tab whose pane probe answers known:true, dead:false is live and must never be stamped")
}
