package doctor

import (
	"fmt"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// These tests pin the fix for the live-session escaped arm's per-process
// misclassification when a same-named session exists on two tmux sockets and
// one copy vanishes between the union listing and its pane capture.
//
// The locus is doctor/checks_processes.go's checkOrphanedProcesses. Since #6339
// the union listing covers every socket generation the daemon has used, and the
// live arm's per-socket capture loop keeps sessionLive=true as long as any
// socket's copy captures successfully. When another socket's copy returned
// tmux.ErrSessionVanishedBeforeCapture while a same-named copy stayed live, the
// arm emitted an escaped-process row ("left alone while the session is alive")
// for every survivor of the vanished copy — without consulting the survivor's
// own TMUX env, which names the socket whose copy conclusively died. The finding
// was factually wrong: the run's own vanish sentinel on the env-stamped socket
// proved the session dead there, the same evidence on which the dead arm, absent
// the live name elsewhere, would have classified the survivor as a killable
// orphan.
//
// The fix consults the process's own TMUX env via the same sessionDeathProof
// the dead arm uses, and routes the verdict:
//
//   - deathProven (the env-stamped server is verifiably gone, or alive but its
//     socket lists no session): the survivor is a verified orphan; emit
//     orphaned-process with the kill fix (the same row the dead arm emits).
//
//   - deathLiveElsewhere on a socket whose per-socket capture returned the
//     vanishing sentinel this run: the proof's "live" answer came from the
//     stale pre-vanish listing; leave the process for the next run rather than
//     assert either way on a racing world (mirrors the dead arm's existing
//     ErrSessionVanishedBeforeCapture handling).
//
// A process whose env is not found, names no socket, or yields no conclusive
// result keeps today's conservative escaped row.

// cantFindSessionExitError builds a genuine *exec.ExitError whose Stderr is
// tmux's exact "can't find session: <name>" absence diagnostic — the shape
// missingTmuxSession (and thus tmuxProvedSessionAbsent) recognizes as positively
// confirmed absence, so captureSessionProcessTrees wraps the returned error with
// tmux.ErrSessionVanishedBeforeCapture. Built by running a shell snippet because
// an *exec.ExitError's Stderr can only be populated by the os/exec runner.
// Mirrors session/tmux/idempotent_close_test.go's cantFindSessionExitError so the
// doctor test stays self-contained.
func cantFindSessionExitError(t *testing.T, name string) error {
	t.Helper()
	_, err := exec.Command("sh", "-c",
		`printf "can't find session: %s\n" "$1" >&2; exit 1`, "sh", name).Output()
	require.Error(t, err, "shell exit must produce an *exec.ExitError")
	return err
}

// stageTwoSocketsWithSameName stages the multi-socket same-name shape #6339
// pins: two real tmux servers on distinct sockets, each hosting a same-named
// AF session whose markers point at this home. Both copies of the same-named
// session stay live until the caller kills one. The returned serverA/serverB
// pids are needed to stamp the victim's own TMUX env so the per-process death
// proof can corroborate identity (the env's server-pid must match a live tmux
// process in the snapshot).
func stageTwoSocketsWithSameName(t *testing.T, home, name string) (sockA, sockB string, serverAPID, serverBPID int) {
	t.Helper()
	sockA = testguard.SocketPath(t, "a")
	out, err := exec.Command("tmux", "-S", sockA, "new-session", "-d", "-s", name,
		"-e", tmux.EnvMarkerSession+"="+name, "-e", tmux.EnvMarkerHome+"="+home,
		"sleep", "300").CombinedOutput()
	require.NoError(t, err, "tmux new-session on server A: %s", out)
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sockA, "kill-server").Run() })

	sockB = testguard.SocketPath(t, "b")
	out, err = exec.Command("tmux", "-S", sockB, "new-session", "-d", "-s", name,
		"-e", tmux.EnvMarkerSession+"="+name, "-e", tmux.EnvMarkerHome+"="+home,
		"sleep", "300").CombinedOutput()
	require.NoError(t, err, "tmux new-session on server B: %s", out)
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sockB, "kill-server").Run() })

	// exit-empty off on sockB so killing only the session leaves the server
	// alive — the realistic shape of a copy that closed mid-run while the
	// same-named one stayed alive on the recorded socket. Without this, tmux's
	// default exit-empty retires server B with its last session, and the
	// per-process proof goes via stampedServerDead rather than the live-
	// server-but-no-session shape (A) the fix's kill branch tests for.
	out, err = exec.Command("tmux", "-S", sockB, "set", "-s", "exit-empty", "off").CombinedOutput()
	require.NoError(t, err, "tmux -S %s set -s exit-empty off: %s", sockB, out)

	serverAPID = tmuxServerPID(t, sockA)
	serverBPID = tmuxServerPID(t, sockB)
	return sockA, sockB, serverAPID, serverBPID
}

