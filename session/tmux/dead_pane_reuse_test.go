package tmux

// PID-reuse safety of an unreaped held dead pane (the complement to the
// marker-mismatch guard and the sibling row.reaped refusal in dead_pane.go).
//
// On tmux <3.3 a pane root killed by a signal is reported as pane_dead=1 with
// reaped=false indefinitely, so the kernel may later hand its pid to an
// unrelated process. A launch marker naming THIS session is the only positive
// proof the live pid is still ours; the unmarked pane root of another tmux
// session on the same server is exactly the shape neither the marker-mismatch
// guard nor the live-root "child of a tmux server" check in reap.go can reject
// (both this session's pane root and a foreign one are direct children of the
// same tmux server). Without a fail-closed marker check the whole foreign pane
// tree is captured and signalled by another session's teardown.

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestCloseAndWaitForPaneExit_UnreapedDeadPaneSkipsAnUnmarkedForeignPaneRoot
// reproduces the bug end-to-end against a real tmux server: the victim is a
// plain, unmarked `tmux new-session` window on the test's private server, and
// the af teardown is driven by the same mock executor the dead-pane tests use,
// fed an UNREAPED held dead pane row whose pane_pid is the victim's pane root.
//
// Before the fix, deadPaneProcesses' not-reaped arm accepted an unmarked live
// pid as this session's own pane root, the live-root check in reap.go passed
// (the victim IS a child of a tmux server), and the teardown reaped the foreign
// pane tree cleanly while reporting PaneStateKnown/err=nil. After the fix, the
// not-reaped arm requires THIS session's marker; an unmarked pid is ambiguous
// rather than determinate-foreign, so it refuses with a CAPTURE ERROR. That
// keeps captureErr non-nil, so closeAndWaitForPaneExit refuses worktree cleanup
// (PaneStateUnknown) instead of marking the close clean and authorizing
// destructive cleanup over a detached descendant — while still never capturing
// or signalling the victim, which is left untouched. And because the ownership
// ambiguity must OUTLIVE the attempt (#7988), the af session's own kill-session
// never runs either: the row and the session are the evidence every retry
// re-decides, so they stay standing while the ambiguous process lives.
func TestCloseAndWaitForPaneExit_UnreapedDeadPaneSkipsAnUnmarkedForeignPaneRoot(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)
	// The victim: a plain, unmarked tmux session the user created on the same
	// server — the exact population the marker-mismatch guard cannot see (it
	// has no marker to mismatch). Its pane root is a direct child of the tmux
	// server, so the live-root check in reap.go cannot tell it from this
	// session's own pane root.
	victim := fmt.Sprintf("af_test_unmarked_victim_%d", time.Now().UnixNano())
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", victim, "sleep", "300").Run())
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

	// Sanity: the victim is exactly the shape the bug fires on — an unmarked
	// child of the tmux server, so neither the marker-mismatch guard nor the
	// live-root check could reject it before this fix.
	_, markerStatus := proctree.LookupEnv(victimPID, EnvMarkerSession)
	require.NotEqual(t, proctree.EnvFound, markerStatus,
		"the victim must not carry an AF_SESSION marker — it models a session af did not launch")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	parent, ok := snap[victimRoot.PPID]
	require.True(t, ok && strings.HasPrefix(parent.Comm, "tmux"),
		"the victim pane root must be a direct child of a tmux server (got parent comm %q)", parent.Comm)

	// Feed the victim's pid as an UNREAPED held dead pane row (empty status,
	// no version — the shape a server that cannot report the death fields
	// answers for a signal death indefinitely) into the teardown of an
	// unrelated af session driven by the mock executor.
	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-unmarked", ""), "sh", NewMockPtyFactory(t),
		heldPaneExec(t, victimPID, "", "", "", &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.Error(t, err, "an unmarked pid behind an unreaped dead row must refuse the teardown rather than mark the close clean")
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous)
	require.Equal(t, PaneStateUnknown, state)
	require.False(t, killed,
		"kill-session must not run while the dead pane's ownership is undecided — the row is the retry's evidence")
	require.True(t, proctree.AliveSame(victimRoot),
		"the teardown signalled an unmarked process that reused the dead pane's pid — a foreign session's pane tree was captured")
	require.NoError(t, exec.Command("tmux", "has-session", "-t", ExactTarget(victim)).Run(),
		"the victim tmux session must be untouched")
}

