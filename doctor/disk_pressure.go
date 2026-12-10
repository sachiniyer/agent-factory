package doctor

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/diskpressure"
	"github.com/sachiniyer/agent-factory/internal/fsprobe"
)

// checkDiskPressure reports free space on each filesystem backing the AF
// home and the session worktree parent (#6979): the October "no space"
// episodes surfaced only as ENOSPC write failures after the fact, so this
// row is the early signal. Readings go through fsprobe.Space's bounded
// flight — a stalled FUSE/NFS mount answers "unknown" in a bounded window
// rather than wedging the whole scan on an uninterruptible syscall.
//
// Every target is statfs'ed, but rows are emitted per FILESYSTEM (device):
// the AF home and a subdirectory-mode worktree parent usually share one
// mount, and reporting it twice would read as two findings about one disk.
func checkDiskPressure(ctx *scanContext, report *Report, repo *config.RepoContext, repoErr error, mode string) {
	targets := []string{ctx.opts.ConfigDir}
	switch mode {
	case config.WorktreeRootSubdirectory:
		targets = append(targets, filepath.Join(ctx.opts.ConfigDir, "worktrees"))
	case config.WorktreeRootSibling:
		// Sibling worktrees land beside the repository's IDENTITY root —
		// getWorktreeDirectoryForRepoWithConfig resolves through
		// config.ResolveMainRepoRoot, which for a bare repository's linked
		// worktree is the bare directory, not RepoContext.Root (the linked
		// checkout itself). Measuring Root's parent would stat the
		// filesystem the checkout sits on, not the one new worktrees will
		// fill. A repo that could not be probed has no answer here, and the
		// worktrees row already says why — probe the home alone rather than
		// guess.
		if repoErr == nil && repo != nil && repo.IdentityRoot != "" {
			targets = append(targets, filepath.Dir(repo.IdentityRoot))
		}
	}

	type fsReading struct {
		info  fsprobe.SpaceInfo
		paths []string
	}
	var order []uint64
	byDevice := map[uint64]*fsReading{}
	var failed []string
	for _, dir := range targets {
		info, err := fsprobe.Space(dir)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", dir, err))
			continue
		}
		r, ok := byDevice[info.Device]
		if !ok {
			r = &fsReading{info: info}
			byDevice[info.Device] = r
			order = append(order, info.Device)
		}
		r.paths = append(r.paths, dir)
	}

	const row = "disk free"
	for _, dev := range order {
		r := byDevice[dev]
		pct := diskpressure.FreePercent(r.info.Free, r.info.Total)
		desc := fmt.Sprintf("%s free (%.1f%% of %s) on the filesystem backing %s",
			diskpressure.FormatBytes(r.info.Free), pct,
			diskpressure.FormatBytes(r.info.Total), strings.Join(r.paths, " and "))
		switch diskpressure.Classify(r.info.Free, r.info.Total) {
		case diskpressure.LevelFail:
			report.Fail(sectionConfig, row, desc+" — nearly full",
				"free space on this filesystem: af state writes, worktree checkouts, and archives there are about to fail with ENOSPC")
		case diskpressure.LevelWarn:
			report.Warn(sectionConfig, row, desc+" — under the low watermark",
				"free space on this filesystem, or point AGENT_FACTORY_HOME / worktree_root at a larger one; the daemon log names this crossing too", false)
		default:
			report.Pass(sectionConfig, row, desc)
		}
	}
	if len(failed) > 0 {
		report.Warn(sectionConfig, row,
			"could not measure free space on "+strings.Join(failed, ", "),
			"the filesystem may be missing or stalled; af writes there will fail if it fills", false)
	}
}