// TestLiveSession_VanishedCopyOnOwnSocket_ProvesPerProcessDeath_Kills pins the
// fix's deathProven branch: when a same-named session lives on sockA (the
// recorded socket) while its copy on the prior socket sockB has died, the union
// listing keeps the name "live" on sockA. A marked process whose own TMUX env
// stamps the vanished socket is the survivor of a dead session, not an escapee
// of the live copy — its env proves its session is dead on the env-stamped
// server (shape A: the server is alive and answering its own socket, but the
// session is absent), and the fix routes it through the dead-session orphan
// classification with the kill fix.
//
// Before the fix, the live-session arm emitted an escaped-process finding
// (report-only) and `af doctor --fix` left the survivor alive — even though the
// very same evidence, consulted through the dead-arm classifier, would have
// armed the kill.
func TestLiveSession_VanishedCopyOnOwnSocket_ProvesPerProcessDeath_Kills(t *testing.T) {
	testguard.IsolateTmux(t)
	home := testguard.SocketTempDir(t)
	const name = "af_doctor-vanish-kill"

	sockA, sockB, _, serverBPID := stageTwoSocketsWithSameName(t, home, name)

	// The daemon record names sockA (recorded) with sockB (prior) — the shape
	// of #6339's prior-socket lineage, so union listing covers both sockets.
	writeServerStateJSON(t, home, fmt.Sprintf(
		`{"mode":"dedicated","socket":%q,"unit":"agent-factory-tmux-server","at":%q,"prior_sockets":[%q]}`,
		sockA, time.Now().Format(time.RFC3339), sockB))

	// Kill the session on the prior socket BEFORE the doctor run begins. The
	// union listing runs inside the run, so socketProbe(sockB) sees the
	// post-kill state (no session on sockB) and the union listing lists the
	// name only on sockA — which is exactly what keeps the live arm engaged
	// on this name.
	out, err := exec.Command("tmux", "-S", sockB, "kill-session", "-t", "="+name+":").CombinedOutput()
	require.NoError(t, err, "tmux kill-session on server B: %s", out)

	// A process carrying the session marker, a matching AF_HOME and own
	// AGENT_FACTORY_HOME, and the TMUX env tmux itself stamps on every pane
	// process — naming server B (whose copy is now gone).
	victim := spawnWithEnv(t, "sh", nil, map[string]string{
		tmux.EnvMarkerSession: name,
		tmux.EnvMarkerHome:    home,
		"AGENT_FACTORY_HOME":  home,
		"TMUX":                fmt.Sprintf("%s,%d,0", sockB, serverBPID),
	})

	opts := testOptionsWithHome(t, home, true, victim.PID, serverBPID) // Fix: true
	report, err := Run(opts)
	require.NoError(t, err)

	// The fix routes the victim through the dead-session orphan classifier:
	// one actionable orphaned-process finding names it as the survivor of a
	// dead session and arms the kill (under --fix). Before the fix there was
	// only an advisory escaped-process row and the victim survived.
	findings := findByCheck(report, "orphaned-process")
	require.Len(t, findings, 1,
		"a survivor of the vanished prior-socket copy must reach the dead-session "+
			"classification, not the escaped-process row: %v", findings)
	require.NotEmpty(t, findings[0].FixAction,
		"a per-process-corroborated orphan must arm the kill: %s", findings[0].Detail)
	require.True(t, findings[0].Fixed, "fix outcome: %v", findings[0].FixErr)
	require.Contains(t, findings[0].Detail, name,
		"the finding must name the dead session: %s", findings[0].Detail)
	require.Eventually(t, func() bool { return !alive(victim) }, 5*time.Second, 25*time.Millisecond,
		"`af doctor --fix` must kill a survivor of a vanished same-named copy whose own "+
			"TMUX env corroborates the session's death on the env-stamped server")

	// The factually-wrong escaped-process finding the old arm produced must
	// not appear. A genuine escapee — a marked process genuinely outside the
	// live pane tree of a session it actually belonged to — would still
	// reach this row; TestLiveSession_EnvStampsLiveSocket_StillReportsEscaped
	// below pins that there is no regression on the genuine-escape path.
	require.Empty(t, findByCheck(report, "escaped-process"),
		"a survivor of a conclusively-vanished copy must not be reported as having "+
			"escaped the pane tree of a LIVE session — the run's own per-socket "+
			"vanishing sentinel on the env-stamped socket refutes that claim")
}