// TestDeadPaneProcesses_UnreapedArmRequiresThisSessionsMarker is the
// table-level pin on the refusal shapes of the not-reaped arm: a marker
// naming another session, and no marker at all. Both rows carry
// deathFields=false — the answering server cannot report the death fields,
// so an unreaped row cannot prove tmux still holds the pid and the marker is
// required. The marker-matching positive case is covered end-to-end by
// TestCloseAndWaitForPaneExit_DeadPaneWithARunningRootStopsTheRoot (an
// af-launched pane root carries AF_SESSION and is reaped). Both negative
// shapes must refuse (asLive=false, no procs), so the live-root checks in
// reap.go are never even consulted for a pid that was reused. They differ
// in how they refuse: a marker naming another session is a determinate
// foreign process, so the mismatch guard returns a successful empty
// capture; an ABSENT marker is ambiguous, so the not-reaped arm surfaces a
// capture error wrapping errDeadPaneOwnershipAmbiguous instead — the signal
// every kill-session path refuses on, keeping the close from being marked
// clean AND keeping kill-session itself from running.
func TestDeadPaneProcesses_UnreapedArmRequiresThisSessionsMarker(t *testing.T) {
	const session = "af_dead_pane_reuse"

	// A live, unmarked process behind an unreaped dead row: the kernel reused
	// the dead pane's pid, and the new owner carries no ownership marker. This
	// is the population the bug shipped on (a foreign session's pane root).
	// The snapshot is taken AFTER the process starts so it is PRESENT — the
	// not-reaped arm's case-present branch, the one the fix tightens. An
	// unmarked pid is ambiguous (it may be this session's own pre-marker root),
	// so the arm refuses with a capture error rather than a successful empty
	// capture, so the close cannot authorize destructive cleanup over a
	// detached descendant.
	stranger := startStranger(t, nil)
	require.True(t, inSnapshot(t, stranger.PID), "the stranger must be present in the snapshot for the not-reaped arm to fire")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	row := paneRow{pid: stranger.PID, dead: true, reaped: false}
	procs, asLive, perr := deadPaneProcesses(snap, session, row)
	require.Error(t, perr, "an unmarked live pid behind an unreaped dead row must surface a capture error, not a successful empty capture")
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"the refusal must carry the sentinel every kill-session path gates on")
	require.Contains(t, perr.Error(), "af sessions kill",
		"the refusal must name the remedy, as the sibling pane-row errors do")
	// #8010: the remedy must say what af cannot tell and what the user does —
	// it must not promise a re-run completes, because while the pid lives
	// every re-run refuses the same way.
	require.Contains(t, perr.Error(), strconv.Itoa(stranger.PID),
		"the refusal must name the pid it refuses on")
	require.Contains(t, perr.Error(), "carries no "+EnvMarkerSession+" marker, so af cannot tell whether it belongs to this session",
		"the refusal must say why the pid is undecidable")
	require.Contains(t, perr.Error(), "stop it, then re-run",
		"the remedy is: if the pid is this session's, stop it, then re-run")
	require.NotContains(t, perr.Error(), "to completion",
		"the refusal must not promise a re-run completes — while the pid lives, every re-run refuses the same way")
	require.False(t, asLive, "an unmarked live pid behind an unreaped dead row must not be captured as a live root")
	require.Empty(t, procs, "an unmarked live pid behind an unreaped dead row must capture no survivors")

	// A live process whose marker names ANOTHER session: the existing
	// marker-mismatch guard, unchanged by this fix. A mismatched marker is a
	// determinate foreign process, so this refuses with a successful empty
	// capture (no error), unlike the unmarked shape above.
	foreign := startStranger(t, []string{EnvMarkerSession + "=af_someone_else"})
	require.True(t, inSnapshot(t, foreign.PID), "the foreign process must be present in the snapshot for the not-reaped arm to fire")
	snap, err = proctree.Snapshot()
	require.NoError(t, err)
	row = paneRow{pid: foreign.PID, dead: true, reaped: false}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.NoError(t, perr)
	require.False(t, asLive, "a live pid marked for another session must not be captured as a live root")
	require.Empty(t, procs, "a live pid marked for another session must capture no survivors")
}

