package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// Status shows the carry quarantine, files first and then account homes, and
// reset quarantine clears what --path names, or all of it (#6776, #6852 round
// 2 (a)).
func TestHandoffStatusShowsAndResetClearsTheQuarantine(t *testing.T) {
	s := handoffStatusFixture(t, config.AccountHandoffModeShadow)
	_, rails := handoffStatusStores(t)
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for _, path := range []string{"/home/a/r2.jsonl", "/home/a/r1.jsonl"} {
		_, err := rails.NoteUnrecordedCarry(path, "/home/a", 40, at)
		require.NoError(t, err)
	}

	var status HandoffStatusResponse
	status = HandoffStatusResponse{}
	require.NoError(t, s.HandoffStatus(HandoffStatusRequest{}, &status))
	require.Equal(t, []HandoffQuarantineEntry{
		{Path: "/home/a/r1.jsonl", Covered: 40, At: at},
		{Path: "/home/a/r2.jsonl", Covered: 40, At: at},
	}, status.Quarantine)

	var resp HandoffResetResponse
	require.Error(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine", SessionKey: "sess-1"}, &resp),
		"quarantine is not per session")
	require.Error(t, s.HandoffReset(HandoffResetRequest{Record: "backoff", Path: "/home/a/r1.jsonl"}, &resp),
		"--path scopes only the quarantine")
	require.NoError(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine", Path: "/home/a/r1.jsonl"}, &resp))
	require.True(t, resp.Changed)
	status = HandoffStatusResponse{}
	require.NoError(t, s.HandoffStatus(HandoffStatusRequest{}, &status))
	require.Len(t, status.Quarantine, 1)
	require.Equal(t, "/home/a/r2.jsonl", status.Quarantine[0].Path)

	require.NoError(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine"}, &resp))
	require.True(t, resp.Changed)
	require.NoError(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine"}, &resp))
	require.False(t, resp.Changed)
	require.Contains(t, resp.Summary, "no quarantine")
}

// Several governed roots with different tables resolve to the same one on
// every call, whatever order the manager's map walks them in (#6852 round 2
// (d)): the first in sorted order.
func TestResolvedHandoffPolicyIsDeterministic(t *testing.T) {
	handoffStatusFixture(t, config.AccountHandoffModeOff)
	m := &Manager{instances: map[string]*session.Instance{}}
	maxMoves := map[string]int{}
	for i := range 3 {
		root := shadowProjectWithMaxMoves(t, i+2)
		maxMoves[root] = i + 2
		m.instances[daemonInstanceKey("repo", root)] = &session.Instance{Title: root, Path: root}
	}
	roots := make([]string, 0, len(maxMoves))
	for root := range maxMoves {
		roots = append(roots, root)
	}
	slices.Sort(roots)
	for range 20 {
		require.Equal(t, maxMoves[roots[0]], m.resolvedHandoffPolicy().MaxMoves,
			"the first governed root in sorted order wins")
	}
}

// shadowProjectWithMaxMoves registers a git repository whose personal
// project table opts into shadow with its own max_moves.
func shadowProjectWithMaxMoves(t *testing.T, maxMoves int) string {
	t.Helper()
	repo := testguard.SocketTempDir(t)
	init := exec.Command("git", "init", "--quiet")
	init.Dir = repo
	init.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := init.CombinedOutput()
	require.NoError(t, err, "git init: %s", out)
	project, err := config.RegisterProject(repo)
	require.NoError(t, err)
	personal, err := config.ProjectConfigTomlPath(project.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(personal), 0o700))
	require.NoError(t, os.WriteFile(personal,
		[]byte(fmt.Sprintf("[account_handoff]\nmode = \"shadow\"\nmax_moves = %d\n", maxMoves)), 0o600))
	return repo
}

// --path also accepts the form status prints, which caps a long path; a
// printed form two records share is refused with both listed (#6776 PR 5b
// review).
func TestHandoffResetQuarantineMatchesThePrintedPath(t *testing.T) {
	s := handoffStatusFixture(t, config.AccountHandoffModeShadow)
	_, rails := handoffStatusStores(t)
	long := "/home/a/" + strings.Repeat("x", 200)
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for _, path := range []string{long + "/one.jsonl", long + "/two.jsonl"} {
		_, err := rails.NoteUnrecordedCarry(path, "/home/a", 40, at)
		require.NoError(t, err)
	}
	var status HandoffStatusResponse
	status = HandoffStatusResponse{}
	require.NoError(t, s.HandoffStatus(HandoffStatusRequest{}, &status))
	require.Len(t, status.Quarantine, 2)
	printed := status.Quarantine[0].Path
	require.NotEqual(t, long+"/one.jsonl", printed, "fixture: status must cap the path")

	var resp HandoffResetResponse
	err := s.HandoffReset(HandoffResetRequest{Record: "quarantine", Path: printed}, &resp)
	require.ErrorContains(t, err, "matches 2 quarantine records")
	require.NoError(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine", Path: long + "/one.jsonl"}, &resp))
	require.NoError(t, s.HandoffReset(HandoffResetRequest{Record: "quarantine", Path: printed}, &resp))
	require.True(t, resp.Changed, "the printed form now names one record")
	status = HandoffStatusResponse{}
	require.NoError(t, s.HandoffStatus(HandoffStatusRequest{}, &status))
	require.Empty(t, status.Quarantine)
}
