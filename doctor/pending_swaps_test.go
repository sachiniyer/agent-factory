package doctor

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// pendingSwapInventory returns a sessionInventory seam answering exactly the
// rows the test staged — the check reads the daemon's global list, never disk.
func pendingSwapInventory(rows []session.InstanceData) func() ([]session.InstanceData, error) {
	return func() ([]session.InstanceData, error) { return rows, nil }
}

func runPendingSwapCheck(inventory func() ([]session.InstanceData, error)) *Report {
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: inventory}}
	checkPendingAccountSwaps(ctx, report, daemon.HealthStatus{})
	return report
}

// TestCheckPendingAccountSwapsFailsClosedWhenDaemonIsSilent pins the fail-closed
// contract a durable record demands (#8022, #3466). A pending swap's only clock
// lives in the daemon's global inventory, but the swap record itself is durable
// — it survives a stopped daemon — so a daemon that is not answering is
// BLINDNESS, not a clean bill: the sweep must name the cause, mark the run
// incomplete so the summary and exit code distinguish it from a finished sweep,
// and never dial the inventory seam (so a home with nothing to check still
// never dials). The daemon-stopped posture is specifically the one where
// checkDaemonHealth emits only a Pass ("not running; starts on demand"), so
// "the daemon checks named the outage" does not hold here.
func TestCheckPendingAccountSwapsFailsClosedWhenDaemonIsSilent(t *testing.T) {
	called := false
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: func() ([]session.InstanceData, error) {
		called = true
		return nil, errors.New("must never be called")
	}}}
	checkPendingAccountSwaps(ctx, report, daemon.HealthStatus{PingErr: errors.New("no daemon")})

	require.False(t, called, "a silent daemon must not dial the inventory seam")

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status, "a silent daemon is blindness, never a pass")
	require.Contains(t, rows[0].Detail, "daemon is not answering")
	require.Contains(t, rows[0].Detail, "no daemon",
		"the row must name the ping error so the cause is visible")
	require.Contains(t, rows[0].Remediation, "af daemon install",
		"the remedy must name a registered command that makes the check runnable")
	require.NotContains(t, rows[0].Remediation, "af daemon start",
		"`af daemon start` is not a registered subcommand")
	require.False(t, rows[0].Problem,
		"incomplete is unknown, not an actionable unhealthy condition")
	require.Contains(t, report.Incomplete, "pending account swap",
		"the run must be marked incomplete so it is not read as a clean sweep")
}

// TestCheckPendingAccountSwapsTimeoutIsAdvisoryNotIncomplete pins the #2040
// contract on this check: a dial timeout is Undetermined — the daemon may be
// alive but busy with a saturated accept backlog — so checkDaemonHealth emits
// only an advisory WARN (Problem false), and this check must NOT mark the run
// incomplete over it. Marking incomplete would drive a spurious nonzero exit
// (doctorExitCode keys on len(Incomplete) > 0) and tell the user to start a
// daemon that may already be running. The inventory seam stays unread, so the
// hook-hosts property holds; the timeout is already named by the daemon row.
func TestCheckPendingAccountSwapsTimeoutIsAdvisoryNotIncomplete(t *testing.T) {
	called := false
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: func() ([]session.InstanceData, error) {
		called = true
		return nil, errors.New("must never be called")
	}}}
	timeoutErr := &net.OpError{Op: "dial", Net: "unix", Err: os.ErrDeadlineExceeded}
	require.True(t, os.IsTimeout(timeoutErr) || errors.Is(timeoutErr, os.ErrDeadlineExceeded),
		"precondition: the error shape net.DialTimeout returns on a deadline expiry")
	checkPendingAccountSwaps(ctx, report, daemon.HealthStatus{PingErr: timeoutErr})

	require.False(t, called, "a timing-out daemon must not dial the inventory seam")
	require.Empty(t, findCheckRows(report, "pending account swap"),
		"a dial timeout is already named by the daemon row; this check adds nothing")
	require.NotContains(t, report.Incomplete, "pending account swap",
		"a timeout is advisory (#2040) and must not drive the exit code")
}