// TestLiveSession_RacingVanishedCopyOnSameName_LeavesUnclassified pins the
// fix's stale-answer branch: when the union listing captured the name on both
// sockets (pre-vanish) and one socket's per-pane capture returned the vanish
// sentinel during the same run, while a same-named copy stayed live on the
// other socket — the racing shape from the bug report's Evidence #1 — the
// per-process death proof returns deathLiveElsewhere from the memoized pre-
// vanish listing, but the run's own per-socket sentinel contradicts it. The
// fix mirrors the dead arm's existing ErrSessionVanishedBeforeCapture
// handling: leave the process for the next run rather than assert either way
// on a racing world.
//
// Before the fix, the live arm emitted an escaped-process finding — asserting
// the survivor was "left alone while the session is alive" — directly
// contradicting the run's own per-socket vanishing sentinel on the env-stamped
// socket. No wrong kill fired (the escaped arm is report-only), but the
// misclassification persisted for the lifetime of the surviving same-named
// session, on this run and every subsequent one, never reaching the dead-arm
// classification the per-process evidence warrants.
func TestLiveSession_RacingVanishedCopyOnSameName_LeavesUnclassified(t *testing.T) {
	testguard.IsolateTmux(t)
	home := testguard.SocketTempDir(t)
	const name = "af_doctor-vanish-mixed"

	sockA, sockB, _, serverBPID := stageTwoSocketsWithSameName(t, home, name)

	// The daemon record names sockA and carries sockB as a prior so union
	// listing covers both sockets.
	writeServerStateJSON(t, home, fmt.Sprintf(
		`{"mode":"dedicated","socket":%q,"unit":"agent-factory-tmux-server","at":%q,"prior_sockets":[%q]}`,
		sockA, time.Now().Format(time.RFC3339), sockB))

	victim := spawnWithEnv(t, "sh", nil, map[string]string{
		tmux.EnvMarkerSession: name,
		tmux.EnvMarkerHome:    home,
		"AGENT_FACTORY_HOME":  home,
		"TMUX":                fmt.Sprintf("%s,%d,0", sockB, serverBPID),
	})

	// Stage the race the union rule cannot stop: the union listing memo
	// (taken now, while both sockets host the session) lists the name on
	// both sockets, but the per-socket pane capture on sockB returns the
	// vanish sentinel — i.e., the session on sockB exits between the listing
	// and the pane capture. The MockCmdExec delegates every other call to the
	// real executor (sockA's listing and pane capture run against the real
	// live session, the sockB listing is also taken against the real still-
	// live session), and intercepts ONLY sockB's list-panes call to return
	// tmux's exact absence diagnostic — the shape missingTmuxSession
	// recognizes, so captureSessionProcessTrees wraps it with
	// ErrSessionVanishedBeforeCapture.
	realExec := cmd.MakeExecutor()
	opts := testOptionsWithHome(t, home, true, victim.PID, serverBPID) // Fix: true
	opts.Exec = cmd_test.MockCmdExec{
		RunFunc: realExec.Run,
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			args := c.Args
			// `tmux -S <sockB> list-panes -s -t =<name>: -F <fmt>` — the
			// pane capture for the session on sockB. Return tmux's
			// "can't find session: <name>" diagnostic with exit 1; the
			// session is still real and live, but the question is whether
			// the doctor run interprets this race correctly.
			if len(args) > 3 && args[1] == "-S" && args[2] == sockB && args[3] == "list-panes" {
				return nil, cantFindSessionExitError(t, name)
			}
			return realExec.Output(c)
		},
	}

	report, err := Run(opts)
	require.NoError(t, err)

	// The fix leaves the victim unclassified for the next run — no rows at
	// all, no kill. The proof said the session is "live" on sockB, but the
	// per-socket capture on sockB returned the vanishing sentinel this run:
	// the live answer is stale, and the racing-world handling for the dead
	// arm's ErrSessionVanishedBeforeCapture case applies.
	require.Empty(t, findByCheck(report, "escaped-process"),
		"a survivor of a conclusively-vanished copy must NOT be reported as having "+
			"escaped the pane tree of a LIVE session — the run's own vanish sentinel on "+
			"the env-stamped socket refutes the 'live' assertion")
	require.Empty(t, findByCheck(report, "orphaned-process"),
		"a stale 'live elsewhere' answer contradicted by the run's own per-socket "+
			"vanishing sentinel must not arm a kill — leave it for the next run")
	require.True(t, alive(victim),
		"a stale racing state must not kill while the run's own evidence disagrees")

	// No blindness row: the vanishing sentinel on sockB is authoritative, not
	// a failed read, and sockA captured cleanly. The fix's per-process
	// routing does not produce a blindness row either.
	require.Empty(t, findBlindnessRows(report, name),
		"a vanishing sentinel plus a clean capture on the other socket is not blindness")
}

