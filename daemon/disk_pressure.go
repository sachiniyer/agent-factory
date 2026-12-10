package daemon

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/diskpressure"
	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/session"
)

// The daemon's disk-pressure watch (#6979). The October "no space" episodes —
// and the 2026-11-15 sighting of 25 ENOSPC warnings inside a sub-minute fill —
// surfaced only as failed writes after the fact: the daemon said nothing while
// the filesystem was crossing into tight. This pass closes that gap on the
// status poll's cadence: it statfs'es the filesystems backing the AF home and
// each session's worktree parent and edge-logs — one WARNING when free space
// crosses under the warn watermark, one INFO when it recovers — so the log
// tells the story before ENOSPC does.
//
// The cadence gate, not the filesystem, sets the line rate: checkDiskPressure
// runs on every poll tick and defers to diskPressureCheckInterval, so the pass
// costs at most one bounded statfs per target per minute and the log gains at
// most one line per crossing per filesystem — never one line per tick while a
// filesystem sits low.
var diskPressureCheckInterval = time.Minute

// diskPressureWatch is the pass's edge state. Only the poll goroutine touches
// it — the cadence gate and the per-filesystem low latch live in one place
// because no other actor may reset them — so it needs no lock of its own.
type diskPressureWatch struct {
	lastCheck time.Time
	// low holds each device currently under the warn watermark, mapped to the
	// paths it backs so the recovery INFO names the same paths the WARNING did.
	low map[uint64][]string
}

// diskPressureReading is one filesystem's latest measurement plus the targets
// that resolved to it.
type diskPressureReading struct {
	info  fsprobe.SpaceInfo
	paths []string
}

// checkDiskPressure is the poll-tick entry point: it enforces the once-a-
// minute bound, then folds each filesystem's reading into the edge state.
func (m *Manager) checkDiskPressure() {
	now := nowFunc()
	if now.Sub(m.diskPressure.lastCheck) < diskPressureCheckInterval {
		return
	}
	m.diskPressure.lastCheck = now
	m.pollDiskPressure(m.diskPressureTargets())
}

// pollDiskPressure is the pass proper, split from the cadence gate so a test
// can drive it with explicit targets. Targets are statfs'ed, folded by device
// (several paths may share one mount — one filesystem gets one verdict and
// one line, not one per path that sits on it), and each verdict is compared
// against the latched state: a fresh crossing under the warn watermark logs
// one WARNING, a recovery back above it one INFO.
func (m *Manager) pollDiskPressure(targets []string) {
	// Every probe carries its own bounded flight, but measured sequentially
	// N stalled mounts would still stack N bounds on the poll goroutine —
	// N×2s of suspended status refreshes and a delayed shutdown. The probes
	// are independent, so they run concurrently: the pass costs the bound
	// once regardless of target count, and a wedged mount stalls only its
	// own flight.
	type result struct {
		dir  string
		info fsprobe.SpaceInfo
		err  error
	}
	results := make([]result, len(targets))
	var wg sync.WaitGroup
	for i, dir := range targets {
		wg.Add(1)
		go func(i int, dir string) {
			defer wg.Done()
			info, err := fsprobe.Space(dir)
			results[i] = result{dir: dir, info: info, err: err}
		}(i, dir)
	}
	wg.Wait()

	var order []uint64
	byDevice := map[uint64]*diskPressureReading{}
	for _, res := range results {
		if res.err != nil {
			// An unmeasurable filesystem is no crossing — a remote session's
			// worktree path does not exist locally, and a stalled mount's
			// bounded non-answer is an unknown, not a verdict. Doctor is the
			// diagnostic surface for those; the log stays silent here rather
			// than crying low on no evidence.
			continue
		}
		r, ok := byDevice[res.info.Device]
		if !ok {
			r = &diskPressureReading{info: res.info}
			byDevice[res.info.Device] = r
			order = append(order, res.info.Device)
		}
		r.paths = append(r.paths, res.dir)
	}
	if m.diskPressure.low == nil {
		m.diskPressure.low = map[uint64][]string{}
	}
	for _, dev := range order {
		r := byDevice[dev]
		paths := strings.Join(r.paths, " and ")
		pct := diskpressure.FreePercent(r.info.Free, r.info.Total)
		free := diskpressure.FormatBytes(r.info.Free)
		total := diskpressure.FormatBytes(r.info.Total)
		_, wasLow := m.diskPressure.low[dev]
		switch {
		case !wasLow && diskpressure.BelowWarn(r.info.Free, r.info.Total):
			m.warn().Printf("filesystem backing %s is low on free space: %s free (%.1f%% of %s) — "+
				"session state writes, worktree checkouts, and archives there will fail with ENOSPC if it fills",
				paths, free, pct, total)
			m.diskPressure.low[dev] = r.paths
		case wasLow && diskpressure.Recovered(r.info.Free, r.info.Total):
			m.info().Printf("filesystem backing %s recovered free space: %s free (%.1f%% of %s)",
				paths, free, pct, total)
			delete(m.diskPressure.low, dev)
		}
		// Between the watermark and the recovery bound the hysteresis band
		// holds the prior state: a reading oscillating at the line cannot
		// flap the log.
	}
	// A filesystem that dropped out of the target set — its sessions are
	// gone, or its probe now fails — leaves the low set too: an unobservable
	// filesystem can hold no edge, and a still-low one re-warns as a fresh
	// crossing when it is observable again.
	for dev := range m.diskPressure.low {
		if _, ok := byDevice[dev]; !ok {
			delete(m.diskPressure.low, dev)
		}
	}
}

// diskPressureTargets returns the directories whose filesystems the watch
// measures: the AF home (every state write, log, and archive lands there —
// the filesystem the sightings' ENOSPC hit) plus, for each session with a
// local worktree path, the worktree path itself and its parent. The
// worktree covers where the session actually writes — an in-place session's
// workspace can be its own mount point, whose parent is a different
// filesystem — and the parent covers where NEW sibling worktrees land. The
// device fold collapses the common same-mount case into one verdict.
// Sessions with no local worktree path contribute nothing.
func (m *Manager) diskPressureTargets() []string {
	var dirs []string
	seen := map[string]bool{}
	if home, err := config.GetConfigDir(); err == nil {
		dirs = append(dirs, home)
		seen[home] = true
	}
	m.mu.Lock()
	instances := make([]*session.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		instances = append(instances, inst)
	}
	m.mu.Unlock()
	for _, inst := range instances {
		if inst == nil {
			continue
		}
		// The resolved spelling is mandatory here: a restored session can
		// hold a RELATIVE persisted worktree path, and the daemon chdir'd
		// onto the AF home after launch — probing the raw spelling would
		// stat paths beneath the home instead of the session's filesystem
		// (#6979 review). GetResolvedWorktreePath applies the same
		// launch-cwd frame the worktree operations themselves use.
		if path := inst.GetResolvedWorktreePath(); path != "" {
			for _, dir := range []string{path, filepath.Dir(path)} {
				if !seen[dir] {
					seen[dir] = true
					dirs = append(dirs, dir)
				}
			}
		}
	}
	return dirs
}