// TestCheckPendingAccountSwapsStaleRowNamesTheEscapes is the #8022 SURFACED
// property: an orphaned swap — an unconfirmed verdict nothing retries — that
// outlived the re-verification window is reported with the session, its age,
// and every exit the operator can take: the committed swap's own retry, the
// --delivered attestation, the abandon a stranded MANUAL swap admits (#8145),
// and kill.
func TestCheckPendingAccountSwapsStaleRowNamesTheEscapes(t *testing.T) {
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{{
		Title:    "stuck swap",
		Liveness: session.LiveReady,
		Account:  "personal",
		PendingAccountSwap: &session.AccountSwapData{
			Manual:                   true,
			From:                     "work",
			To:                       "personal",
			ReplacementPanesStarted:  true,
			MissionDeliveryStatus:    session.PromptCouldNotConfirm,
			MissionDeliveryAttemptAt: time.Now().Add(-pendingSwapStaleThreshold - time.Minute),
		},
		UpdatedAt: time.Now().Add(-time.Hour),
	}}))

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, `"stuck swap"`)
	require.Contains(t, rows[0].Detail, "manual account swap")
	require.Contains(t, rows[0].Detail, `"personal"`)
	require.Contains(t, rows[0].Remediation, "retry-limit --delivered",
		"the attestation exit must be named")
	require.Contains(t, rows[0].Remediation, "sessions kill",
		"the remove-the-row exit must be named")
	require.Contains(t, rows[0].Remediation, "handoff --account personal",
		"a committed target's own retry is the first remedy offered")
	require.Contains(t, rows[0].Remediation, "abandon",
		"a stranded manual swap names the handoff-to-elsewhere exit (#8145)")
}

// TestCheckPendingAccountSwapsGoneRuntimeAnnotatesTheRow is the #8022
// converge-safely mirror in the surface: a pending swap on a recorded-dead
// runtime is the same warning with the runtime state spelled out, so the
// operator reads "stuck AND gone" in one row rather than correlating two.
func TestCheckPendingAccountSwapsGoneRuntimeAnnotatesTheRow(t *testing.T) {
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{{
		Title:    "gone swap",
		Liveness: session.LiveLost,
		PendingAccountSwap: &session.AccountSwapData{
			To:                       "work",
			MissionDeliveryAttemptAt: time.Now().Add(-pendingSwapStaleThreshold - time.Minute),
		},
		UpdatedAt: time.Now().Add(-time.Hour),
	}}))

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Detail, "runtime is recorded gone")
}

// TestCheckPendingAccountSwapsSkipsRowsThatAreNotStuck pins the no-regression
// half: a pending swap inside its own delivery contract — fresh, timestamped,
// or operator-killed — raises nothing.
func TestCheckPendingAccountSwapsSkipsRowsThatAreNotStuck(t *testing.T) {
	now := time.Now()
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{
		{ // fresh: inside the re-verification window
			Title:    "fresh swap",
			Liveness: session.LiveReady,
			PendingAccountSwap: &session.AccountSwapData{
				To:                       "work",
				MissionDeliveryAttemptAt: now.Add(-time.Minute),
			},
			UpdatedAt: now.Add(-time.Minute),
		},
		{ // no durable clock at all — age is unprovable, stay silent
			Title:              "undated swap",
			Liveness:           session.LiveReady,
			PendingAccountSwap: &session.AccountSwapData{To: "work"},
		},
		{ // user-killed rows are exits already taken, not stuck deliveries
			Title:      "killed swap",
			Liveness:   session.LiveDead,
			UserKilled: true,
			PendingAccountSwap: &session.AccountSwapData{
				To:                       "work",
				MissionDeliveryAttemptAt: now.Add(-time.Hour),
			},
			UpdatedAt: now.Add(-time.Hour),
		},
		{ // parked at the incoming account's wall: the scheduler's own owner —
			// however old, mid-flight is not stuck (#8022 N6)
			Title:    "wall-parked swap",
			Liveness: session.LiveLimitReached,
			PendingAccountSwap: &session.AccountSwapData{
				To:                       "work",
				MissionDeliveryAttemptAt: now.Add(-24 * time.Hour),
			},
			UpdatedAt: now.Add(-24 * time.Hour),
		},
		{ // a live committed manual swap with a retriable verdict: the scheduler
			// re-admits it, so however stale the row looks it is owned
			Title:    "owned manual swap",
			Liveness: session.LiveRunning,
			PendingAccountSwap: &session.AccountSwapData{
				Manual:                   true,
				To:                       "work",
				MissionDeliveryAttemptAt: now.Add(-24 * time.Hour),
			},
			UpdatedAt: now.Add(-24 * time.Hour),
		},
		{ // startup-unknown gating: the scheduler refuses it too, but an
			// unproved row is a boot question, not a stuck swap
			Title:               "unknown swap",
			Liveness:            session.LiveReady,
			StartupStateUnknown: true,
			PendingAccountSwap: &session.AccountSwapData{
				Manual:                   true,
				To:                       "work",
				ReplacementPanesStarted:  true,
				MissionDeliveryStatus:    session.PromptCouldNotConfirm,
				MissionDeliveryAttemptAt: now.Add(-24 * time.Hour),
			},
			UpdatedAt: now.Add(-24 * time.Hour),
		},
		{ // no pending swap at all
			Title:    "plain session",
			Liveness: session.LiveReady,
		},
	}))

	require.Empty(t, findCheckRows(report, "pending account swap"))
}

