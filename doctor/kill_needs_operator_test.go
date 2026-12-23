package doctor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

func runKillNeedsOperatorCheck(inventory func() ([]session.InstanceData, error), health daemon.HealthStatus) *Report {
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: inventory}}
	checkKillNeedsOperator(ctx, report, health)
	return report
}

// #8265: a marked row is surfaced with the record id, the archived path, the
// occupant the refusal observed, and the refusal text — everything the
// operator needs to resolve it, plus the one retry the door admits.
func TestCheckKillNeedsOperatorListsTheMarkedRow(t *testing.T) {
	report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
		return []session.InstanceData{{
			ID:         "rec-9f31",
			Title:      "stuck kill",
			UserKilled: true,
			Liveness:   session.LiveArchived,
			Worktree:   session.GitWorktreeData{RepoPath: "/srv/projects/repo"},
			KillNeedsOperator: &session.KillNeedsOperatorData{
				Kind:     session.KillNeedsOperatorIdentity,
				Path:     "/home/u/.agent-factory/archived/abc/stuck kill",
				Occupant: "refs/heads/agent/other",
				Refusal:  "refusing to remove /home/u/.agent-factory/archived/abc/stuck kill: git registers it with branch \"refs/heads/agent/other\"",
				At:       time.Now().Add(-time.Hour),
			},
		}}, nil
	}, daemon.HealthStatus{})

	rows := findCheckRows(report, "kill needs operator")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, `"stuck kill"`)
	require.Contains(t, rows[0].Detail, "rec-9f31", "the record id")
	require.Contains(t, rows[0].Detail, "archived/abc/stuck kill", "the archived path")
	require.Contains(t, rows[0].Detail, "refs/heads/agent/other", "the occupant")
	require.Contains(t, rows[0].Detail, "refusing to remove", "the refusal text")
	require.Contains(t, rows[0].Remediation, "sessions kill",
		"the explicit-kill retry is the door out")
	require.Contains(t, rows[0].Remediation, "--repo /srv/projects/repo",
		"the remedy must target the reported session's project, not the caller's cwd")
}

// The remedy names `af sessions kill --forget-record` (#8265): when the
// occupant should simply be left for hand cleanup, that flag drops af's
// record alone without touching the workspace — the check must point the
// operator at it, scoped to the row's own project.
func TestCheckKillNeedsOperatorRemedyNamesForgetRecord(t *testing.T) {
	report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
		return []session.InstanceData{{
			ID:         "rec-ab12",
			Title:      "stuck kill",
			UserKilled: true,
			Worktree:   session.GitWorktreeData{RepoPath: "/srv/projects/repo"},
			KillNeedsOperator: &session.KillNeedsOperatorData{
				Kind:    session.KillNeedsOperatorIdentity,
				Path:    "/home/u/.agent-factory/archived/abc/stuck kill",
				Refusal: "refusing to act on it",
				At:      time.Now(),
			},
		}}, nil
	}, daemon.HealthStatus{})

	rows := findCheckRows(report, "kill needs operator")
	require.Len(t, rows, 1)
	require.Contains(t, rows[0].Remediation, "kill --repo /srv/projects/repo --forget-record",
		"the remedy names the forget-record escape hatch, project-scoped")
	require.Contains(t, rows[0].Remediation, "stuck kill",
		"the remedy's command ends with the session title")
	require.Contains(t, rows[0].Remediation, "leave the workspace in place and drop only af's record",
		"the remedy explains the flag keeps the workspace and drops only the record")
}

// Unmarked rows raise nothing — the check only surfaces the marked fleet.
func TestCheckKillNeedsOperatorSkipsUnmarkedRows(t *testing.T) {
	report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
		return []session.InstanceData{
			{Title: "live", Liveness: session.LiveRunning},
			{Title: "killed, no mark", Liveness: session.LiveDead, UserKilled: true},
		}, nil
	}, daemon.HealthStatus{})

	require.Empty(t, findCheckRows(report, "kill needs operator"))
}

// The mark is durable — it survives the daemon — so a daemon that is
// definitely not answering means the marked rows could not be enumerated, not
// that none exist: warn, mark incomplete, never dial.
func TestCheckKillNeedsOperatorFailsClosedWhenDaemonIsSilent(t *testing.T) {
	called := false
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: func() ([]session.InstanceData, error) {
		called = true
		return nil, errors.New("must never be called")
	}}}
	checkKillNeedsOperator(ctx, report, daemon.HealthStatus{PingErr: errors.New("no daemon")})

	require.False(t, called, "a silent daemon must not dial the inventory seam")
	rows := findCheckRows(report, "kill needs operator")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, "daemon is not answering")
	require.Contains(t, report.Incomplete, "kill needs operator")
}

// A dial timeout is Undetermined — the daemon row already names it; the check
// stays silent and does not drive the exit code.
func TestCheckKillNeedsOperatorTimeoutIsAdvisory(t *testing.T) {
	called := false
	report := &Report{}
	ctx := &scanContext{opts: Options{sessionInventory: func() ([]session.InstanceData, error) {
		called = true
		return nil, errors.New("must never be called")
	}}}
	timeoutErr := &net.OpError{Op: "dial", Net: "unix", Err: os.ErrDeadlineExceeded}
	checkKillNeedsOperator(ctx, report, daemon.HealthStatus{PingErr: timeoutErr})

	require.False(t, called)
	require.Empty(t, findCheckRows(report, "kill needs operator"))
	require.NotContains(t, report.Incomplete, "kill needs operator")
}

