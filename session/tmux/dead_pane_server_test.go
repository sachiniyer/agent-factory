package tmux

// Server-identity corroboration for a live pid behind an unreaped dead-pane
// row (#8032). A verdict that reads "not the server's child" as a determinate
// reuse is sound only while the server the row names still runs — a tmux
// server that dies without reaping orphans its still-running pane root to
// init, which reads identically. These tests pin the gate: a corroborated
// same live instance keeps the empty-capture reuse verdict, and every shape
// the resolve cannot prove — a dead server, a reissued pid, a server the
// probe cannot answer — is the ambiguous refusal instead.

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// deadPaneStubProver builds the production deadPaneServerProver over a fixed
// probe answer — the same place serverSocketPIDForWithin was a seam: the tmux
// round trip is stubbed, while the merge rules and resolveServerIdentity's
// kernel proof run for real.
func deadPaneStubProver(pid int, sessionID, generation, socketPath string, err error) deadPaneServerProof {
	return deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return pid, sessionID, generation, socketPath, err
		},
		func() time.Duration { return tmuxCommandTimeout })
}

// errDeadPaneServerSilent is the answer a dead server gives: the probe could
// not be answered, so nothing the row claims about it can be corroborated.
var errDeadPaneServerSilent = errors.New("the server did not answer the probe")

// isolatedDeadPaneServer starts a REAL tmux session on the test's private
// server stamped with generation and returns the corroborated prover a
// capture would build over that server's own answers, along with the fields
// the row's server pin carries (the server's pid and the session's id).
// testguard.IsolateTmux must already have run.
func isolatedDeadPaneServer(t *testing.T, name, generation string) (prove deadPaneServerProof, serverPID int, sessionID, socketPath string) {
	t.Helper()
	// CombinedOutput, not Run: a bare `exit status 1` hid the cause of both
	// #4217 sightings. tmux's own message names it.
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", name,
		"-e", EnvMarkerGeneration+"="+generation, "sleep", "300").CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session %s on the isolated server: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget(name)).Run() })
	var out []byte
	var err error
	require.Eventually(t, func() bool {
		out, err = exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(name),
			"#{pid} #{session_id} #{socket_path}").Output()
		return err == nil && len(strings.Fields(string(out))) == 3
	}, 5*time.Second, 20*time.Millisecond, "the isolated server never answered its identity")
	fields := strings.Fields(strings.TrimSpace(string(out)))
	serverPID, err = strconv.Atoi(fields[0])
	require.NoError(t, err)
	sessionID, socketPath = fields[1], fields[2]
	// The binding proof must answer on this OS — the same assert
	// reap_foreign_server_test makes — or every corroborated verdict below
	// pins nothing.
	resolved := resolveServerIdentity(ServerIdentity{Socket: socketPath, PID: serverPID}, tmuxCommandTimeout)
	require.NotZero(t, resolved.StartID,
		"the per-socket binding proof must answer on this OS or the corroborated verdicts pin nothing")
	prove = deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return serverPID, sessionID, generation, socketPath, nil
		},
		func() time.Duration { return tmuxCommandTimeout })
	return prove, serverPID, sessionID, socketPath
}

// killedIsolatedServerPID runs a REAL tmux server on the test's private
// socket, names its pid, then kills the whole server — the honest shape of
// the dead server a dead-pane row can still name. The pid is absent from
// every later snapshot.
func killedIsolatedServerPID(t *testing.T) int {
	t.Helper()
	sess := fmt.Sprintf("af_dead_server_%d", time.Now().UnixNano())
	require.NoError(t, exec.Command("tmux", "new-session", "-d", "-s", sess, "sleep", "300").Run())
	out, err := exec.Command("tmux", "display-message", "-p", "-t", ExactTarget(sess), "#{pid}").Output()
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	require.NoError(t, exec.Command("tmux", "kill-server").Run())
	// A dead server must actually be gone from the process table, or the
	// row's named server is not the shape under test.
	require.Eventually(t, func() bool {
		_, err := proctree.Lookup(pid)
		return err != nil
	}, 5*time.Second, 20*time.Millisecond, "the killed server's pid never left the process table")
	return pid
}