// TestCheckPendingAccountSwapsUsesTheEarlierClock pins the lower-bound rule:
// the reported age is the EARLIER of the send attempt and the row's last
// write, so a recently-touched row under an old attempt still reports the
// attempt's age — never a smaller number the record cannot prove.
func TestCheckPendingAccountSwapsUsesTheEarlierClock(t *testing.T) {
	oldAttempt := time.Now().Add(-2 * time.Hour)
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{{
		Title:    "touched swap",
		Liveness: session.LiveReady,
		PendingAccountSwap: &session.AccountSwapData{
			To:                       "work",
			MissionDeliveryAttemptAt: oldAttempt,
		},
		UpdatedAt: time.Now().Add(-time.Minute), // row wrote recently; attempt is older
	}}))

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Detail, "2h",
		"the age must reflect the older send attempt, not the recent row write")
}

// TestCheckPendingAccountSwapsAutomaticKind distinguishes the automatic swap
// wording, and a missing To omits the committed-retry remedy it cannot name.
// The verdict is unconfirmed so the scheduler has already declined the row —
// that is what makes a limit-parked swap warnable.
func TestCheckPendingAccountSwapsAutomaticKind(t *testing.T) {
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{{
		Title:    "auto swap",
		Liveness: session.LiveLimitReached,
		PendingAccountSwap: &session.AccountSwapData{
			ReplacementPanesStarted:  true,
			MissionDeliveryStatus:    session.PromptCouldNotConfirm,
			MissionDeliveryAttemptAt: time.Now().Add(-pendingSwapStaleThreshold - time.Minute),
		},
		UpdatedAt: time.Now().Add(-time.Hour),
	}}))

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Detail, "automatic account swap")
	require.NotContains(t, rows[0].Remediation, "handoff --account",
		"no committed target means no handoff retry can be suggested")
}

// TestCheckPendingAccountSwapsRemediesScopeToTheRowsProject pins the #8022
// review finding: the inventory spans every project the daemon holds, so a
// remedy that names only a title would act on a same-titled session in the
// caller's own project — every generated command carries --repo.
func TestCheckPendingAccountSwapsRemediesScopeToTheRowsProject(t *testing.T) {
	report := runPendingSwapCheck(pendingSwapInventory([]session.InstanceData{{
		Title:               "stuck swap",
		Liveness:            session.LiveLost,
		Account:             "work",
		AccountAutoSelected: true,
		Worktree:            session.GitWorktreeData{RepoPath: "/srv/projects/other"},
		PendingAccountSwap: &session.AccountSwapData{
			To:                       "work",
			ReplacementPanesStarted:  true,
			MissionDeliveryStatus:    session.PromptCouldNotConfirm,
			MissionDeliveryAttemptAt: time.Now().Add(-pendingSwapStaleThreshold - time.Minute),
		},
		UpdatedAt: time.Now().Add(-time.Hour),
	}}))

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Remediation, "--repo /srv/projects/other",
		"every remedy must target the reported session's project, not the caller's cwd")
	for _, verb := range []string{"retry-limit", "restore", "sessions kill"} {
		require.Contains(t, rows[0].Remediation, verb)
	}
	// The scoped form places --repo before the -- positional terminator.
	require.Regexp(t, `retry-limit --delivered --repo \S+ -- `, rows[0].Remediation)
}

// TestCheckPendingAccountSwapsBlindInventoryIsAWarning mirrors every other
// inventory consumer: an unreadable session list is a warning plus an
// incomplete mark, never a silent pass.
func TestCheckPendingAccountSwapsBlindInventoryIsAWarning(t *testing.T) {
	report := runPendingSwapCheck(func() ([]session.InstanceData, error) {
		return nil, errors.New("daemon unreachable")
	})

	rows := findCheckRows(report, "pending account swap")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, "daemon unreachable")
}
