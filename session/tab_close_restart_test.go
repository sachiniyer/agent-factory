package session

import (
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Tests for the cross-restart off-box tab close fix. The headless sandbox
// agent-server never persists tab/roster/cleanup state, so a restart (crash,
// OOM, or the upgrade SIGKILL) erases the in-memory teardown handle while the
// workspace's tmux server and the surviving session live on. The durable
// RemoteTabCleanupData record now carries the sandbox tmux session name so a
// restarted sandbox can still kill the survivor by name — "no record of the id"
// no longer false-confirms "gone".

// --- daemon-side tests (HTTP fake, no tmux) ---

// TestStageRemoteCloseLockedCarriesTmuxName verifies the daemon-side staging
// path populates TmuxName from tab.sandboxTmux at close-commit time, so the
// durable record carries the name across the daemon's own restart too.
func TestStageRemoteCloseLockedCarriesTmuxName(t *testing.T) {
	_, inst := newLifecycleSandbox(t)
	tab, err := inst.AddProcessTabWithID("shell-id", "serve", "")
	require.NoError(t, err)
	require.NotEmpty(t, tab.sandboxTmux, "the sandbox reported a tmux session name")

	// Stage the close the way CloseTabByIDWithCommit does: in the same critical
	// section that removes the row.
	inst.mu.Lock()
	idx, ok := inst.tabIndexByIDLocked(tab.ID)
	require.True(t, ok)
	removed := inst.removeTabLocked(idx)
	rh := inst.stageRemoteCloseLocked(removed)
	inst.mu.Unlock()

	require.NotNil(t, rh)
	assert.Equal(t, tab.ID, rh.TabID)
	assert.Equal(t, tab.gen, rh.Gen)
	assert.Equal(t, tab.sandboxTmux, rh.TmuxName, "the staged record carries the sandbox tmux session name")

	// The persisted projection carries the name too.
	data := inst.ToInstanceData()
	require.Len(t, data.PendingRemoteTabClose, 1)
	assert.Equal(t, tab.sandboxTmux, data.PendingRemoteTabClose[0].TmuxName)
}

// TestRetryPendingRemoteCloseSendsTmuxName verifies the daemon's retry sends
// the sandbox tmux session name in the close RPC, so a restarted sandbox can
// kill the surviving session by name. After the sandbox answers ErrTabGone
// (which now means "I killed it by name" or "it was already gone"), the daemon
// retires the durable record.
func TestRetryPendingRemoteCloseSendsTmuxName(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)
	tab, err := inst.AddProcessTabWithID("", "serve", "")
	require.NoError(t, err)

	// Stage an unconfirmed close: the sandbox is down, so the close fails and
	// the record stays.
	sb.mu.Lock()
	sb.closeDown = true
	sb.mu.Unlock()
	require.Error(t, inst.CloseTabByID(tab.ID))
	pending := inst.PendingRemoteTabClose()
	require.Len(t, pending, 1)
	require.Equal(t, tab.sandboxTmux, pending[0].TmuxName)

	// Simulate an agent-server restart: the sandbox's in-memory roster is gone.
	sb.restart()
	sb.mu.Lock()
	sb.closeDown = false
	sb.mu.Unlock()

	// The daemon retries. The restarted sandbox has no record of the id; with
	// the fix, the close RPC carries the tmux name so the sandbox can kill the
	// survivor. The fake sandbox returns tab_gone (as a real restarted sandbox
	// would after spending the name), and the daemon retires the record.
	inst.ReconcileOffBoxTabs()
	assert.Empty(t, inst.PendingRemoteTabClose(), "the durable record is retired after the sandbox confirms")

	reqs := sb.closeRequests()
	// Two close RPCs: the initial close (which failed because the sandbox was
	// down) and the retry after the restart. The retry is the one that carries
	// the tmux name to the restarted sandbox.
	require.Len(t, reqs, 2, "the initial close and the retry each issued an RPC")
	retry := reqs[1]
	assert.Equal(t, tab.sandboxTmux, retry.TmuxName, "the retry RPC carries the sandbox tmux session name")
}

