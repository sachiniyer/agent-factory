package tmux

// Launch identity of a marker-matched live pid behind an unreaped held dead
// pane (#8007). The AF_SESSION marker carries only the reusable sanitized
// session name, so a pid reused by a same-titled session from ANOTHER
// agent-factory home — even on another tmux server — matches it, and before
// this fix deadPaneProcesses accepted such a pid as this session's own pane
// root and handed its whole tree to the reaper.
//
// A marked pid is now accepted only when the same server that answered the
// row still parents it (row.server.PID), its launch markers name THIS launch
// (the row's own AF_SESSION_GEN answer and this af home), and the live
// instance still carries the snapshot's StartID after the environment was
// read — the time-of-check the review's N5 finding required re-proving.
// Every "cannot decide" stays ambiguous rather than a match, on the same
// errDeadPaneOwnershipAmbiguous path #7988 introduced.
//
// The rows below are built through parsePaneRow rather than paneRow literals
// so the raw field list — including the generation the row's trailing field
// carries — is what production parses, the same reply a real list-panes or
// display-message produces.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// deadPaneRowFor renders the row paneRowFormat answers for a held dead pane:
// pane_pid, dead=1, empty death fields, the @af_pane_pid bundle, deaths,
// pty, command pin, server pid, session id, version, and the session-env
// generation the answer's trailing field carries. serverPID 0 stands in for
// a reply that cannot name its server; version "3.2" keeps the row on the
// cannot-prove-the-hold side of row.deathFields.
func deadPaneRowFor(t *testing.T, pid, serverPID int, sessionID, version, generation string) paneRow {
	t.Helper()
	raw := fmt.Sprintf("%d|1||%d:0:/dev/pts/0|1|/dev/pts/0|1|%d|%s|%s|%s",
		pid, pid, serverPID, sessionID, version, generation)
	row, err := parsePaneRow(raw)
	require.NoError(t, err)
	return row
}

// markedLaunchEnv is the marker set sessionEnvFlags stamps on every
// tmux >= 3.2 launch: the session name, the minted launch generation and the
// owning AF home.
func markedLaunchEnv(session, generation, home string) []string {
	return []string{
		EnvMarkerSession + "=" + session,
		EnvMarkerGeneration + "=" + generation,
		EnvMarkerHome + "=" + home,
	}
}