// An unreadable inventory is a warning plus an incomplete mark, never a pass.
func TestCheckKillNeedsOperatorBlindInventoryIsAWarning(t *testing.T) {
	report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
		return nil, errors.New("daemon unreachable")
	}, daemon.HealthStatus{})

	rows := findCheckRows(report, "kill needs operator")
	require.Len(t, rows, 1)
	require.Equal(t, StatusWarn, rows[0].Status)
	require.Contains(t, rows[0].Detail, "daemon unreachable")
	require.Contains(t, report.Incomplete, "kill needs operator")
}

// A real install can carry more than a hundred marked rows (#8265). The check
// names the first few, then one summary row with the total and how to list the
// rest — never a row per session. It stays a non-problem warning: nothing here
// is fixable, so --fix forgets nothing.
func TestCheckKillNeedsOperatorSummarizesALargeFleet(t *testing.T) {
	const marked = 120
	var instances []session.InstanceData
	base := time.Now().Add(-48 * time.Hour)
	for i := range 6000 {
		inst := session.InstanceData{ID: fmt.Sprintf("rec-%d", i), Title: fmt.Sprintf("s-%04d", i), Liveness: session.LiveArchived}
		if i%50 == 0 {
			inst.UserKilled = true
			inst.Worktree = session.GitWorktreeData{RepoPath: "/srv/repo"}
			inst.KillNeedsOperator = &session.KillNeedsOperatorData{
				Kind: session.KillNeedsOperatorIdentity, Path: "/archived/" + inst.Title,
				Refusal: "refusing to remove it", At: base.Add(time.Duration(i) * time.Second),
			}
		}
		instances = append(instances, inst)
	}
	report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
		return instances, nil
	}, daemon.HealthStatus{})

	rows := findCheckRows(report, "kill needs operator")
	require.Len(t, rows, killNeedsOperatorShown+1, "the first few, then one summary row")
	for _, row := range rows {
		require.Equal(t, StatusWarn, row.Status)
		require.False(t, row.Problem, "a warning, never a failure")
	}
	require.Contains(t, rows[0].Detail, `"s-0000"`, "the oldest mark comes first")
	summary := rows[len(rows)-1]
	require.Contains(t, summary.Detail, fmt.Sprintf("%d sessions", marked))
	require.Contains(t, summary.Detail, fmt.Sprintf("%d more", marked-killNeedsOperatorShown))
	require.Contains(t, summary.Remediation, "af sessions list --all", "how to list the rest")
	require.Contains(t, summary.Remediation, "kill_needs_operator")
	require.Contains(t, summary.Remediation, "--forget-record")
	require.Contains(t, summary.Remediation, "deletes, moves and deregisters nothing",
		"says what the command does not touch")
	require.Empty(t, report.Findings, "no fixable finding, so --fix forgets nothing")
}

// An off-box row past the cap gets only the summary's remedy, and the forget
// path takes the operator's word that its sandbox is gone — so the summary must
// carry that condition whenever an unlisted row is off-box (#8707 review).
func TestCheckKillNeedsOperatorSummaryKeepsTheOffBoxCondition(t *testing.T) {
	mark := func(title, backend string, age time.Duration) session.InstanceData {
		return session.InstanceData{ID: "rec-" + title, Title: title, UserKilled: true, BackendType: backend,
			Worktree: session.GitWorktreeData{RepoPath: "/srv/repo"},
			KillNeedsOperator: &session.KillNeedsOperatorData{
				Kind: session.KillNeedsOperatorHandle, Refusal: "refusing", At: time.Now().Add(-age)}}
	}
	run := func(lastBackend string) CheckResult {
		var instances []session.InstanceData
		for i := range killNeedsOperatorShown {
			instances = append(instances, mark(fmt.Sprintf("local-%d", i), "", time.Duration(10-i)*time.Hour))
		}
		instances = append(instances, mark("unlisted", lastBackend, time.Minute))
		report := runKillNeedsOperatorCheck(func() ([]session.InstanceData, error) {
			return instances, nil
		}, daemon.HealthStatus{})
		rows := findCheckRows(report, "kill needs operator")
		require.Len(t, rows, killNeedsOperatorShown+1)
		require.NotContains(t, rows[killNeedsOperatorShown-1].Detail, "unlisted", "the newest mark is past the cap")
		return rows[killNeedsOperatorShown]
	}

	summary := run("ssh")
	require.Contains(t, summary.Remediation, "1 of them is an ssh, sandbox or hook session")
	require.Contains(t, summary.Remediation, "only after you have confirmed its sandbox is gone")
	require.Contains(t, summary.Remediation, `.worktree.repo_path`, "the listing names each row's repo for --repo")

	require.NotContains(t, run("").Remediation, "confirmed its sandbox is gone",
		"an all-local remainder needs no off-box condition")
}
