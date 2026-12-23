package session

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
)

// A signal keeps an agent-server's workspace on its host (#8737), so a
// replacement's reap may be the one thing that deletes work nothing pushed:
// the preserve push needs a live agent-server, and a row whose server cannot
// be restarted in place reaches the reap without one.

// keptWorkMarker ends the host check's output, so only a check that ran to the
// end counts as an answer.
const keptWorkMarker = "AF-KEPT-WORK-CHECKED"

// keptWorkScript asks the host, read-only, what the workspace under sessionDir
// holds that origin does not: per worktree of the clone, uncommitted or
// untracked files and commits on no remote, and any stash. A missing workspace
// prints GONE.
func keptWorkScript(sessionDir string) string {
	repo := shellQuote(sessionDir + "/" + sshWorkspaceSubdir)
	return `repo=` + repo + `; if [ ! -d "$repo" ]; then echo GONE; echo ` + keptWorkMarker + `; exit 0; fi; ` +
		`wts=$(git -C "$repo" worktree list --porcelain) || { echo "UNREADABLE $repo"; echo ` + keptWorkMarker + `; exit 0; }; ` +
		`printf '%s\n' "$wts" | sed -n 's/^worktree //p' | while IFS= read -r wt; do [ -d "$wt" ] || continue; ` +
		`s=$(git -C "$wt" status --porcelain --untracked-files=normal) || { echo "UNREADABLE $wt"; continue; }; ` +
		`[ -n "$s" ] && echo "UNCOMMITTED $wt"; ` +
		`n=$(git -C "$wt" rev-list --count HEAD --not --remotes 2>/dev/null) || { echo "UNREADABLE $wt"; continue; }; ` +
		`[ "$n" != 0 ] && echo "UNPUSHED $wt $n"; done; ` +
		`git -C "$repo" rev-parse -q --verify refs/stash >/dev/null && echo "STASHED $repo"; echo ` + keptWorkMarker
}

// refuseReplacingUnsavedWork refuses a replacement whose reap would delete
// work the host still holds — uncommitted or untracked files, commits on no
// remote, a stash — or whose host may still hold it and does not answer.
// --force-reap, a runtime already reaped, and a workspace that is gone
// replace as before.
func (i *Instance) refuseReplacingUnsavedWork() error {
	if i.forceSandboxReplacement.Load() {
		return nil
	}
	i.mu.RLock()
	var p *sandboxProvisioner
	switch be := i.backend.(type) {
	case *sandboxBackend:
		p = be.provisioner
	case *sshBackend:
		p = be.provisioner
	case *HookBackend:
		p = be.sandbox
	}
	root := i.Path
	if i.gitWorktree != nil && i.gitWorktree.GetRepoPath() != "" {
		root = i.gitWorktree.GetRepoPath()
	}
	i.mu.RUnlock()
	if p == nil || p.sessionDir == "" {
		return nil
	}
	p.reapMu.Lock()
	reaped := p.reaped
	p.reapMu.Unlock()
	if reaped {
		return nil
	}
	force := shellsuggest.PositionalCommand("af", []string{"sessions", "restore", "--repo", root, "--force-reap"}, i.Title)
	out, err := p.Run(sshShortStepTimeout, keptWorkScript(p.sessionDir), nil, true)
	text := string(out)
	if !strings.Contains(text, keptWorkMarker) {
		return fmt.Errorf("refusing to replace the sandbox for %q: its host did not answer whether the workspace it keeps holds unsaved work (%v), and replacing it would delete that work. This may pass once the host answers; restore again then. To discard the workspace instead: %s",
			i.Title, err, force)
	}
	var found []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" || line == keptWorkMarker || line == "GONE" {
			continue
		}
		found = append(found, line)
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to replace the sandbox for %q: its host still holds work that is not on origin (%s), and replacing it would delete that work. Restart its agent-server so restore adopts the workspace, or push the work from the host; to discard it instead: %s",
		i.Title, strings.Join(found, "; "), force)
}
