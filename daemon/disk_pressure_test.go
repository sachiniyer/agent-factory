package daemon

import (
	stdlog "log"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
)

const diskTestGiB = 1 << 30

// newDiskPressureManager returns a bare Manager whose WARNING and INFO go to
// captures of their own — the log is the artifact this pass produces (#6979),
// and the per-Manager sinks keep a foreign Manager's line from satisfying the
// assertion (#3787).
func newDiskPressureManager() (*Manager, *logCapture, *logCapture) {
	warnings, infos := &logCapture{}, &logCapture{}
	return &Manager{
		warnLog: stdlog.New(warnings, aflog.WarningLog.Prefix(), aflog.WarningLog.Flags()),
		infoLog: stdlog.New(infos, aflog.InfoLog.Prefix(), aflog.InfoLog.Flags()),
	}, warnings, infos
}

// TestPollDiskPressure_WarnsOnceThenRecovers pins the #6979 edge contract:
// crossing UNDER the warn watermark logs exactly one WARNING, holding low
// logs nothing, and recovery past the hysteresis band logs exactly one INFO.
func TestPollDiskPressure_WarnsOnceThenRecovers(t *testing.T) {
	m, warnings, infos := newDiskPressureManager()

	var free uint64
	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(string) (fsprobe.SpaceInfo, error) {
		return fsprobe.SpaceInfo{Free: free, Total: 2 << 40, Device: 10}, nil
	}))

	// The sighting's own numbers: 143 GiB free of 2 TiB is under the warn
	// watermark — the crossing must be named in the log.
	free = 143 * diskTestGiB
	m.pollDiskPressure([]string{"/af-home"})
	require.Equal(t, 1, strings.Count(warnings.String(), "low on free space"),
		"one WARNING on the crossing, got: %s", warnings.String())
	assert.Contains(t, warnings.String(), "/af-home")
	assert.Contains(t, warnings.String(), "143.0 GiB")
	assert.Contains(t, warnings.String(), "ENOSPC")

	// Still low on the next pass: the latch holds, no second line.
	m.pollDiskPressure([]string{"/af-home"})
	require.Equal(t, 1, strings.Count(warnings.String(), "low on free space"),
		"a low filesystem that stays low must not re-warn every tick")

	// In the hysteresis band — back above the warn watermark but not yet at
	// the recovery bound — the low state still holds and no INFO lands yet.
	free = 330 * diskTestGiB // 16.1% of 2T: above the 15% warn line, under the 17% recovery bound
	m.pollDiskPressure([]string{"/af-home"})
	assert.Empty(t, infos.String(), "a reading inside the band keeps the low state, got: %s", infos.String())

	// Back above the recovery bound: exactly one INFO names the recovery.
	free = 500 * diskTestGiB
	m.pollDiskPressure([]string{"/af-home"})
	require.Equal(t, 1, strings.Count(infos.String(), "recovered"),
		"one INFO on the recovery edge, got: %s", infos.String())
	assert.Contains(t, infos.String(), "/af-home")

	// And a steady ample reading is silent again.
	m.pollDiskPressure([]string{"/af-home"})
	require.Equal(t, 1, strings.Count(infos.String(), "recovered"))
}

// TestPollDiskPressure_OneMountOneLine: two targets on one device are one
// filesystem — the warning names both paths it backs, in one line.
func TestPollDiskPressure_OneMountOneLine(t *testing.T) {
	m, warnings, _ := newDiskPressureManager()

	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(dir string) (fsprobe.SpaceInfo, error) {
		return fsprobe.SpaceInfo{Free: 5 * diskTestGiB, Total: 50 * diskTestGiB, Device: 10}, nil
	}))

	m.pollDiskPressure([]string{"/af-home", "/af-home/worktrees"})
	require.Equal(t, 1, strings.Count(warnings.String(), "low on free space"))
	assert.Contains(t, warnings.String(), "/af-home and /af-home/worktrees")
}

// TestPollDiskPressure_ProbeErrorIsNotACrossing: a filesystem that cannot be
// measured — a remote session's path, a bounded flight's non-answer — is an
// unknown, and an unknown logs no low-space verdict.
func TestPollDiskPressure_ProbeErrorIsNotACrossing(t *testing.T) {
	m, warnings, infos := newDiskPressureManager()

	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(dir string) (fsprobe.SpaceInfo, error) {
		return fsprobe.SpaceInfo{}, fsprobe.ErrProbeTimedOut
	}))

	m.pollDiskPressure([]string{"/wedged-mount"})
	assert.Empty(t, warnings.String())
	assert.Empty(t, infos.String())
}

