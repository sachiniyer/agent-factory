package git

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// Seeded-workspace lifecycle for the hook-provision `workspace_seed` contract
// (#5571 W11). The provisioner's adopt script claims the seed by writing a
// lease file into the seed's own git directory — `SeedLeaseFileName` — naming
// the session's branch, so a second concurrent adoption refuses instead of
// silently re-branching a live session's workspace. It also records the
// untracked-path baseline (`SeedUntrackedBaselineName`) that
// SnapshotAndPushBranch excludes from the archive commit — the image's baked
// outputs are never published. Both files live under
// `git rev-parse --absolute-git-dir`, the same naming the remote adopt script
// uses; keep them in lockstep with session/sandbox_seed.go.
//
// cleanup()'s seeded arm and NewGitWorktreeSeeded's bind-time verification
// stay in worktree_cleanup.go and worktree.go — this file holds the lease half.

// releaseSeedLease drops the adoption lease the provision claimed in the
// seed's git directory — but only while the file names THIS session's branch:
// a lease held by anyone else (or already gone) is left alone. Best effort by
// contract: the seed belongs to the provisioner, so a failure to release is
// logged, never a reason to fail cleanup or touch anything else.
func (g *GitWorktree) releaseSeedLease() {
	gd, err := g.runGitCommand(g.worktreePath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		log.WarningLog.Printf("seeded workspace %s: could not resolve the git dir to release the adoption lease: %v", g.worktreePath, err)
		return
	}
	lease := filepath.Join(strings.TrimSpace(gd), SeedLeaseFileName)
	holder, err := os.ReadFile(lease)
	if err != nil {
		if !os.IsNotExist(err) {
			log.WarningLog.Printf("seeded workspace %s: could not read the adoption lease: %v", g.worktreePath, err)
		}
		return
	}
	if strings.TrimSpace(string(holder)) != g.branchName {
		return
	}
	if err := os.Remove(lease); err != nil {
		log.WarningLog.Printf("seeded workspace %s: could not release the adoption lease: %v", g.worktreePath, err)
	}
}