// TestDeadPaneProcesses_UnreapedRowOnTmux33AcceptsAnUnmarkedRoot is the
// complement pin for the same arm (#7988): where the answering server reports
// the death fields (row.deathFields — tmux ≥3.3), an unreaped row PROVES tmux
// still holds the pid as this pane's child, so reuse is impossible and a
// markerless live pid is accepted as this session's own root, exactly as
// before the marker requirement existed. The marker decides only where the
// row cannot prove that — the ambiguous arm above.
func TestDeadPaneProcesses_UnreapedRowOnTmux33AcceptsAnUnmarkedRoot(t *testing.T) {
	const session = "af_dead_pane_reuse_33"

	root := startStranger(t, nil)
	require.True(t, inSnapshot(t, root.PID), "the process must be present in the snapshot for the not-reaped arm to fire")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	row := paneRow{pid: root.PID, dead: true, reaped: false, deathFields: true}
	procs, asLive, perr := deadPaneProcesses(snap, session, row)
	require.NoError(t, perr,
		"a markerless live pid behind a tmux-held unreaped row must not refuse — tmux holding the pid makes reuse impossible")
	require.True(t, asLive,
		"a markerless live pid behind a tmux-held unreaped row must be accepted as the pane's own root")
	require.Empty(t, procs)
}

// TestDeadPaneProcesses_UnreapedRowWithANonServerChildPidIsAReuse pins the
// reuse arm: on a row that cannot prove tmux still holds the pid, the parent
// link settles reuse — an unreaped pane root stays a direct child of its tmux
// server until tmux reaps it, so a live pid that is NOT such a child is a
// determinate reuse. That verdict is valid ONLY where the named server is
// itself verifiably alive in the snapshot (present and tmux-commed): a server
// that dies without reaping reparents its still-running root to init, which
// reads the same "not the server's child" way, so a dead or non-tmux server
// pid — and a row that names no server at all — falls through to the
// ambiguity sentinel (#7988), never the determinate empty capture.
func TestDeadPaneProcesses_UnreapedRowWithANonServerChildPidIsAReuse(t *testing.T) {
	const session = "af_dead_pane_reuse"

	// Determinate reuse: the row names a server that is VERIFIABLY ALIVE —
	// its pid is present in the snapshot and tmux-commed — and the live
	// pid's parent is not it. An own unreaped pane root would still be that
	// server's child, so a pid that is not is a kernel reissue: the reaped
	// arm's empty capture, never the sentinel. A real tmux server so the
	// named pid is genuinely tmux-commed in the snapshot — the only shape
	// the speed-up (#8010) was ever sound for.
	tmuxServerPID := startIsolatedTmuxServerPID(t)
	stranger := startStranger(t, nil)
	require.True(t, inSnapshot(t, stranger.PID), "the pid must be present in the snapshot for the not-reaped arm to fire")
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	server, ok := snap[tmuxServerPID]
	require.True(t, ok && strings.HasPrefix(server.Comm, "tmux"),
		"the named server pid must be present and tmux-commed in the snapshot for the determinate-reuse arm to fire")
	require.NotEqual(t, snap[stranger.PID].PPID, tmuxServerPID,
		"the stranger's parent must not be the named server, so the pid is not the server's child")
	row := paneRow{pid: stranger.PID, dead: true, reaped: false, server: ServerIdentity{PID: tmuxServerPID}}
	procs, asLive, perr := deadPaneProcesses(snap, session, row)
	require.NoError(t, perr,
		"a live pid that is not the verifiably-live named server's child is a determinate reuse, not an ambiguity")
	require.False(t, asLive, "a reused pid is never captured as the pane's live root")
	require.Empty(t, procs, "a reused pid captures nothing, exactly as the reaped arm returns")

	// The complement the property keeps: the same unmarked pid that IS the
	// named server's child stays ambiguous — it may still be this session's
	// own pre-marker pane root. The stranger's real parent is this test
	// binary (os.Getpid()), so naming os.Getpid() as the server keeps the
	// child relation, and the arm refuses with the sentinel.
	row.server = ServerIdentity{PID: os.Getpid()}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"an unmarked pid that is still the answering server's child stays ambiguous on a row that cannot prove the hold")
	require.False(t, asLive)
	require.Empty(t, procs)

	// A named server pid that is present but NOT tmux-commed (a server that
	// died and whose pid was recycled by a non-tmux process, or a row whose
	// named server was never a tmux server) cannot prove the reuse: the
	// still-running root may have been orphaned to init when the server
	// died. Pid 1 (init) is present in every snapshot but never tmux-commed.
	row = paneRow{pid: stranger.PID, dead: true, reaped: false, server: ServerIdentity{PID: 1}}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"a named server pid that is not tmux-commed may be a dead server — refuse rather than drop an orphaned root")
	require.False(t, asLive)
	require.Empty(t, procs)

	// Where the row names no server at all, parent evidence alone was never
	// enough to negate ownership: an orphaned root reparented to init reads
	// identically to a reuse under a non-tmux parent, so the sentinel is the
	// only sound verdict.
	row = paneRow{pid: os.Getpid(), dead: true, reaped: false}
	procs, asLive, perr = deadPaneProcesses(snap, session, row)
	require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
		"an unnamed server can never prove a reuse — the parent link alone cannot exclude an orphaned root")
	require.False(t, asLive)
	require.Empty(t, procs)
}

