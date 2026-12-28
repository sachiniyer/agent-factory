package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// The create reservation reads project rows through the poll's parse (#8861):
// it used to decode its own project's instances.json again right after its
// refreshLocked had parsed it, and to decode every project's file for the
// global hook-name check, all under m.mu. These tests pin that it no longer
// decodes, and that every refusal those reads backed is unchanged.

type pollRowsFixture struct {
	m            *Manager
	repoA, repoB *config.RepoContext
}

// newPollRowsFixture makes two projects with archived rows and a manager over
// them. The file cache's clock sits an hour ahead, so the files the fixture
// wrote are past their racy margin and the poll's parse is kept.
func newPollRowsFixture(t *testing.T) *pollRowsFixture {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoAPath := setupControlRepo(t)
	repoBPath := setupControlRepo(t)
	repoA, err := config.RepoFromPath(repoAPath)
	require.NoError(t, err)
	repoB, err := config.RepoFromPath(repoBPath)
	require.NoError(t, err)
	require.NotEqual(t, repoA.ID, repoB.ID)
	savePollRows(t, repoA.ID, archivedPollRows(repoAPath, "a", 40))
	savePollRows(t, repoB.ID, archivedPollRows(repoBPath, "b", 40))
	future := time.Now().Add(time.Hour)
	t.Cleanup(refreshRepoFileCache.SetRacyClockForTest(func() time.Time { return future }))
	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, m.RefreshInstances())
	return &pollRowsFixture{m: m, repoA: repoA, repoB: repoB}
}

// archivedPollRows makes n archived rows titled <prefix>-row-<i>; one in four
// is a sandbox (hook) row.
func archivedPollRows(repoPath, prefix string, n int) []session.InstanceData {
	rows := make([]session.InstanceData, n)
	for i := range rows {
		rows[i] = session.InstanceData{
			ID: session.NewInstanceID(), Title: fmt.Sprintf("%s-row-%d", prefix, i), Path: repoPath,
			Program: "claude", Status: session.Archived, Liveness: session.LiveArchived,
		}
		if i%4 == 0 {
			rows[i].BackendType = "remote"
		}
	}
	return rows
}

func savePollRows(t *testing.T, repoID string, rows []session.InstanceData) {
	t.Helper()
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))
}

func instancesPathOf(t *testing.T, repoID string) string {
	t.Helper()
	path, err := config.RepoInstancesPath(repoID)
	require.NoError(t, err)
	return path
}

func (f *pollRowsFixture) reserve(t *testing.T, req CreateSessionRequest) (string, error) {
	t.Helper()
	_, title, release, _, err := f.m.reserveCreate(req)
	if release != nil {
		release()
	}
	return title, err
}

// TestReserveCreateDecodesNoRowsTheRefreshParsed pins the cost without a
// clock: with the poll's parse current, a reservation of each kind — sandbox
// and local, explicit title and title base — decodes no project file at all,
// and still sees the rows (a base held on disk is suffixed).
func TestReserveCreateDecodesNoRowsTheRefreshParsed(t *testing.T) {
	f := newPollRowsFixture(t)
	repoAPath, repoBPath := f.repoA.WorkspacePath(), f.repoB.WorkspacePath()

	freshInstanceRowDecodes.Store(0)
	_, err := f.reserve(t, CreateSessionRequest{RepoPath: repoBPath, Title: "free-hook", Program: "claude", Backend: string(session.BackendHook)})
	require.NoError(t, err)
	title, err := f.reserve(t, CreateSessionRequest{RepoPath: repoBPath, TitleBase: "b-row-0", Program: "claude", Backend: string(session.BackendHook)})
	require.NoError(t, err)
	require.NotEqual(t, "b-row-0", title, "the base is held on disk, so the walk must have suffixed it")
	_, err = f.reserve(t, CreateSessionRequest{RepoPath: repoAPath, Title: "free-local", Program: "claude"})
	require.NoError(t, err)
	title, err = f.reserve(t, CreateSessionRequest{RepoPath: repoAPath, TitleBase: "a-row-1", Program: "claude"})
	require.NoError(t, err)
	require.NotEqual(t, "a-row-1", title, "the base is held on disk, so the walk must have suffixed it")
	require.Zero(t, freshInstanceRowDecodes.Load(), "a reservation decoded a project file the poll had already parsed")
}

// TestReserveCreateSeesAnotherProjectsNewerHookRow: a hook row that another
// process wrote into another project's file since the last poll still refuses
// the name. The hook check re-checks every project's file itself, not only
// through the refresh before it.
func TestReserveCreateSeesAnotherProjectsNewerHookRow(t *testing.T) {
	f := newPollRowsFixture(t)
	const existingTitle, newTitle = "My_App", "MyApp" // one hook name, two branches (#1636)
	rows := archivedPollRows(f.repoA.WorkspacePath(), "a", 40)
	rows = append(rows, session.InstanceData{Title: existingTitle, Path: f.repoA.WorkspacePath(), Program: "claude", BackendType: "remote"})
	savePollRows(t, f.repoA.ID, rows)

	// The scan alone, with no refresh since the write.
	freshInstanceRowDecodes.Store(0)
	owner, ownerRepo, err := hookSlugOwnerInOtherRepos(session.Slugify(newTitle), f.repoB.ID)
	require.NoError(t, err)
	require.Equal(t, existingTitle, owner)
	require.Equal(t, f.repoA.WorkspacePath(), ownerRepo)
	require.Equal(t, int64(1), freshInstanceRowDecodes.Load(), "only the rewritten file is decoded, once")

	// And the whole reservation. Its refreshLocked loads the new row into
	// m.instances, so the in-memory check refuses first, without the project
	// path, as on master; the scan above pins the owner's path.
	_, err = f.reserve(t, CreateSessionRequest{RepoPath: f.repoB.WorkspacePath(), Title: newTitle, Program: "claude", Backend: string(session.BackendHook)})
	require.ErrorContains(t, err, "already maps to hook name")
}

