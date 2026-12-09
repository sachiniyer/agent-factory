package doctor

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/fsprobe"
)

const testGiB = 1 << 30

// stageSpace installs the fsprobe whole-probe seam so each staged path answers
// with its own reading — a real full filesystem is not stageable in a test.
func stageSpace(t *testing.T, readings map[string]fsprobe.SpaceInfo, errs map[string]error) {
	t.Helper()
	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(dir string) (fsprobe.SpaceInfo, error) {
		if err := errs[dir]; err != nil {
			return fsprobe.SpaceInfo{}, err
		}
		info, ok := readings[dir]
		if !ok {
			return fsprobe.SpaceInfo{}, fmt.Errorf("unstaged probe for %s", dir)
		}
		return info, nil
	}))
}

// TestCheckDiskPressure_SightingsIsWarn is the #6979 property: a filesystem at
// the sighting's own reading — 143 GiB free of 2 TiB, 93% used — must surface
// as a WARN row naming bytes AND percent, not the silent pass af gave it.
func TestCheckDiskPressure_SightingIsWarn(t *testing.T) {
	home := t.TempDir()
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home: {Free: 143 * testGiB, Total: 2 << 40, Device: 10},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, nil, "unknown")

	row := findCheck(t, report, "disk free")
	require.Equal(t, StatusWarn, row.Status)
	assert.False(t, row.Problem, "the warn watermark is advisory capacity signal, not a broken machine")
	assert.Contains(t, row.Detail, "143.0 GiB free")
	assert.Contains(t, row.Detail, "7.0%")
	assert.Contains(t, row.Detail, "2.0 TiB")
	assert.Contains(t, row.Detail, home)
}

// TestCheckDiskPressure_NearlyFullIsFail: under the nearly-full line the row
// is a FAIL — the row that would have exit-coded the box before the ENOSPC.
func TestCheckDiskPressure_NearlyFullIsFail(t *testing.T) {
	home := t.TempDir()
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home: {Free: 2 * testGiB, Total: 2 << 40, Device: 10},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, nil, "unknown")

	row := findCheck(t, report, "disk free")
	require.Equal(t, StatusFail, row.Status)
	require.True(t, row.Problem)
	assert.Contains(t, row.Detail, "nearly full")
	require.Equal(t, 1, report.UnresolvedCount())
}

// TestCheckDiskPressure_AmpleIsPass: plenty of room is a plain PASS.
func TestCheckDiskPressure_AmpleIsPass(t *testing.T) {
	home := t.TempDir()
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home: {Free: 900 * testGiB, Total: 1 << 40, Device: 10},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, nil, "unknown")

	row := findCheck(t, report, "disk free")
	require.Equal(t, StatusPass, row.Status)
	assert.Equal(t, 0, report.UnresolvedCount())
}

// TestCheckDiskPressure_OneFilesystemOneRow: the home and a subdirectory-mode
// worktree parent sit on the same mount — the device dedup must fold them into
// ONE row naming both paths, never two rows that read as two disks (#6979).
func TestCheckDiskPressure_OneFilesystemOneRow(t *testing.T) {
	home := t.TempDir()
	worktrees := filepath.Join(home, "worktrees")
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home:      {Free: 800 * testGiB, Total: 1 << 40, Device: 10},
		worktrees: {Free: 800 * testGiB, Total: 1 << 40, Device: 10},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, nil, config.WorktreeRootSubdirectory)

	rows := findCheckRows(report, "disk free")
	require.Len(t, rows, 1, "two paths on one device are one filesystem, one row")
	assert.Contains(t, rows[0].Detail, home)
	assert.Contains(t, rows[0].Detail, worktrees)
}