// TestParsePaneRow_DeathFieldsVersion pins how a row tells the two row kinds
// apart: the trailing #{version} field names the answering server, and ≥3.3
// is where tmux can report pane_dead_signal/pane_dead_time. A row that
// cannot name its server — an old tmux's truncated reply, or a reader that
// predates the field — reads exactly like <3.3: the safe direction.
func TestParsePaneRow_DeathFieldsVersion(t *testing.T) {
	row, err := parsePaneRow("123|1||123:0:/dev/pts/0|1|/dev/pts/0|1|456|$1|3.4")
	require.NoError(t, err)
	require.True(t, row.deathFields, "a tmux ≥3.3 server reports the death fields")

	row, err = parsePaneRow("123|1||123:0:/dev/pts/0|1|/dev/pts/0|1|456|$1|tmux 3.3a")
	require.NoError(t, err)
	require.True(t, row.deathFields, "a tmux -V style version answer parses the same")

	row, err = parsePaneRow("123|1||123:0:/dev/pts/0|1|/dev/pts/0|1|456|$1|3.2a")
	require.NoError(t, err)
	require.False(t, row.deathFields, "tmux <3.3 cannot report a signal death")

	row, err = parsePaneRow("123|1||123:0:/dev/pts/0|1|/dev/pts/0|1|456|$1")
	require.NoError(t, err)
	require.False(t, row.deathFields, "a row that cannot name its server reads like <3.3")
}