// orphanSnapshot is the snapshot the kernel answers after the pid's tmux
// server died without reaping: the still-running pane root reparented to
// init. The fabricated PPID is the whole point — the verdict reads the
// snapshot's parent link, and init is what the kernel reports for an orphan.
func orphanSnapshot(t *testing.T, pid int) map[int]proctree.Process {
	t.Helper()
	snap, err := proctree.Snapshot()
	require.NoError(t, err)
	entry, ok := snap[pid]
	require.True(t, ok, "the pid must be present in the snapshot to fabricate its orphan parentage")
	entry.PPID = 1
	snap[pid] = entry
	return snap
}

// TestDeadPaneProcesses_OrphanedRootIsAmbiguousWhenTheNamedServerCannotBeProven
// is the #8032 reproduction: a live pid behind an unreaped dead-pane row whose
// parent reads as init is this session's own pane root whenever the server
// that would have reaped it is dead — it is never a determinate reuse. Both
// the markerless arm and the marked-root proof must fail closed to the
// ambiguous refusal, naming the session, the pid and the operator's way out.
func TestDeadPaneProcesses_OrphanedRootIsAmbiguousWhenTheNamedServerCannotBeProven(t *testing.T) {
	const session = "af_dead_pane_orphan"
	testguard.IsolateTmux(t)
	ownHome, err := afHomeDir()
	require.NoError(t, err)

	t.Run("an unmarked orphan behind a dead server", func(t *testing.T) {
		deadPID := killedIsolatedServerPID(t)
		stranger := startStranger(t, nil)
		snap := orphanSnapshot(t, stranger.PID)
		row := paneRow{pid: stranger.PID, dead: true, reaped: false,
			server: ServerIdentity{PID: deadPID, SessionID: "$0"}}
		procs, asLive, perr := deadPaneProcesses(snap, session, row,
			deadPaneStubProver(0, "", "", "", errDeadPaneServerSilent))
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a dead server orphans its still-running root to init — the reuse verdict cannot be determinate")
		require.Contains(t, perr.Error(), "tmux session "+session,
			"the refusal must name the session it refuses on")
		require.Contains(t, perr.Error(), strconv.Itoa(stranger.PID),
			"the refusal must name the suspect pid")
		require.Contains(t, perr.Error(), "stop it, then re-run `af sessions kill`",
			"the refusal must name the operator's way out")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a marked orphan behind a dead server", func(t *testing.T) {
		// The marked-arm shape (Codex on #8040): the pid carries this
		// session's full launch identity, but the parent mismatch precedes
		// any liveness check — the same orphaned-root read must fail closed
		// here too, not return the determinate foreign verdict.
		deadPID := killedIsolatedServerPID(t)
		stranger := startStranger(t, markedLaunchEnv(session, "gen-own", ownHome))
		snap := orphanSnapshot(t, stranger.PID)
		row := deadPaneRowFor(t, stranger.PID, deadPID, "$0", "3.2", "gen-own")
		procs, asLive, perr := deadPaneProcesses(snap, session, row,
			deadPaneStubProver(0, "", "", "", errDeadPaneServerSilent))
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"the marked arm's parent-mismatch verdict must also require the corroborated live server")
		require.Contains(t, perr.Error(), "tmux session "+session,
			"the refusal must name the session it refuses on")
		require.Contains(t, perr.Error(), strconv.Itoa(stranger.PID),
			"the refusal must name the suspect pid")
		require.Contains(t, perr.Error(), "stop it, then re-run `af sessions kill`",
			"the refusal must name the operator's way out")
		require.False(t, asLive)
		require.Empty(t, procs)
	})
}

// TestDeadPaneProcesses_OrphanedRootIsAForeignVerdictUnderACorroboratedServer
// is the kept speed-up on the marked arm: the same orphaned parentage reads
// determinate-foreign ONLY once the named server is proven the same live
// instance — under it, a root it does not parent can never have been this
// pane's held root.
func TestDeadPaneProcesses_OrphanedRootIsAForeignVerdictUnderACorroboratedServer(t *testing.T) {
	const session = "af_dead_pane_orphan_live"
	testguard.IsolateTmux(t)
	ownHome, err := afHomeDir()
	require.NoError(t, err)

	prove, serverPID, sessionID, _ := isolatedDeadPaneServer(t, "af_own_orphan_live", "gen-own")
	stranger := startStranger(t, markedLaunchEnv(session, "gen-own", ownHome))
	snap := orphanSnapshot(t, stranger.PID)
	row := deadPaneRowFor(t, stranger.PID, serverPID, sessionID, "3.2", "gen-own")
	procs, asLive, perr := deadPaneProcesses(snap, session, row, prove)
	require.NoError(t, perr,
		"under a corroborated live server a root it does not parent is a determinate foreign verdict")
	require.False(t, asLive)
	require.Empty(t, procs)
}