// TestCheckDiskPressure_TwoFilesystemsTwoRows: a sibling-mode worktree parent
// on its own mount earns a second row — each filesystem gets its own verdict.
func TestCheckDiskPressure_TwoFilesystemsTwoRows(t *testing.T) {
	home := t.TempDir()
	repoRoot := filepath.Join(t.TempDir(), "repo")
	parent := filepath.Dir(repoRoot)
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home:   {Free: 900 * testGiB, Total: 1 << 40, Device: 10},
		parent: {Free: 2 * testGiB, Total: 2 << 40, Device: 20},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report,
		&config.RepoContext{Root: repoRoot, IdentityRoot: repoRoot}, nil, config.WorktreeRootSibling)

	rows := findCheckRows(report, "disk free")
	require.Len(t, rows, 2)
	statuses := map[CheckStatus]bool{}
	for _, r := range rows {
		statuses[r.Status] = true
	}
	assert.True(t, statuses[StatusPass], "the ample home fs passes")
	assert.True(t, statuses[StatusFail], "the nearly-full worktree fs fails")
}

// TestCheckDiskPressure_RepoUninspectable: outside a readable repo the
// sibling-mode parent cannot be computed — the home alone is measured, and
// the worktrees row carries the skip explanation already.
func TestCheckDiskPressure_RepoUninspectable(t *testing.T) {
	home := t.TempDir()
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home: {Free: 900 * testGiB, Total: 1 << 40, Device: 10},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, errors.New("git: not a repo"), config.WorktreeRootSibling)

	rows := findCheckRows(report, "disk free")
	require.Len(t, rows, 1)
	require.Equal(t, StatusPass, rows[0].Status)
	assert.Contains(t, rows[0].Detail, home)
}

// TestCheckDiskPressure_SiblingMeasuresIdentityRoot pins the bare-repo shape:
// for a linked worktree of a bare repository RepoContext.Root is the linked
// checkout while session creation places siblings beside the bare directory
// (config.ResolveMainRepoRoot). The row must measure the filesystem new
// worktrees will fill — the identity root's parent — not the checkout's.
func TestCheckDiskPressure_SiblingMeasuresIdentityRoot(t *testing.T) {
	home := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	bare := filepath.Join(t.TempDir(), "repo.git")
	bareParent := filepath.Dir(bare)
	stageSpace(t, map[string]fsprobe.SpaceInfo{
		home:       {Free: 900 * testGiB, Total: 1 << 40, Device: 10},
		bareParent: {Free: 800 * testGiB, Total: 1 << 40, Device: 20},
	}, nil)

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report,
		&config.RepoContext{Root: linked, IdentityRoot: bare}, nil, config.WorktreeRootSibling)

	rows := findCheckRows(report, "disk free")
	require.Len(t, rows, 2, "home plus the bare repo's parent filesystem")
	var sawBare bool
	for _, r := range rows {
		if strings.Contains(r.Detail, bareParent) {
			sawBare = true
		}
		assert.NotContains(t, r.Detail, filepath.Dir(linked),
			"the linked checkout's parent filesystem is not where new worktrees land")
	}
	assert.True(t, sawBare, "a row must measure the identity root's parent %s", bareParent)
}

// TestCheckDiskPressure_StalledMountIsWarn: a probe that cannot answer — the
// bounded flight's non-answer, or a plain statfs error — is reported as an
// unknown, never silently as health and never as a full verdict (#6979).
func TestCheckDiskPressure_StalledMountIsWarn(t *testing.T) {
	home := t.TempDir()
	stageSpace(t, nil, map[string]error{
		home: fsprobe.ErrProbeTimedOut,
	})

	report := &Report{}
	checkDiskPressure(&scanContext{opts: Options{ConfigDir: home}}, report, nil, nil, "unknown")

	row := findCheck(t, report, "disk free")
	require.Equal(t, StatusWarn, row.Status)
	assert.False(t, row.Problem, "an unmeasurable filesystem is unknown, not proven-broken")
	assert.Contains(t, row.Detail, "could not measure")
	assert.Contains(t, row.Detail, home)
}