// TestDeadPaneProcesses_MarkedForeignPidBehindUnreapedRowIsAReuse pins the
// property-1 shapes of #8007: a live pid behind an unreaped dead-pane row is
// captured only when it is THIS launch's pane root, on THIS answering server.
// A same-titled session from another AF home or another tmux server is a
// determinate reuse — the reaped arm's empty capture, never a capture error —
// while every piece of launch evidence the pid cannot supply keeps the
// refusal ambiguous. The last case is the no-regression pin: an own root
// marked for this exact launch is still accepted.
func TestDeadPaneProcesses_MarkedForeignPidBehindUnreapedRowIsAReuse(t *testing.T) {
	const session = "af_dead_pane_identity"
	ownHome, err := afHomeDir()
	require.NoError(t, err)
	foreignHome := t.TempDir()
	missingHome := filepath.Join(t.TempDir(), "missing")

	t.Run("a pid parented by another tmux server", func(t *testing.T) {
		// The pid's markers all name this launch, but the answering server —
		// the row's #{pid} — is not the process's parent. An unreaped pane
		// root stays a direct child of its server until tmux reaps it —
		// while that server still runs — so a pid a CORROBORATED live server
		// does not parent is a determinate reuse: the same-titled session's
		// root on ANOTHER tmux server. The stranger's real parent is this
		// test binary, never the isolated server.
		testguard.IsolateTmux(t)
		prove, serverPID, sessionID, _ := isolatedDeadPaneServer(t, "af_own_identity", "gen-shared")
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
		require.True(t, inSnapshot(t, stranger.PID), "the pid must be present in the snapshot for the not-reaped arm to fire")
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, serverPID, sessionID, "3.2", "gen-shared"), prove)
		require.NoError(t, perr,
			"a pid the corroborated answering server does not parent is a determinate reuse, not an ambiguity")
		require.False(t, asLive, "a reused pid is never captured as the pane's live root")
		require.Empty(t, procs)
	})

	t.Run("a pid parented by a server the resolve cannot prove", func(t *testing.T) {
		// The fake-server pin (#8032, Codex on #8040): the same parent
		// mismatch against a named server the resolve cannot prove — pid 1
		// is init, never a tmux server — is NOT a determinate foreign
		// verdict. A dead server orphans its still-running pane root to
		// init, which reads identically, so the verdict fails closed.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
		require.True(t, inSnapshot(t, stranger.PID), "the pid must be present in the snapshot for the not-reaped arm to fire")
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, 1, "$0", "3.2", "gen-shared"),
			deadPaneStubProver(0, "", "", "", errDeadPaneServerSilent))
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"an unproven named server makes the parent-mismatch read ambiguous, never a foreign verdict")
		require.Contains(t, perr.Error(), "tmux session "+session,
			"the refusal must name the session it refuses on")
		require.Contains(t, perr.Error(), strconv.Itoa(stranger.PID),
			"the refusal must name the suspect pid")
		require.Contains(t, perr.Error(), "stop it, then re-run `af sessions kill`",
			"the refusal must name the operator's way out")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a pid from another launch's generation", func(t *testing.T) {
		// The name marker matches and the parent link checks out, but the
		// launch generation the pid was stamped with is not the one the
		// answering server reports for this session.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-foreign", ownHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-own"), nil)
		require.NoError(t, perr,
			"a pid minted by another launch is a determinate reuse, not an ambiguity")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a pid from another AF home", func(t *testing.T) {
		// Same name, same generation string as the row reports, but the home
		// the pid claims resolves to a different install's directory.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", foreignHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-shared"), nil)
		require.NoError(t, perr,
			"a pid whose AF home proves a different install is a determinate reuse, not an ambiguity")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a row that cannot name the launch generation", func(t *testing.T) {
		// The session's own environment answers no AF_SESSION_GEN — a
		// pre-generation launch — so the pid's launch cannot be proven even
		// though it carries one. Ambiguous, never a match.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", ""), nil)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a launch identity the row cannot name leaves the pid undecidable — never a match")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a pid carrying no generation", func(t *testing.T) {
		// The environment WAS read and the generation marker is definitively
		// not in it — but this launch's own root can lose the variable at
		// exec (env -u or a whitelist-filtered re-exec keeps AF_SESSION and
		// drops the rest), so absence cannot prove foreignness. Undecidable,
		// never a match.
		stranger := startStranger(t, []string{
			EnvMarkerSession + "=" + session,
			EnvMarkerHome + "=" + ownHome,
		})
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-own"), nil)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a marker-matched pid whose generation cannot be read is undecidable — never a match")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a marked pid on a row that proves the hold", func(t *testing.T) {
		// The #8008 pin inside the marker arm: when the answering server
		// reports the death fields (version ≥3.3 on the row), an unreaped
		// row already proves tmux still holds the pid as THIS pane's child
		// — reuse is impossible, so the pid IS this pane's root and the
		// launch identity is never consulted. Even a pid whose generation
		// does not match is accepted on that proof alone.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-foreign", foreignHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.4", "gen-own"), nil)
		require.NoError(t, perr)
		require.True(t, asLive,
			"a row that proves tmux still holds the pid needs no launch identity — the pid IS the pane's root")
		require.Empty(t, procs)
	})

	t.Run("a pid whose AF home cannot be proven", func(t *testing.T) {
		// A home marker that resolves to nothing stat-able classifies
		// homeUnproven — never "foreign" on a guess, and never "same".
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", missingHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-shared"), nil)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"an unprovable AF home leaves the pid undecidable — never a match")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a pid the row cannot pair with its server", func(t *testing.T) {
		// serverPID 0 leaves the row without a server answer: the pid's
		// parent cannot be proven to BE the answering server, so even a full
		// marker match stays ambiguous.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, 0, "$0", "3.2", "gen-shared"), nil)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a row that cannot name its server leaves the parent link undecidable — never a match")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("this launch's own pane root", func(t *testing.T) {
		// The no-regression pin the property keeps: an own pane root on the
		// answering server, marked for this exact launch — matching name,
		// matching generation, matching home — is still accepted and reaped.
		stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
		require.True(t, inSnapshot(t, stranger.PID))
		snap, err := proctree.Snapshot()
		require.NoError(t, err)
		procs, asLive, perr := deadPaneProcesses(snap, session,
			deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-shared"), nil)
		require.NoError(t, perr)
		require.True(t, asLive,
			"an own pane root marked for this exact launch must still be accepted")
		require.Empty(t, procs)
	})
}

// TestDeadPaneProcesses_MarkerMatchRevalidatesPidIdentityAfterEnvRead pins
// property 2 of #8007: the environment read runs against the LIVE pid while
// the tree the caller reaps comes from the snapshot. If the snapshot's
// instance is gone and the pid now names another process, the environment
// just read can claim this launch for a process that is not it — so after
// the read the live pid must still carry the snapshot's StartID, and any
// failure to re-prove that is ambiguous, never a match.
func TestDeadPaneProcesses_MarkerMatchRevalidatesPidIdentityAfterEnvRead(t *testing.T) {
	const session = "af_dead_pane_toctou"
	ownHome, err := afHomeDir()
	require.NoError(t, err)

	stranger := startStranger(t, markedLaunchEnv(session, "gen-shared", ownHome))
	// A fabricated snapshot: the pid is present with the right parentage but
	// a StartID the live process does not carry — the shape the env-read
	// window leaves when the process the snapshot recorded is gone and the
	// pid was reissued between the snapshot and the read.
	snap := map[int]proctree.Process{
		stranger.PID: {
			PID:     stranger.PID,
			PPID:    os.Getpid(),
			SID:     stranger.SID,
			Comm:    "sleep",
			StartID: stranger.StartID + 1,
		},
		os.Getpid(): {PID: os.Getpid(), Comm: "tmux"},
	}
	procs, asLive, perr := deadPaneProcesses(snap, session,
		deadPaneRowFor(t, stranger.PID, os.Getpid(), "$0", "3.2", "gen-shared"), nil)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"a live pid that no longer matches the snapshot's instance is undecidable — never a match")
	require.False(t, asLive)
	require.Empty(t, procs)
}