// TestCloseAndWaitForPaneExit_AmbiguousDeadPaneDoesNotKillSession is the
// waiting-side pin that an ownership ambiguity OUTLIVES the attempt (#7988):
// a live unmarked pid behind an unreaped dead row whose answering server
// cannot report the death fields refuses BEFORE any kill-session runs —
// kill-session is the act that would destroy the row, the session, and the
// ambiguity's evidence, leaving a markerless own root (a `nohup` process tab
// that ignores HUP) running with nothing left for a retry to re-decide. The
// refusal keeps the session standing: a second close re-reads the same row,
// refuses the same way, and still kills nothing.
func TestCloseAndWaitForPaneExit_AmbiguousDeadPaneDoesNotKillSession(t *testing.T) {
	shrinkReapWaits(t)
	stranger := startStranger(t, nil)
	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-ambiguous", ""), "sh", NewMockPtyFactory(t),
		heldPaneExec(t, stranger.PID, "", "", "", &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.Error(t, err, "an unmarked live pid behind an unprovable unreaped row must refuse the teardown")
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous)
	require.Equal(t, PaneStateUnknown, state)
	require.False(t, killed,
		"kill-session must not run while the dead pane's ownership is undecided — the row is the retry's evidence")
	require.True(t, proctree.AliveSame(stranger), "the ambiguous process must not be signalled")

	// The retry: the session was left standing, so the same dead-pane row is
	// still there to decide — the refusal re-decides the same evidence rather
	// than having dropped the record over a live process.
	state, err = s.CloseAndWaitForPaneExit()
	require.Error(t, err, "the retry must re-decide the same evidence and refuse the same way")
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous)
	require.Equal(t, PaneStateUnknown, state)
	require.False(t, killed, "the retry must still not run kill-session while the ambiguity holds")
	require.True(t, proctree.AliveSame(stranger), "the ambiguous process must still be untouched")
}

// TestClose_AmbiguousDeadPaneSurfacesTheRefusal is the non-waiting side of
// the same pin: Close() must carry the ownership refusal in its returned
// error — not discard it with the other capture failures — so the tab-close
// callers that gate on the error keep their cleanup handle instead of
// dropping the tab over a live ambiguous pid. The session is left standing
// for the retry exactly as in the waiting path.
func TestClose_AmbiguousDeadPaneSurfacesTheRefusal(t *testing.T) {
	stranger := startStranger(t, nil)
	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-ambiguous-close", ""), "sh", NewMockPtyFactory(t),
		heldPaneExec(t, stranger.PID, "", "", "", &killed))

	state, err := s.Close()
	require.Error(t, err,
		"the non-waiting Close must surface the ownership refusal — a silent Known would drop the tab over a live process")
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous)
	require.False(t, killed,
		"kill-session must not run while the dead pane's ownership is undecided")
	require.True(t, proctree.AliveSame(stranger), "the ambiguous process must not be signalled")
	require.Equal(t, PaneStateKnown, state,
		"every tmux command answered — the session's state is established: alive, and deliberately left standing")
}

// TestCloseAndWaitForPaneExit_UnreapedRowOnTmux33ReapsAnUnmarkedRoot is the
// end-to-end pin for the no-needless-refusal direction (#7988): where the
// answering server reports the death fields (mock answers #{version} like a
// tmux ≥3.3), an unreaped dead-pane row proves tmux still holds the pid —
// reuse is impossible — so a markerless live pid behind it is this session's
// own root and the teardown neither refuses nor skips the kill. The accept
// verdict itself is pinned by the deadPaneProcesses unit test above, and the
// reaped-with-session outcome is pinned by the markerless real-tmux variant
// (a root under a REAL server is reapable). Here the pid stays alive on
// purpose: it is this test binary's own descendant, and reapProtectedSet
// spares the reaper's descendants whenever no positively-identified tmux
// server sits between — the protection system doing its job, not the accept
// path refusing anything.
func TestCloseAndWaitForPaneExit_UnreapedRowOnTmux33AcceptsAnUnmarkedRoot(t *testing.T) {
	shrinkReapWaits(t)
	// startStranger's parent is this test binary (tmux.test), which is what
	// the verified-child check in reap.go keys on — the shape a pane root
	// legitimately takes (a direct child of a tmux server).
	stranger := startStranger(t, nil)
	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-tmux33", ""), "sh", NewMockPtyFactory(t),
		heldPaneExecVersion(t, "3.4", stranger.PID, "", "", "", &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.NoError(t, err,
		"a tmux-held unreaped row proves the pid is still this pane's root — no marker is needed to accept it")
	require.Equal(t, PaneStateKnown, state)
	require.True(t, killed, "the session teardown must still run")
	require.True(t, proctree.AliveSame(stranger),
		"the captured pid is this test binary's own descendant — the reaper's protected set spares it by design")
}

// inSnapshot reports whether pid is present in a fresh process-table snapshot,
// so a test can prove it is exercising the present arm of deadPaneProcesses.
func inSnapshot(t *testing.T, pid int) bool {
	t.Helper()
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	_, ok := snap[pid]
	return ok
}

// startIsolatedTmuxServerPID starts a throwaway tmux session on the test's
// private server and returns that server's pid — the #{pid} a real pane row
// would carry — so a test can name a verifiably live, tmux-commed server for
// the determinate-reuse arm.
func startIsolatedTmuxServerPID(t *testing.T) int {
	t.Helper()
	testguard.IsolateTmux(t)
	name := fmt.Sprintf("af_test_server_%d", time.Now().UnixNano())
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", name, "sleep", "300").Run())
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
	var serverPID int
	require.Eventually(t, func() bool {
		out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(name), "#{pid}").Output()
		if err != nil {
			return false
		}
		serverPID, err = strconv.Atoi(strings.TrimSpace(string(out)))
		return err == nil && serverPID > 1
	}, 5*time.Second, 20*time.Millisecond, "the tmux server never reported its pid")
	return serverPID
}