// TestReserveCreateCorruptOwnFileRefusesAsBefore: the create's own project
// file is corrupt, and the reservation refuses with exactly what
// loadRepoInstanceData says.
func TestReserveCreateCorruptOwnFileRefusesAsBefore(t *testing.T) {
	f := newPollRowsFixture(t)
	require.NoError(t, os.WriteFile(instancesPathOf(t, f.repoA.ID), []byte(`[{"title": "torn`), 0o600))
	_, want := loadRepoInstanceData(f.repoA.ID)
	require.Error(t, want)

	_, err := f.reserve(t, CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), Title: "anything", Program: "claude"})
	require.EqualError(t, err, want.Error())
	_, err = repoRowsViaPoll(f.repoA.ID)
	require.EqualError(t, err, want.Error())
}

// TestReserveCreateCorruptOtherFileRefusesHookName: another project's file is
// corrupt, so a sandbox name cannot be proved free.
func TestReserveCreateCorruptOtherFileRefusesHookName(t *testing.T) {
	f := newPollRowsFixture(t)
	require.NoError(t, os.WriteFile(instancesPathOf(t, f.repoB.ID), []byte(`[{"title": "torn`), 0o600))

	_, err := f.reserve(t, CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), Title: "free-hook", Program: "claude", Backend: string(session.BackendHook)})
	require.Error(t, err)
	require.True(t, errors.Is(err, errTitleCheckFatal), "got %v", err)
	require.ErrorContains(t, err, "1 repo(s) have a corrupted instances.json: "+f.repoB.ID)

	// A local create never consults the global scan.
	_, err = f.reserve(t, CreateSessionRequest{RepoPath: f.repoA.WorkspacePath(), Title: "free-local", Program: "claude"})
	require.NoError(t, err)
}

// TestRepoRowsViaPollUnreadableOwnFile: an unreadable file gives
// loadRepoInstanceData's own error. (The reservation's refreshLocked already
// fails on it; this pins the read itself.)
func TestRepoRowsViaPollUnreadableOwnFile(t *testing.T) {
	f := newPollRowsFixture(t)
	makeInstancesUnreadable(t, instancesPathOf(t, f.repoA.ID))
	_, want := loadRepoInstanceData(f.repoA.ID)
	require.Error(t, want)
	_, err := repoRowsViaPoll(f.repoA.ID)
	require.EqualError(t, err, want.Error())
}

// TestReserveCreateReadsOlderFormatFiles: files in the pre-envelope format
// (a bare array) are read for both checks.
func TestReserveCreateReadsOlderFormatFiles(t *testing.T) {
	f := newPollRowsFixture(t)
	writeLegacy := func(repoID string, rows []session.InstanceData) {
		raw, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(instancesPathOf(t, repoID), raw, 0o600))
	}
	rowsA := archivedPollRows(f.repoA.WorkspacePath(), "a", 10)
	rowsA = append(rowsA, session.InstanceData{Title: "My_App", Path: f.repoA.WorkspacePath(), Program: "claude", BackendType: "remote"})
	writeLegacy(f.repoA.ID, rowsA)
	writeLegacy(f.repoB.ID, archivedPollRows(f.repoB.WorkspacePath(), "b", 10))

	got, err := repoRowsViaPoll(f.repoB.ID)
	require.NoError(t, err)
	want, err := loadRepoInstanceData(f.repoB.ID)
	require.NoError(t, err)
	require.Equal(t, want, got)

	_, err = f.reserve(t, CreateSessionRequest{RepoPath: f.repoB.WorkspacePath(), Title: "MyApp", Program: "claude", Backend: string(session.BackendHook)})
	require.ErrorContains(t, err, "already maps to hook name")
	title, err := f.reserve(t, CreateSessionRequest{RepoPath: f.repoB.WorkspacePath(), TitleBase: "b-row-2", Program: "claude"})
	require.NoError(t, err)
	require.NotEqual(t, "b-row-2", title, "the base is held in the older-format file")
}

// TestRepoRowsViaPollGivesACopy: the reservation may replace elements of its
// slice (the archived-name rename does); that must not reach the poll's parse.
func TestRepoRowsViaPollGivesACopy(t *testing.T) {
	f := newPollRowsFixture(t)
	first, err := repoRowsViaPoll(f.repoA.ID)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	title := first[0].Title
	first[0] = session.InstanceData{Title: "replaced"}
	again, err := repoRowsViaPoll(f.repoA.ID)
	require.NoError(t, err)
	require.Equal(t, title, again[0].Title)
}