// TestRetryPendingRemoteClose_GenlessRecordWithTmuxNameIssuesRPC verifies that
// a gen-less record (Gen == "") absent from the roster is no longer
// false-confirmed by bare roster absence. Before the fix, such a record was
// retired without any RPC at all; now the TmuxName forces an RPC so only the
// sandbox's answer (not the daemon's stale roster read) can retire it.
func TestRetryPendingRemoteClose_GenlessRecordWithTmuxNameIssuesRPC(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)

	// A gen-less record with a tmux name, absent from the sandbox roster.
	inst.mu.Lock()
	inst.pendingRemoteClose = []RemoteTabCleanupData{{TabID: "genless", TmuxName: "srv__genless"}}
	inst.mu.Unlock()

	inst.ReconcileOffBoxTabs()
	reqs := sb.closeRequests()
	require.Len(t, reqs, 1, "a gen-less record with a TmuxName must still issue an RPC")
	assert.Equal(t, "genless", reqs[0].ID)
	assert.Equal(t, "srv__genless", reqs[0].TmuxName)
	assert.Empty(t, inst.PendingRemoteTabClose(), "retired on the sandbox's tab_gone answer")
}

// TestRetryPendingRemoteClose_GenlessRecordWithoutTmuxNameStillRetiresOnAbsence
// verifies the backward-compatible path: a gen-less record with NO tmux name
// (a row written before this fix) still retires on bare roster absence, the way
// it always has. The TmuxName opt-in only adds the RPC, it never blocks
// retirement for records that predate the field.
func TestRetryPendingRemoteClose_GenlessRecordWithoutTmuxNameStillRetiresOnAbsence(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)
	inst.mu.Lock()
	inst.pendingRemoteClose = []RemoteTabCleanupData{{TabID: "legacy"}}
	inst.mu.Unlock()
	inst.ReconcileOffBoxTabs()
	assert.Empty(t, inst.PendingRemoteTabClose(), "a legacy gen-less record still retires on absence")
	assert.Empty(t, sb.closeRequests(), "no RPC is issued for a record with no gen and no tmux name")
}

// TestRetryPendingRemoteClose_KeepsRetryingWhenKillFails verifies the daemon
// does NOT retire the durable record when the sandbox returns a non-ErrTabGone
// error (the tmux kill failed). The record stays for the next sweep — the same
// discipline settleRetainedTeardown enforces for the in-memory handle.
func TestRetryPendingRemoteClose_KeepsRetryingWhenKillFails(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)
	tab, err := inst.AddProcessTabWithID("", "serve", "")
	require.NoError(t, err)

	// Stage an unconfirmed close with a tmux name.
	sb.mu.Lock()
	sb.closeDown = true
	sb.mu.Unlock()
	require.Error(t, inst.CloseTabByID(tab.ID))
	require.Len(t, inst.PendingRemoteTabClose(), 1)

	// Simulate a restart + a sandbox whose kill fails (returns internal error
	// instead of tab_gone). This is the case where the tmux session cannot be
	// killed — the daemon must keep the record and retry.
	sb.restart()
	sb.mu.Lock()
	sb.closeDown = false
	if sb.stuck == nil {
		sb.stuck = map[string]bool{}
	}
	sb.stuck[tab.ID] = true
	sb.mu.Unlock()

	inst.ReconcileOffBoxTabs()
	require.Len(t, inst.PendingRemoteTabClose(), 1, "the record stays when the sandbox cannot confirm the kill")
	assert.Equal(t, tab.sandboxTmux, inst.PendingRemoteTabClose()[0].TmuxName)
}

// --- sandbox-side tests (real tmux) ---

// tmuxSessionExists reports whether a tmux session name is live on the test's
// own private tmux server (set up by liveTmuxServer).
func tmuxSessionExists(t *testing.T, name string) bool {
	t.Helper()
	err := exec.Command("tmux", "has-session", "-t", name).Run()
	return err == nil
}