// shimStartCommand is what #{pane_start_command} answers for a pane af
// launched through its exec shim: the sessionenv marker and the recorded
// command as the wrapper's last word are what paneLaunchIsRecorded reads as
// launch provenance — the fixture sessions run program "true", so that is the
// command the string must end with — and as stampCmd it is what the stamp's
// command pin (@af_pane_cmd) byte-matches against.
const shimStartCommand = "/usr/bin/af " + sessionenv.ExecMarker + " sh 0 true"

// paneState is the part of a dead pane's row the stamp's freshness is judged
// against: the deaths counter the pane-died hook maintains, the pane's
// reported pty name, the command the stamp pinned (@af_pane_cmd), and the
// start command tmux records now. stampCmd == startCmd is what a commandless
// respawn — which re-ran the shim — reports.
type paneState struct {
	deaths, tty, stampCmd, startCmd string
}

// freshPane is the state a shim-stamped pane reports after its first death:
// its own exit is the counter's first increment, so the stamp's deaths field
// is exactly one behind.
func freshPane() paneState {
	return paneState{deaths: "1", tty: "/dev/pts/0", stampCmd: shimStartCommand, startCmd: shimStartCommand}
}

func (s paneState) cmdMatch() string {
	if s.stampCmd == s.startCmd {
		return "1"
	}
	return "0"
}

// heldPaneExec answers every pane query as tmux would for one held dead pane:
// it expands whatever format was asked for, so the fixture tracks the query
// instead of a canned shape. Every command is accepted, including kill-session.
func heldPaneExec(t *testing.T, pid int, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	return deadPaneExec(t, strconv.Itoa(pid), strconv.Itoa(pid)+":0:/dev/pts/0", freshPane(), status, signal, deadTime, killed)
}

// heldPaneExecVersion is heldPaneExec whose mock server also answers
// #{version} — a tmux new enough to report the death fields (≥3.3), where an
// unreaped dead-pane row proves tmux still holds the pid as the pane's child.
func heldPaneExecVersion(t *testing.T, version string, pid int, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	return deadPaneExecVersion(t, version, strconv.Itoa(pid), strconv.Itoa(pid)+":0:/dev/pts/0", freshPane(), status, signal, deadTime, killed)
}

// deadPaneExpand builds the row expander deadPaneExec answers with. version is
// what #{version} answers; "" models a server that cannot name its version,
// which the row's death-fields decision reads exactly like tmux <3.3 — an
// unreaped dead-pane row that cannot prove tmux still holds the pid.
func deadPaneExpand(panePID, stamp string, state paneState, status, signal, deadTime, version string) *strings.Replacer {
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
	)
}