// TestLiveSession_EnvStampsLiveSocket_StillReportsEscaped pins the no-regression
// direction of the fix: a process outside the live pane tree whose own TMUX env
// names a socket whose copy is still live (the env-named socket was captured
// successfully during the per-socket capture loop) is genuinely outside its
// live session's pane tree, and the escaped-process finding must still fire.
//
// The fix only routes to the dead-session classification when the per-process
// death proof corroborates death (deathProven) or the env-stamped socket's
// "live" answer is contradicted by the run (deathLiveElsewhere on a vanished
// socket). A process that genuinely escaped a live session keeps today's row.
func TestLiveSession_EnvStampsLiveSocket_StillReportsEscaped(t *testing.T) {
	testguard.IsolateTmux(t)
	home := testguard.SocketTempDir(t)
	const name = "af_doctor-still-escape"

	sockA, _, serverAPID, _ := stageTwoSocketsWithSameName(t, home, name)

	// The daemon record names sockA only, so the union listing lists the
	// name only there; sockB (which also hosts the same-named session) is
	// left out of the lineage on purpose. This keeps the fixture focused:
	// the union listing has the name on sockA, the per-socket capture of
	// sockA succeeds, and the victim's env names the captured socket —
	// exactly the path where the escaped row is correct.
	writeServerStateJSON(t, home, fmt.Sprintf(
		`{"mode":"dedicated","socket":%q,"unit":"agent-factory-tmux-server","at":%q}`,
		sockA, time.Now().Format(time.RFC3339)))

	// A process carrying this session's marker and a matching home whose own
	// TMUX env names the live socket's server. It is NOT in sockA's pane
	// tree (it is a separately spawned process), so the escaped arm fires.
	escapee := spawnWithEnv(t, "sh", nil, map[string]string{
		tmux.EnvMarkerSession: name,
		tmux.EnvMarkerHome:    home,
		"AGENT_FACTORY_HOME":  home,
		"TMUX":                fmt.Sprintf("%s,%d,0", sockA, serverAPID),
	})

	opts := testOptionsWithHome(t, home, true, escapee.PID, serverAPID) // Fix: true
	report, err := Run(opts)
	require.NoError(t, err)

	// The escaped-process row must still fire — the env-stamped socket's
	// copy is verifiably live, the per-socket capture succeeded there, and
	// the process is genuinely outside its pane tree. Without this row the
	// fix would have over-suppressed escalation to the dead-session
	// classification and regressed the escaped arm's core behavior.
	escapes := findByCheck(report, "escaped-process")
	require.Len(t, escapes, 1,
		"a marked process whose own TMUX env stamps a verifiably-live socket whose "+
			"pane tree it is outside must still be reported as escaped: %v", escapes)
	require.Empty(t, escapes[0].FixAction, "the escaped arm is report-only even under --fix")
	require.Contains(t, escapes[0].Detail, "escaped the pane tree",
		"the finding must describe the escape: %s", escapes[0].Detail)

	// The fix must NOT route through the dead-session classifier for a
	// process whose env corroborates live-elsewhere on a non-vanished socket.
	require.Empty(t, findByCheck(report, "orphaned-process"),
		"a process of a verifiably-live session whose tree it is outside must not be "+
			"reported as orphaned")
	require.True(t, alive(escapee),
		"the escaped arm must not kill a genuine escapee, even under --fix")
}