// TestDeadPaneServerProver pins the lazy prover's contract: one probe read
// per capture no matter how many rows name the server, a merge only onto a
// fully matching identity, and unproven — never a guessed identity — on any
// failure.
func TestDeadPaneServerProver(t *testing.T) {
	reads := 0
	answer := func(time.Duration) (int, string, string, string, error) {
		reads++
		return 4242, "$7", "gen-x", "/tmp/sock", nil
	}
	prove := deadPaneServerProver(answer, func() time.Duration { return tmuxCommandTimeout })

	row := paneRow{server: ServerIdentity{PID: 4242, SessionID: "$7"}, generation: "gen-x"}
	got := prove(row)
	require.Equal(t, 4242, got.PID, "a matching merge keeps the row's server pid")
	require.Equal(t, "/tmp/sock", got.Socket, "a matching merge lands the socket the resolve needs")
	got = prove(row)
	got = prove(paneRow{server: ServerIdentity{PID: 4242, SessionID: "$7"}, generation: "other-gen"})
	require.Equal(t, 1, reads,
		"the resolve is memoized per server pid — one bounded read per capture, not per row")

	// A probe answer that names different fields than the row claims never
	// merges — the row keeps its socket-less identity and the resolve
	// cannot prove it.
	mismatch := deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return 4242, "$9", "gen-x", "/tmp/sock", nil // a different session id answers
		},
		func() time.Duration { return tmuxCommandTimeout })
	got = mismatch(row)
	require.Empty(t, got.Socket,
		"a session-id mismatch never merges the socket onto the row's claimed server")

	mismatch = deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return 4242, "$7", "gen-OTHER", "/tmp/sock", nil // a different generation answers
		},
		func() time.Duration { return tmuxCommandTimeout })
	got = mismatch(row)
	require.Empty(t, got.Socket,
		"a generation mismatch never merges the socket onto the row's claimed server")

	mismatch = deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return 5555, "$7", "gen-x", "/tmp/sock", nil // a different server pid answers
		},
		func() time.Duration { return tmuxCommandTimeout })
	got = mismatch(row)
	require.Empty(t, got.Socket,
		"a pid mismatch never merges the socket onto the row's claimed server")

	// A row that carries no generation skips the generation check — a
	// pre-generation session can still be corroborated by pid and id.
	noGen := deadPaneServerProver(answer, func() time.Duration { return tmuxCommandTimeout })
	got = noGen(paneRow{server: ServerIdentity{PID: 4242, SessionID: "$7"}})
	require.Equal(t, "/tmp/sock", got.Socket,
		"a generation-less row corroborates on pid and session id alone")

	// A failed read leaves the row's identity unresolvable — never wrong.
	silent := deadPaneServerProver(
		func(time.Duration) (int, string, string, string, error) {
			return 0, "", "", "", errDeadPaneServerSilent
		},
		func() time.Duration { return tmuxCommandTimeout })
	got = silent(row)
	require.Empty(t, got.Socket,
		"a probe the server cannot answer never completes the identity")
}