// keeperTmuxSession is an unrelated session that holds each test's private tmux
// server up. No test below passes it to the code under test.
const keeperTmuxSession = "restart_test_keeper"

// liveTmuxServer points the test at its own private tmux server and holds one
// unrelated session on it for the test's whole lifetime, so the server is up
// whenever the code under test talks to it.
//
// That is what these tests mean. "Session already gone" means the server is up
// and the named session is absent, not "no server at all": with no server the
// product cannot tell a missing session from an unreachable server. If the
// socket-owner sweep sees a tmux process it cannot attribute, as CI runners can,
// it rightly answers "still unconfirmed" and not ErrTabGone. A private,
// sessionless socket failed that way on PR #8663's first CI run.
//
// The tests used to share the package's server (testguard.SandboxTmux) and most
// of them killed its only session, so tmux exited and the next test's
// new-session could reach a server already shutting down (#8661). The private
// socket from testguard.IsolateTmux removes that, and its t.Cleanup kills that
// private server, and only it, whether the test passes or fails.
//
// The precondition is checked, not assumed. The keeper must answer has-session
// before the test body runs, and again in a cleanup that runs before the
// server is killed. So a fixture change that loses the live server, or a close
// that kills a session it was not named for, fails with a message naming it.
//
// Not usable with t.Parallel (IsolateTmux uses t.Setenv).
func liveTmuxServer(t *testing.T) {
	t.Helper()
	testguard.IsolateTmux(t)
	out, err := exec.Command("tmux", "new-session", "-d", "-s", keeperTmuxSession, "sleep", "300").CombinedOutput()
	require.NoError(t, err, "create keeper tmux session: %s", out)
	require.True(t, tmuxSessionExists(t, keeperTmuxSession), "fixture: the private tmux server is up before the test")
	// Registered after IsolateTmux's, so it runs first (LIFO), while the
	// private server is still up.
	t.Cleanup(func() {
		assert.True(t, tmuxSessionExists(t, keeperTmuxSession),
			"the unrelated keeper session survived the test, so the server stayed up and was never torn down")
	})
}

// createTmuxSession creates a detached tmux session that sleeps, so it stays
// alive until explicitly killed, on a live tmux server private to the test
// (see liveTmuxServer).
func createTmuxSession(t *testing.T, name string) {
	t.Helper()
	liveTmuxServer(t)
	out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "sleep", "300").CombinedOutput()
	require.NoError(t, err, "create tmux session %q: %s", name, out)
}

// TestCloseTabByIDWithTmuxName_KillsSurvivingSession verifies the sandbox's
// close path kills a surviving tmux session by name when the tab is not in the
// roster — the exact state a restart leaves. This is the core of the fix: the
// fresh instance has no in-memory handle and no roster row, but the tmux name
// from the wire lets it kill the survivor anyway.
func TestCloseTabByIDWithTmuxName_KillsSurvivingSession(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	const sessionName = "af_restart_test__survivor"
	createTmuxSession(t, sessionName)
	require.True(t, tmuxSessionExists(t, sessionName), "the survivor is alive before the close")

	// A lightweight instance with no tabs — the exact state a restarted
	// headless agent-server's NewInstance leaves (no roster restore).
	// closeTabByID only needs i.Tabs/i.mu/i.Title.
	inst := &Instance{Title: "restart-test"}

	// The tab is not on the roster (restart). The close carries the tmux name.
	err := inst.CloseTabByIDWithTmuxName("unknown-tab-id", "gen-1", sessionName)
	require.ErrorIs(t, err, ErrTabGone, "the close returns ErrTabGone after spending the name")
	assert.False(t, tmuxSessionExists(t, sessionName), "the surviving tmux session was killed by name")
}