// TestLiveSession_NoEnvOnEscapee_KeepsTodayEscapedRow pins the "processes whose
// env names a socket with no conclusive result keep today's conservative
// escaped row" requirement from the bug report. A marked process carrying no
// usable TMUX env cannot be routed through the per-process death proof at all
// — there is no env-stamped server to corroborate against. The fix must not
// shape or suppress today's escaped-process row for such a process, even when
// a same-named copy vanished on another socket in this run.
func TestLiveSession_NoEnvOnEscapee_KeepsTodayEscapedRow(t *testing.T) {
	testguard.IsolateTmux(t)
	home := testguard.SocketTempDir(t)
	const name = "af_doctor-no-env-escape"

	sockA, sockB, _, _ := stageTwoSocketsWithSameName(t, home, name)

	// Daemon record pins the listing to sockA with sockB as a prior — the
	// same multi-socket lineage the bug's race shape relies on. The union
	// listing will list the name on both sockets.
	writeServerStateJSON(t, home, fmt.Sprintf(
		`{"mode":"dedicated","socket":%q,"unit":"agent-factory-tmux-server","at":%q,"prior_sockets":[%q]}`,
		sockA, time.Now().Format(time.RFC3339), sockB))

	// A marked process carrying the session marker and matching home but NO
	// TMUX env — the shape most escapee fixtures in this suite spawn (the
	// inherited-marker tests in escaped_blindness_test.go use this exact
	// shape). It is genuinely outside sockA's pane tree and reports as an
	// escapee today; the fix must not change that.
	escapee := spawnWithEnv(t, "sh", nil, map[string]string{
		tmux.EnvMarkerSession: name,
		tmux.EnvMarkerHome:    home,
		"AGENT_FACTORY_HOME":  home,
	})

	// Intercept sockB's per-socket list-panes so the per-socket capture of
	// the same-named copy on sockB returns the vanishing sentinel during the
	// run, even though the union listing — taken before the per-socket
	// capture — still sees the session there. The race shape from
	// TestLiveSession_RacingVanishedCopyOnSameName_LeavesUnclassified, but
	// here the marked process has no env to route to the unclassified
	// branch.
	realExec := cmd.MakeExecutor()
	opts := testOptionsWithHome(t, home, true, escapee.PID) // Fix: true
	opts.Exec = cmd_test.MockCmdExec{
		RunFunc: realExec.Run,
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			args := c.Args
			if len(args) > 3 && args[1] == "-S" && args[2] == sockB && args[3] == "list-panes" {
				return nil, cantFindSessionExitError(t, name)
			}
			return realExec.Output(c)
		},
	}

	report, err := Run(opts)
	require.NoError(t, err)

	// Without an env-stamped socket, the fix's per-process routing does NOT
	// fire, and the process keeps today's conservative escaped-process row.
	// (The escaped arm remains report-only here; the bug's misclassification
	// requires the victim's env to name the vanished socket so the
	// dead-session classifier can corroborate death.)
	escapes := findByCheck(report, "escaped-process")
	require.Len(t, escapes, 1,
		"a marked process with no TMUX env keeps today's conservative escaped row: %v", escapes)
	require.Empty(t, findByCheck(report, "orphaned-process"),
		"a no-env process must not be routed through the dead-session classifier")
	require.True(t, alive(escapee), "the escaped arm must not kill, even under --fix")
}