// TestParseDeadPaneServerProbeReply pins the reply grammar: pid, session id
// and generation lead because only the trailing socket path may hold spaces.
func TestParseDeadPaneServerProbeReply(t *testing.T) {
	pid, sid, gen, sock, err := parseDeadPaneServerProbeReply("4242 $7 gen-x /tmp/af.sock\n")
	require.NoError(t, err)
	require.Equal(t, 4242, pid)
	require.Equal(t, "$7", sid)
	require.Equal(t, "gen-x", gen)
	require.Equal(t, "/tmp/af.sock", sock)

	// An absent generation answers as a doubled space — the socket still
	// lands whole.
	pid, sid, gen, sock, err = parseDeadPaneServerProbeReply("4242 $7  /tmp/af.sock\n")
	require.NoError(t, err)
	require.Equal(t, 4242, pid)
	require.Equal(t, "$7", sid)
	require.Empty(t, gen)
	require.Equal(t, "/tmp/af.sock", sock)

	// A socket path may itself contain spaces — the last field takes all of
	// it.
	_, _, _, sock, err = parseDeadPaneServerProbeReply("4242 $7 gen-x /tmp/a b/af.sock\n")
	require.NoError(t, err)
	require.Equal(t, "/tmp/a b/af.sock", sock)

	// tmux's session-less fallback (a vanished session still exits 0 with
	// the server-global fields answered and the session fields empty)
	// parses but can never merge — the empty session id fails the match.
	pid, sid, _, _, err = parseDeadPaneServerProbeReply("4242   /tmp/af.sock\n")
	require.NoError(t, err)
	require.Equal(t, 4242, pid)
	require.Empty(t, sid)

	for _, reply := range []string{"4242\n", "garbage $7 gen /tmp/sock\n", "4242 $7\n", "\n"} {
		_, _, _, _, err = parseDeadPaneServerProbeReply(reply)
		require.Error(t, err, "a malformed reply must fail closed: %q", reply)
	}
}

// TestCaptureSessionProcessTrees_DeadPaneVerdictPaysTheProbeOnce pins the
// #8032 cost rule at the capture level: a dead-pane row whose verdict needs
// the server proof issues exactly one bounded probe read, inside the
// listing's own deadline — and because the resolve fails closed here, the
// verdict is the ambiguous refusal rather than the empty capture.
func TestCaptureSessionProcessTrees_DeadPaneVerdictPaysTheProbeOnce(t *testing.T) {
	stranger := startStranger(t, nil)
	var reads []time.Duration
	oldRead := deadPaneServerProbeForWithin
	deadPaneServerProbeForWithin = func(_ cmd.Executor, _, _ string, budget time.Duration) (int, string, string, string, error) {
		reads = append(reads, budget)
		return 0, "", "", "", errDeadPaneServerSilent
	}
	t.Cleanup(func() { deadPaneServerProbeForWithin = oldRead })

	// A dead-pane row naming a server the stranger's real parent is not —
	// pid 1 is present in the snapshot (init) so the instance check reaches
	// the proof — the not-a-child verdict needs it, so the capture pays
	// the one probe. The unanswered probe leaves the server unproven, so
	// the verdict fails closed to the ambiguous refusal.
	row := fmt.Sprintf("%d|1||%d:0:/dev/pts/0|1|/dev/pts/0|1|1|$7|3.2|gen-x",
		stranger.PID, stranger.PID)
	ex := cmd_test.MockCmdExec{
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			line := strings.Join(c.Args[1:], " ")
			if strings.HasPrefix(line, "list-panes") {
				return []byte(row + "\n"), nil
			}
			return nil, fmt.Errorf("unexpected tmux command %q", line)
		},
		RunFunc: func(c *exec.Cmd) error {
			return fmt.Errorf("unexpected tmux run %q", strings.Join(c.Args, " "))
		},
	}
	_, err := captureSessionProcessTrees(ex, "af_s", "", false)
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous,
		"an unproven named server fails the not-a-child verdict closed, through the full capture path")
	require.Len(t, reads, 1,
		"the dead-pane verdict pays the corroborated probe exactly once per capture")
	require.Less(t, reads[0], tmuxCommandTimeout,
		"the read is bounded by what the listing's deadline had LEFT")
	require.Greater(t, reads[0], 8*time.Second,
		"and that remainder is the listing's own deadline, not a re-minted one")
}