// TestCloseTabByIDWithTmuxName_SessionAlreadyGone verifies that killing an
// already-absent session succeeds (tmux Close is idempotent, #967). A stale
// name is safe — it does not manufacture an error that would keep the daemon
// retrying forever.
func TestCloseTabByIDWithTmuxName_SessionAlreadyGone(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	// The server is up and only this session is absent. A server-less socket
	// would make this "unreachable", not "gone" (see liveTmuxServer).
	liveTmuxServer(t)

	inst := &Instance{Title: "restart-test"}

	// No tmux session was ever created for this name.
	err := inst.CloseTabByIDWithTmuxName("gone-tab", "gen-1", "af_restart_test__already_gone")
	require.ErrorIs(t, err, ErrTabGone, "an absent session is gone, not an error")
}

// TestCloseTabByIDWithTmuxName_NoTmuxNameUsesExistingPath verifies that without
// a tmux name, the close path behaves exactly as before: a tab not on the roster
// returns ErrTabGone without attempting any kill.
func TestCloseTabByIDWithTmuxName_NoTmuxNameUsesExistingPath(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	const sessionName = "af_restart_test__untouched"
	createTmuxSession(t, sessionName)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", sessionName).Run() })

	inst := &Instance{Title: "restart-test"}

	// No tmux name: the existing path applies. The session is NOT killed.
	err := inst.CloseTabByIDWithTmuxName("unknown-tab", "gen-1", "")
	require.ErrorIs(t, err, ErrTabGone)
	assert.True(t, tmuxSessionExists(t, sessionName), "without a name the session is untouched")
}

// TestCloseTabByIDWithTmuxName_UnconditionalGenlessKill verifies the tmux name
// is spent even when gen is empty (an unconditional close retried against a
// restarted sandbox). This covers the gen-less record path.
func TestCloseTabByIDWithTmuxName_UnconditionalGenlessKill(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	const sessionName = "af_restart_test__genless"
	createTmuxSession(t, sessionName)

	inst := &Instance{Title: "restart-test"}

	err := inst.CloseTabByIDWithTmuxName("genless-tab", "", sessionName)
	require.ErrorIs(t, err, ErrTabGone)
	assert.False(t, tmuxSessionExists(t, sessionName), "the session was killed by name even without a gen")
}

// TestCloseTabByIDWithTmuxName_SparesReusedName verifies the name-based kill is
// fenced against tmux name reuse: when a current roster tab owns the named
// session, a retried close for a DIFFERENT (already-closed) tab id does not
// terminate it. This is the no-restart lost-response case — the sandbox closed
// the original tab and retired its handle, the daemon (response lost) is
// retrying, and a newer tab reused the freed name. Without the fence the retried
// close would kill the newer tab's session.
func TestCloseTabByIDWithTmuxName_SparesReusedName(t *testing.T) {
	const sessionName = "af_restart_test__reused"
	createTmuxSession(t, sessionName)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", sessionName).Run() })

	// A lightweight instance with a live tab whose tmux session reuses the
	// freed name — the exact state uniqueTabTmuxNameReserving permits once the
	// original's cleanup handle is retired (its close succeeded but the
	// response was lost). No NewInstance: closeTabByID only needs i.Tabs/i.mu.
	inst := &Instance{Title: "restart-test", Tabs: []*Tab{
		{ID: "newer-tab", Name: "shell", Kind: TabKindShell,
			tmux: tmux.NewTmuxSessionFromSanitizedName(sessionName, "bash")},
	}}

	// The daemon retries the old close, carrying the reused tmux name. The fence
	// sees a live roster tab owns it and spares the session.
	err := inst.CloseTabByIDWithTmuxName("old-tab-id", "old-gen", sessionName)
	require.ErrorIs(t, err, ErrTabGone, "the retried close reports the old tab gone")
	assert.True(t, tmuxSessionExists(t, sessionName), "the reused session is spared when a live tab owns the name")
}