// TestLiveSession_VanishedCopyOnOwnSocket_MarkersDoNotMatch_StillNonOwning pins
// the fix's interaction with the ownership classifier. The per-process env
// consultation runs AFTER the ownership classifier, so a process carrying a
// foreign AF_HOME must still land on the non-owning row — never the
// dead-session kill, even if its env corroborates death on the vanished
// socket. The fix's routing is for this-install escapees only.
func TestLiveSession_VanishedCopyOnOwnSocket_MarkersDoNotMatch_StillNonOwning(t *testing.T) {
	testguard.IsolateTmux(t)
	home := testguard.SocketTempDir(t)
	foreignHome := t.TempDir()
	const name = "af_doctor-foreign-vanished"

	sockA, sockB, _, serverBPID := stageTwoSocketsWithSameName(t, home, name)

	writeServerStateJSON(t, home, fmt.Sprintf(
		`{"mode":"dedicated","socket":%q,"unit":"agent-factory-tmux-server","at":%q,"prior_sockets":[%q]}`,
		sockA, time.Now().Format(time.RFC3339), sockB))

	out, err := exec.Command("tmux", "-S", sockB, "kill-session", "-t", "="+name+":").CombinedOutput()
	require.NoError(t, err, "tmux kill-session on server B: %s", out)

	// A victim carrying a foreign-home marker (so it is not ours), but with
	// the env-stamped socket proving death on the vanished copy. The fix
	// must not arm a kill: ownership is checked BEFORE env-corroborated
	// routing, and a foreign process must land on the non-owning row.
	victim := spawnWithEnv(t, "sh", nil, map[string]string{
		tmux.EnvMarkerSession: name,
		tmux.EnvMarkerHome:    foreignHome,
		"TMUX":                fmt.Sprintf("%s,%d,0", sockB, serverBPID),
	})

	opts := testOptionsWithHome(t, home, true, victim.PID, serverBPID) // Fix: true
	report, err := Run(opts)
	require.NoError(t, err)

	// The foreign-home classifier ran BEFORE the per-process death-proof
	// routing, so the victim lands on the non-owning row (foreign-home
	// key), not the dead-session orphan classifier. No kill, no escaped row.
	require.Empty(t, findByCheck(report, "orphaned-process"),
		"a foreign-home process must not be routed through the dead-session "+
			"classifier even when its env corroborates death")
	require.Empty(t, findByCheck(report, "escaped-process"),
		"a foreign-home process must not be reported as an escapee of our live session")
	foreign := findByCheck(report, "foreign-home-process")
	require.Len(t, foreign, 1,
		"a foreign-home process whose env corroborates death still lands on the "+
			"non-owning row, BEFORE the per-process death-proof routing: %v", foreign)
	require.Empty(t, foreign[0].FixAction, "the escaped arm is report-only for non-owning findings")
	require.True(t, alive(victim), "`af doctor --fix` must not kill another install's process")
}