// deadPaneExec is heldPaneExec with independent control over the pid fields
// and the pane's incarnation state: panePID is what #{pane_pid} expands to —
// "" models tmux ≥3.8's held dead pane (#5319) — stamp is what the pane's
// @af_pane_pid bundle answers ("" for a pane that was never recorded), and
// state carries the freshness inputs: the deaths counter, the reported pty
// name, and the stamped/recorded commands the server-side equality reads.
func deadPaneExec(t *testing.T, panePID, stamp string, state paneState, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	return deadPaneMock(deadPaneExpand(panePID, stamp, state, status, signal, deadTime, ""), killed)
}

// deadPaneExecVersion is deadPaneExec whose mock server answers #{version}.
func deadPaneExecVersion(t *testing.T, version, panePID, stamp string, state paneState, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	return deadPaneMock(deadPaneExpand(panePID, stamp, state, status, signal, deadTime, version), killed)
}

func deadPaneMock(expand *strings.Replacer, killed *bool) cmd_test.MockCmdExec {
	return cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			if strings.Contains(c.String(), "kill-session") && killed != nil {
				*killed = true
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			if strings.Contains(s, "list-panes") || strings.Contains(s, "display-message") {
				return []byte(expand.Replace(c.Args[len(c.Args)-1]) + "\n"), nil
			}
			return nil, nil
		},
	}
}

// laggingDeathsExec is deadPaneExec whose deaths counter stays empty for the
// first 150ms of row reads — pane_dead already visible while the queued
// pane-died hook has not incremented @af_pane_deaths yet (#5335) — then
// counts the death. The lag is wall-clock, not read-counted: the race is a
// server-queue delay, and both the panePID read AND the later list-panes
// capture have to see it for the window to matter.
func laggingDeathsExec(t *testing.T, panePID, stamp string, state paneState, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	lagging := state
	lagging.deaths = ""
	lagExpand := deadPaneExpand(panePID, stamp, lagging, status, signal, deadTime, "")
	liveExpand := deadPaneExpand(panePID, stamp, state, status, signal, deadTime, "")
	var lagUntil time.Time
	return cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			if strings.Contains(c.String(), "kill-session") && killed != nil {
				*killed = true
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			if strings.Contains(s, "list-panes") || strings.Contains(s, "display-message") {
				if lagUntil.IsZero() {
					lagUntil = time.Now().Add(150 * time.Millisecond)
				}
				expand := liveExpand
				if time.Now().Before(lagUntil) {
					expand = lagExpand
				}
				return []byte(expand.Replace(c.Args[len(c.Args)-1]) + "\n"), nil
			}
			return nil, nil
		},
	}
}

// uncollectedDeathsExec models the Ubuntu utempter failure mode the deaths
// wait must survive: tmux marks pane_dead but never collects the root's exit
// status — SIGCHLD lost in utempter's SIG_DFL window (#4682) — and pane-died,
// which fires on collection rather than on pane_dead, never increments the
// counter. The first run-shell nudge delivers the SIGCHLD that collects the
// root; the status bundle and the deaths counter then land together.
func uncollectedDeathsExec(t *testing.T, panePID, stamp string, state paneState, status, signal, deadTime string, killed *bool) cmd_test.MockCmdExec {
	before := deadPaneExpand(panePID, stamp,
		paneState{deaths: "", tty: state.tty, stampCmd: state.stampCmd, startCmd: state.startCmd}, "", "", "", "")
	after := deadPaneExpand(panePID, stamp, state, status, signal, deadTime, "")
	var collected bool
	return cmd_test.MockCmdExec{
		RunFunc: func(c *exec.Cmd) error {
			s := c.String()
			if strings.Contains(s, "kill-session") && killed != nil {
				*killed = true
			}
			if strings.Contains(s, "run-shell") {
				collected = true
			}
			return nil
		},
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			s := c.String()
			if strings.Contains(s, "list-panes") || strings.Contains(s, "display-message") {
				expand := before
				if collected {
					expand = after
				}
				return []byte(expand.Replace(c.Args[len(c.Args)-1]) + "\n"), nil
			}
			return nil, nil
		},
	}
}