// TestCloseAndWaitForPaneExit_MarkedForeignPaneRootBehindUnreapedRowIsNeverCaptured
// is the end-to-end pin for the same property: a REAL tmux session on the
// test's private server, launched by a different AF home and generation but
// carrying THIS session's exact AF_SESSION name — the same-titled foreign
// pane root doctor/tmux_sessions.go documents. Feeding its live pid as an
// unreaped dead-pane row must never capture or signal it, while the af
// session's own teardown still completes (a determinate reuse is not an
// ambiguity).
func TestCloseAndWaitForPaneExit_MarkedForeignPaneRootBehindUnreapedRowIsNeverCaptured(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)
	name := toTmuxName("dead-pane-marked-foreign", "")

	// The victim: a pane root of a same-titled session another AF home
	// launched on this server. Its env markers name this session's reusable
	// name but a generation and home that are not this launch's.
	victim := fmt.Sprintf("af_test_marked_victim_%d", time.Now().UnixNano())
	foreignHome := t.TempDir()
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", victim,
		"-e", EnvMarkerSession+"="+name,
		"-e", EnvMarkerGeneration+"=gen-foreign",
		"-e", EnvMarkerHome+"="+foreignHome,
		"sleep", "300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(victim)).Run() })
	var victimPID int
	require.Eventually(t, func() bool {
		out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(victim), "#{pane_pid}").Output()
		if err != nil {
			return false
		}
		victimPID, err = strconv.Atoi(strings.TrimSpace(string(out)))
		return err == nil && victimPID > 1
	}, 5*time.Second, 20*time.Millisecond, "the victim pane never reported its pid")
	victimRoot := processIdentity(t, victimPID)
	t.Cleanup(func() { _ = syscall.Kill(victimPID, syscall.SIGKILL) })

	// The victim's real parent is the test's private tmux server — the same
	// "child of a tmux server" shape this session's own pane root has, which
	// is exactly what makes the name-only marker insufficient. The mocked
	// af-session rows name that server and this launch's generation, so the
	// pid's own markers are the only thing that contradict the match.
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server (got parent comm %q)", parent.Comm)

	killed := false
	s := newTmuxSession(name, "sh", NewMockPtyFactory(t),
		deadPaneMock(deadPaneExpandIdentity(
			strconv.Itoa(victimPID), strconv.Itoa(victimPID)+":0:/dev/pts/0", freshPane(),
			"", "", "", "3.2",
			strconv.Itoa(victimRoot.PPID), "$0", "/tmp/af-victim-server.sock", "gen-own"), &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.NoError(t, err,
		"a determinate foreign occupant is an empty capture, never a teardown refusal")
	require.Equal(t, PaneStateKnown, state)
	require.True(t, killed, "the af session's own teardown must still run — a determinate reuse is not ambiguous")
	require.True(t, proctree.AliveSame(victimRoot),
		"a pid marked for this name but launched by another home and generation must never be captured or signalled")
	require.NoError(t, exec.Command("tmux", "has-session", "-t", ExactTarget(victim)).Run(),
		"the victim's session must be untouched")
}

// deadPaneExpandIdentity is deadPaneExpand plus the server and launch fields
// the row's tail carries: the #{pid} and #{session_id} the answering server
// evaluated, the socket its corroborated single-value read answers with, and
// the session-env AF_SESSION_GEN the launch stamped.
func deadPaneExpandIdentity(panePID, stamp string, state paneState, status, signal, deadTime, version, serverPID, sessionID, socketPath, generation string) *strings.Replacer {
	return strings.NewReplacer(
		"#{pane_pid}", panePID,
		"#{pane_dead}", "1",
		"#{pane_dead_status}", status,
		"#{pane_dead_signal}", signal,
		"#{pane_dead_time}", deadTime,
		"#{"+PanePidMarker+"}", stamp,
		"#{"+paneDeathsMarker+"}", state.deaths,
		"#{pane_tty}", state.tty,
		paneCommandMatchField, state.cmdMatch(),
		// After paneCommandMatchField so the == token is consumed whole: the
		// raw start command is the probe's last field.
		"#{pane_start_command}", state.startCmd,
		"#{version}", version,
		"#{pid}", serverPID,
		"#{session_id}", sessionID,
		"#{socket_path}", socketPath,
		"#{"+EnvMarkerGeneration+"}", generation,
	)
}
