package session

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// originBranchContinuedMarker is what the continue step prints when it made the
// session branch from origin's.
const originBranchContinuedMarker = "af-continued-origin-branch"

// continueOriginBranch is the off-box half of #5571 W8.7. A fresh clone holds
// a session branch that already exists on origin only as origin/<branch>; when
// that ref carries work origin's default branch does not contain, make the
// local branch from it, so the agent-server's `git worktree add` continues the
// work instead of starting a same-named branch from origin HEAD. A merged
// leftover (already in origin/HEAD) is left alone, and the session starts from
// the default branch as before. This is the same rule as the local
// git.GitWorktree.originBranchToContinue; it runs here, in a step the daemon
// drives, so the daemon knows the outcome and the create can report it.
//
// Best-effort: on any failure the in-sandbox Setup applies the same rule
// itself, so only the create's notice is lost.
func (w *sandboxWorkspace) continueOriginBranch(timeout time.Duration) {
	branch := strings.TrimSpace(w.spec.Branch)
	if branch == "" {
		return
	}
	script := fmt.Sprintf(
		"tip=$(git -C %[1]s rev-parse -q --verify %[2]s) || exit 0; "+
			"git -C %[1]s merge-base --is-ancestor \"$tip\" refs/remotes/origin/HEAD; rc=$?; "+
			"[ \"$rc\" -eq 1 ] || exit 0; "+
			"git -C %[1]s branch -- %[3]s \"$tip\" && echo %[4]s",
		shellQuote(w.WorkspacePath()), shellQuote("refs/remotes/origin/"+branch+"^{commit}"),
		shellQuote(branch), originBranchContinuedMarker)
	out, err := w.shell.Run(timeout, script, nil, true)
	if err != nil {
		log.WarningLog.Printf("sandbox provision: checking origin/%s to continue failed (the agent-server checks again): %s: %v",
			branch, strings.TrimSpace(string(out)), err)
		return
	}
	w.continuedOriginBranch = strings.Contains(string(out), originBranchContinuedMarker)
}