// TestPollDiskPressure_ProbesInParallel pins the pass's whole-pass bound: the
// per-path flight bounds each statfs, but N stalled mounts measured in
// sequence would still stack N bounds on the poll goroutine. Three targets
// whose probes block must all be in flight at once — with a flight bound
// longer than the test's patience, sequential probing deadlocks this test.
func TestPollDiskPressure_ProbesInParallel(t *testing.T) {
	m, _, _ := newDiskPressureManager()
	t.Cleanup(fsprobe.SetProbeTimeoutForTest(30 * time.Second))

	release := make(chan struct{})
	var inFlight atomic.Int32
	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(string) (fsprobe.SpaceInfo, error) {
		inFlight.Add(1)
		<-release
		return fsprobe.SpaceInfo{Free: 900 * diskTestGiB, Total: 1 << 40, Device: 10}, nil
	}))

	done := make(chan struct{})
	go func() {
		m.pollDiskPressure([]string{"/a", "/b", "/c"})
		close(done)
	}()

	deadline := time.After(10 * time.Second)
	for inFlight.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("only %d of 3 probes in flight — the pass must not probe targets sequentially", inFlight.Load())
		case <-time.After(time.Millisecond):
		}
	}
	close(release)
	select {
	case <-done:
	case <-deadline:
		t.Fatal("the pass did not return after its probes were released")
	}
}

// TestDiskPressureTargets_InPlaceWorkspace pins the in-place shape: a session
// whose worktree path is itself a mount point (NewGitWorktreeInPlace records
// the repository's workspace root) must contribute the path itself — probing
// only its parent would measure a different filesystem than the one the
// session writes to.
func TestDiskPressureTargets_InPlaceWorkspace(t *testing.T) {
	m, _, _ := newDiskPressureManager()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	gw, err := git.NewGitWorktreeFromStorage("/mnt/project", "/mnt/project", "sess", "branch", "sha", false, true)
	require.NoError(t, err)
	inst := &session.Instance{Title: "in-place"}
	inst.SetGitWorktreeForTest(gw)
	m.instances = map[string]*session.Instance{"k": inst}

	targets := m.diskPressureTargets()
	assert.Contains(t, targets, "/mnt/project",
		"the in-place workspace itself is a measured filesystem")
	assert.Contains(t, targets, "/mnt",
		"its parent still lands on the list for future sibling checkouts")
}

// TestDiskPressureTargets_RelativeWorktree pins the launch-cwd frame: a
// restored session's RELATIVE persisted worktree path resolves against the
// daemon's launch cwd, not the post-chdir AF home — otherwise the probe
// stats paths beneath the home and a session on a separate nearly-full
// volume never warns (#6979 review).
func TestDiskPressureTargets_RelativeWorktree(t *testing.T) {
	m, _, _ := newDiskPressureManager()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	launch := t.TempDir()
	t.Cleanup(git.SetDaemonLaunchCwdForTest(launch))

	gw, err := git.NewGitWorktreeFromStorage("rel-repo", "rel-repo/wt", "sess", "branch", "sha", false, true)
	require.NoError(t, err)
	inst := &session.Instance{Title: "restored"}
	inst.SetGitWorktreeForTest(gw)
	m.instances = map[string]*session.Instance{"k": inst}

	targets := m.diskPressureTargets()
	resolved := filepath.Join(launch, "rel-repo/wt")
	assert.Contains(t, targets, resolved,
		"a relative persisted path resolves against the launch cwd")
	assert.Contains(t, targets, filepath.Dir(resolved))
	assert.NotContains(t, targets, "rel-repo/wt",
		"the raw persisted spelling must not be probed — it would resolve under the AF home")
}

// TestCheckDiskPressure_CadenceGate pins "on the poll cadence, at most once a
// minute": ticks inside the interval do not probe at all — the statfs cost is
// one bounded call per minute at most, never per poll tick.
func TestCheckDiskPressure_CadenceGate(t *testing.T) {
	m, _, _ := newDiskPressureManager()
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())

	var probes int
	t.Cleanup(fsprobe.SetSpaceProbeForTest(func(string) (fsprobe.SpaceInfo, error) {
		probes++
		return fsprobe.SpaceInfo{Free: 900 * diskTestGiB, Total: 1 << 40, Device: 10}, nil
	}))

	now := time.Now()
	oldNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = oldNow })

	m.checkDiskPressure()
	require.Equal(t, 1, probes, "first tick probes")
	m.checkDiskPressure()
	require.Equal(t, 1, probes, "a tick inside the interval must not re-probe")

	now = now.Add(30 * time.Second)
	m.checkDiskPressure()
	require.Equal(t, 1, probes, "thirty seconds in is still inside the interval")

	now = now.Add(31 * time.Second)
	m.checkDiskPressure()
	require.Equal(t, 2, probes, "past the interval the next tick probes again")
}