// TestCloseAndWaitForPaneExit_NonServerChildIsAReuseUnderACorroboratedServer
// is the end-to-end kept speed-up (#8010 under #8032's gate): the dead-pane
// row names a REAL isolated tmux server, the mock answers the corroborated
// probe with that server's own identity, and the verdict's resolve runs the
// real per-socket binding proof — so a live pid that is not its child stays
// the determinate reuse, the teardown proceeds, and the occupant is never
// captured or signalled.
func TestCloseAndWaitForPaneExit_NonServerChildIsAReuseUnderACorroboratedServer(t *testing.T) {
	testguard.IsolateTmux(t)
	shrinkReapWaits(t)
	_, serverPID, sessionID, socketPath := isolatedDeadPaneServer(t, "af_own_e2e", "gen-own")
	stranger := startStranger(t, nil)

	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-corroborated", ""), "sh", NewMockPtyFactory(t),
		deadPaneMock(deadPaneExpandIdentity(
			strconv.Itoa(stranger.PID), "", freshPane(),
			"", "", "", "3.2",
			strconv.Itoa(serverPID), sessionID, socketPath, "gen-own"), &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.NoError(t, err,
		"under a corroborated live server a pid that is not its child is a determinate reuse, not a refusal")
	require.Equal(t, PaneStateKnown, state)
	require.True(t, killed,
		"the session teardown must still run — a corroborated reuse is not ambiguous")
	require.True(t, proctree.AliveSame(stranger),
		"the reused pid's occupant is never captured or signalled")
}

// TestCloseAndWaitForPaneExit_NonServerChildIsAmbiguousUnderAnUnprovenServer
// is the end-to-end fail-closed half (#8032): the row names a server pid and
// the probe answers, but the named pid is init and the socket is bound to
// nothing — the resolve cannot prove the instance, so the same not-a-child
// read refuses the teardown instead of reading a reuse.
func TestCloseAndWaitForPaneExit_NonServerChildIsAmbiguousUnderAnUnprovenServer(t *testing.T) {
	shrinkReapWaits(t)
	stranger := startStranger(t, nil)

	killed := false
	s := newTmuxSession(toTmuxName("dead-pane-unproven", ""), "sh", NewMockPtyFactory(t),
		deadPaneMock(deadPaneExpandIdentity(
			strconv.Itoa(stranger.PID), "", freshPane(),
			"", "", "", "3.2",
			"1", "$0", "/nonexistent-dead.sock", "gen-own"), &killed))

	state, err := s.CloseAndWaitForPaneExit()
	require.Error(t, err,
		"a named server the resolve cannot prove fails the reuse verdict closed, through the full teardown")
	require.ErrorIs(t, err, errDeadPaneOwnershipAmbiguous)
	require.Equal(t, PaneStateUnknown, state)
	require.False(t, killed,
		"kill-session must not run while the dead pane's ownership is undecided — the row is the retry's evidence")
	require.True(t, proctree.AliveSame(stranger),
		"the ambiguous occupant must not be signalled")
}

// TestDeadPaneProcesses_NamedServerMustBeTheInstanceTheSnapshotRecorded pins
// the instance tie Codex's first P1 on #8040 needs — a live, tmux-commed
// process AT the pid the row names is not corroboration unless it is the
// same instance the snapshot recorded when the row was produced: pid,
// session id and generation corroborate the server's ANSWER, while
// snap[row.server.PID].StartID == the resolve's StartID corroborates the
// INSTANCE — the field a pid reissued to a new server cannot reproduce.
// Every case below fails closed here and reads a determinate reuse under
// #8040's rejected "present and tmux-commed" check.
func TestDeadPaneProcesses_NamedServerMustBeTheInstanceTheSnapshotRecorded(t *testing.T) {
	const session = "af_dead_pane_instance"
	testguard.IsolateTmux(t)
	// Hold the shared isolated server up for every subtest. Each subtest's
	// cleanup kills its own session, and tmux exits when its last session
	// goes, so the next subtest's new-session could reach a server that is
	// shutting down and fail with a bare exit 1 (#4217, two sightings on
	// different subtests).
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", "af_keepalive", "sleep", "3600").CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session af_keepalive on the isolated server: %v: %s", err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", ExactTarget("af_keepalive")).Run() })

	t.Run("a StartID the snapshot did not record", func(t *testing.T) {
		// The generation-less hole a reissued server pid attacks: a row
		// naming pid + $N alone corroborates only while the process at
		// that pid is the instance the snapshot recorded — the resolve's
		// StartID must equal the snapshot's own record. Here the live
		// server is otherwise corroborated end to end (probe merge,
		// socket binding, liveness) and ONLY the snapshot's record
		// disagrees — a newer instance holding the pid than the one the
		// row's capture saw.
		prove, serverPID, sessionID, _ := isolatedDeadPaneServer(t, "af_own_startid", "gen-x")
		stranger := startStranger(t, nil)
		snap := orphanSnapshot(t, stranger.PID)
		entry, ok := snap[serverPID]
		require.True(t, ok, "the isolated server must be in the snapshot")
		require.NotZero(t, entry.StartID)
		entry.StartID++
		snap[serverPID] = entry
		row := deadPaneRowFor(t, stranger.PID, serverPID, sessionID, "3.2", "")
		procs, asLive, perr := deadPaneProcesses(snap, session, row, prove)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a generation-less row corroborated on pid + $N still requires the snapshot's instance — the resolve's StartID must match what the capture recorded at that pid")
		require.Contains(t, perr.Error(), "tmux session "+session,
			"the refusal must name the session it refuses on")
		require.Contains(t, perr.Error(), strconv.Itoa(stranger.PID),
			"the refusal must name the suspect pid")
		require.Contains(t, perr.Error(), "stop it, then re-run `af sessions kill`",
			"the refusal must name the operator's way out")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a live tmux process that is not the proven instance", func(t *testing.T) {
		// A second, unrelated tmux server holds the pid the row names: it
		// is present in the snapshot and tmux-commed — everything #8040's
		// rejected check asked — but the probe's own answer cannot produce
		// the session id the row claims, so the claimed server is never
		// the proven instance.
		prove, serverPID, _, _ := isolatedDeadPaneServer(t, "af_other_live", "gen-x")
		stranger := startStranger(t, nil)
		snap := orphanSnapshot(t, stranger.PID)
		row := deadPaneRowFor(t, stranger.PID, serverPID, "$other-sid", "3.2", "gen-x")
		procs, asLive, perr := deadPaneProcesses(snap, session, row, prove)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a live tmux process at the named pid is not corroboration when the probe cannot pair it with the row's claims — 'present and tmux-commed' would read a reuse here")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a StartID flip through the resolve's own lookup", func(t *testing.T) {
		// The recycled-pid shape staged through the resolve's own lookup
		// seam: everything about the named server is real and provable,
		// but the StartID the proof stamps is not the instance the
		// snapshot recorded at that pid.
		prove, serverPID, sessionID, _ := isolatedDeadPaneServer(t, "af_own_flip", "gen-x")
		stranger := startStranger(t, nil)
		snap := orphanSnapshot(t, stranger.PID)
		recorded, ok := snap[serverPID]
		require.True(t, ok, "the isolated server must be in the snapshot")
		require.NotZero(t, recorded.StartID)
		oldLookup := serverProcLookup
		serverProcLookup = func(pid int) (proctree.Process, error) {
			p, err := oldLookup(pid)
			if err == nil && pid == serverPID {
				p.StartID = recorded.StartID + 1
			}
			return p, err
		}
		t.Cleanup(func() { serverProcLookup = oldLookup })
		row := deadPaneRowFor(t, stranger.PID, serverPID, sessionID, "3.2", "gen-x")
		procs, asLive, perr := deadPaneProcesses(snap, session, row, prove)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a resolve that stamps a StartID the snapshot did not record at that pid is not the instance that produced the row")
		require.False(t, asLive)
		require.Empty(t, procs)
	})

	t.Run("a server pid absent from the snapshot pays no probe", func(t *testing.T) {
		// The laziness the instance tie buys back: a row naming a pid the
		// snapshot does not even show cannot be corroborated, so the
		// verdict refuses WITHOUT paying the probe read at all.
		calls := 0
		prove := func(paneRow) ServerIdentity { calls++; return ServerIdentity{} }
		stranger := startStranger(t, nil)
		snap := orphanSnapshot(t, stranger.PID)
		row := deadPaneRowFor(t, stranger.PID, 424242, "$0", "3.2", "gen-x")
		procs, asLive, perr := deadPaneProcesses(snap, session, row, prove)
		require.ErrorIs(t, perr, errDeadPaneOwnershipAmbiguous,
			"a pid the snapshot does not show cannot be the live instance — the verdict refuses")
		require.Zero(t, calls,
			"a snapshot that cannot show the instance pays no probe read")
		require.False(t, asLive)
		require.Empty(t, procs)
	})
}