// TestCloseTabByIDWithTmuxName_SparesInFlightSpawnClaim verifies the name-based
// kill is fenced against a spawn that has claimed the tmux name but not yet
// appended to the roster. AddShellTabWithID reserves tabSpawnClaims before
// spawning and appends the tab only after Start completes, so a session can be
// live without a roster row the scan would see. Without consulting
// tabSpawnClaims the retried close would terminate the in-flight spawn's
// session. The fence also reserves an otherwise-unowned name through the kill so
// a spawn cannot claim it between the scan and the kill; that reservation is
// released once the kill finishes.
func TestCloseTabByIDWithTmuxName_SparesInFlightSpawnClaim(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	const sessionName = "af_restart_test__inflight"
	createTmuxSession(t, sessionName)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", sessionName).Run() })

	// A lightweight instance with an in-flight spawn claim on the name — the
	// state AddShellTabWithID leaves between reserving the name and appending
	// the tab. No NewInstance: closeTabByID only needs i.Tabs/i.mu.
	inst := &Instance{Title: "restart-test"}
	inst.tabSpawnClaims = map[string]bool{sessionName: true}

	// The daemon retries the old close, carrying the claimed tmux name. The
	// fence sees the in-flight spawn claim and spares the session.
	err := inst.CloseTabByIDWithTmuxName("old-tab-id", "old-gen", sessionName)
	require.ErrorIs(t, err, ErrTabGone, "the retried close reports the old tab gone")
	assert.True(t, tmuxSessionExists(t, sessionName), "the in-flight spawn's session is spared")
	assert.True(t, inst.tabSpawnClaims[sessionName], "a pre-existing spawn claim is left in place")
}

// TestCloseTabByIDWithTmuxName_ReleasesNameReservationAfterKill verifies the
// reservation the fence takes on an unowned name is released once the kill
// finishes, so the name is free for a later spawn to reuse.
func TestCloseTabByIDWithTmuxName_ReleasesNameReservationAfterKill(t *testing.T) {
	prev := restoreTmuxSession
	restoreTmuxSession = tmux.NewTmuxSessionFromSanitizedName
	defer func() { restoreTmuxSession = prev }()

	const sessionName = "af_restart_test__reserved"
	createTmuxSession(t, sessionName)

	inst := &Instance{Title: "restart-test"}

	err := inst.CloseTabByIDWithTmuxName("unknown-tab-id", "gen-1", sessionName)
	require.ErrorIs(t, err, ErrTabGone, "the close returns ErrTabGone after spending the name")
	assert.False(t, tmuxSessionExists(t, sessionName), "the surviving tmux session was killed by name")
	assert.False(t, inst.tabSpawnClaims[sessionName], "the reservation is released once the kill finishes")
}

// TestCloseTabByIDWithTmuxName_TeardownInProgressIsRetryable verifies that a
// concurrent retry whose RPC dropped while the sandbox handler kept running the
// fallback kill does not false-confirm the tab gone. The earlier teardown's name
// reservation is tracked in tabTeardownReservations (alongside tabSpawnClaims, which
// blocks spawns); the retry sees the reservation and returns a retryable error
// instead of ErrTabGone, so the daemon keeps the durable record until the first
// kill's result is known. Without the distinction the retry would mistake the
// reservation for a spawn claim, answer ErrTabGone, and cause the daemon to retire
// the record while the first kill is still unconfirmed — orphaning the session if
// that kill subsequently fails.
func TestCloseTabByIDWithTmuxName_TeardownInProgressIsRetryable(t *testing.T) {
	const sessionName = "af_restart_test__inprogress"
	createTmuxSession(t, sessionName)
	t.Cleanup(func() { _ = exec.Command("tmux", "kill-session", "-t", sessionName).Run() })

	// A lightweight instance whose fallback teardown for sessionName is already
	// in progress — the state closeTabByID leaves between reserving the name
	// and releasing it after the kill. Both maps carry the name: tabSpawnClaims
	// blocks spawns, tabTeardownReservations marks it as a teardown reservation.
	inst := &Instance{Title: "restart-test"}
	inst.tabSpawnClaims = map[string]bool{sessionName: true}
	inst.tabTeardownReservations = map[string]bool{sessionName: true}

	// The daemon retries the close. The retry sees the teardown reservation and
	// returns a retryable error — NOT ErrTabGone — so the durable record stays.
	err := inst.CloseTabByIDWithTmuxName("old-tab-id", "old-gen", sessionName)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTabGone, "a teardown in progress is retryable, not 'gone'")
	assert.True(t, tmuxSessionExists(t, sessionName), "the session is not killed while a teardown is in progress")
}

