package daemon

import (
	stdlog "log"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	aflog "github.com/sachiniyer/agent-factory/log"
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