// --- wire-shape tests ---

// TestAgentTabCloseReq_EncodesTmuxName verifies the wire request JSON includes
// the tmux_name field when set, so the sandbox receives it.
func TestAgentTabCloseReq_EncodesTmuxName(t *testing.T) {
	req := agentTabCloseReq{ID: "tab-1", Gen: "g1", TmuxName: "srv__shell"}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, "srv__shell", decoded["tmux_name"])
	assert.Equal(t, "tab-1", decoded["id"])
	assert.Equal(t, "g1", decoded["gen"])
}

// TestAgentTabCloseReq_OmitsEmptyTmuxName verifies the wire request omits the
// tmux_name field when empty, so the wire stays byte-identical for callers that
// predate the field (additive contract).
func TestAgentTabCloseReq_OmitsEmptyTmuxName(t *testing.T) {
	req := agentTabCloseReq{ID: "tab-1", Gen: "g1"}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	_, present := decoded["tmux_name"]
	assert.False(t, present, "tmux_name is omitted when empty")
}

// TestRemoteTabCleanupData_RestoredPreservesTmuxName verifies the restore path
// preserves the TmuxName field across a daemon restart.
func TestRemoteTabCleanupData_RestoredPreservesTmuxName(t *testing.T) {
	original := []RemoteTabCleanupData{
		{TabID: "tab-1", Gen: "g1", TmuxName: "srv__shell"},
		{TabID: "tab-2", Gen: "g2"}, // no TmuxName (legacy record)
	}
	restored := restoredRemoteClose(original)
	require.Len(t, restored, 2)
	assert.Equal(t, "srv__shell", restored[0].TmuxName)
	assert.Empty(t, restored[1].TmuxName)
}

// --- end-to-end test: daemon retries, sandbox kills by name ---

// TestRemoteTabCloseRestartKillsOrphan is the end-to-end restart scenario. A
// tab's close is unconfirmed, the sandbox restarts (loses its in-memory handle),
// and the daemon's retry carries the tmux name so the restarted sandbox kills
// the surviving session by name. The record is retired only after the kill.
//
// This uses a fake HTTP sandbox for the daemon side and verifies the wire
// request carries the name. The actual name-based kill is covered by the
// sandbox-side tests above.
func TestRemoteTabCloseRestartKillsOrphan(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)
	tab, err := inst.AddProcessTabWithID("", "serve", "")
	require.NoError(t, err)
	require.NotEmpty(t, tab.sandboxTmux)

	// The close is unconfirmed (sandbox is down).
	sb.mu.Lock()
	sb.closeDown = true
	sb.mu.Unlock()
	require.Error(t, inst.CloseTabByID(tab.ID))
	pending := inst.PendingRemoteTabClose()
	require.Len(t, pending, 1)
	assert.Equal(t, tab.sandboxTmux, pending[0].TmuxName, "the durable record carries the name")

	// Agent-server restart: the sandbox's in-memory roster is gone.
	sb.restart()
	sb.mu.Lock()
	sb.closeDown = false
	sb.mu.Unlock()

	// The daemon retries. The restarted sandbox has no record of the id; the
	// close RPC carries the tmux name. The fake sandbox answers tab_gone (as a
	// real restarted sandbox would after spending the name to kill the survivor).
	inst.ReconcileOffBoxTabs()

	reqs := sb.closeRequests()
	// Two close RPCs: the initial close (failed) and the retry after restart.
	require.Len(t, reqs, 2)
	retry := reqs[1]
	assert.Equal(t, tab.sandboxTmux, retry.TmuxName, "the retry RPC carries the tmux name")
	assert.Empty(t, inst.PendingRemoteTabClose(), "the durable record is retired after the sandbox confirms")
}
