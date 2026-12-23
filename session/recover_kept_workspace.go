package session

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/printsafety"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
)

// A signal keeps an agent-server's workspace on its host (#8737), so a
// replacement's reap may be the one thing that deletes work nothing pushed:
// the preserve push needs a live agent-server, and a row whose server cannot
// be restarted in place reaches the reap without one.

// ErrKeptWorkspaceUnanswered marks a replacement refused because the host that
// may still hold the workspace did not answer the check: a wait for the host,
// not a failed attempt.
var ErrKeptWorkspaceUnanswered = errors.New("the host did not answer whether its workspace holds unsaved work")

// keptWorkMarker ends the host check's output, so only a check that ran to the
// end counts as an answer.
const keptWorkMarker = "AF-KEPT-WORK-CHECKED"

// keptWorkCheckTimeout is the check's own budget: a status over a large tree
// on a cold disk can outlast a short ssh step.
var keptWorkCheckTimeout = 2 * time.Minute

// keptWorkFoundCap bounds what the refusal lists from the host's answer.
const keptWorkFoundCap = 8

// keptWorkScript asks the host what the workspace under sessionDir holds that
// origin does not: per worktree of the clone, uncommitted or untracked files
// and a HEAD on no remote; for the clone, local branches on no remote and a
// stash. A missing workspace prints GONE. Git takes no optional locks and runs
// no fsmonitor, so the check changes nothing.
func keptWorkScript(sessionDir string) string {
	return keptWorkScriptAt(sessionDir + "/" + sshWorkspaceSubdir)
}

// keptWorkScriptAt is keptWorkScript for the workspace clone at repoPath.
func keptWorkScriptAt(repoPath string) string {
	repo := shellQuote(repoPath)
	return `export GIT_OPTIONAL_LOCKS=0; g() { git -c core.fsmonitor=false "$@"; }; repo=` + repo + `; ` +
		`if [ ! -d "$repo" ]; then echo GONE; echo ` + keptWorkMarker + `; exit 0; fi; ` +
		`wts=$(g -C "$repo" worktree list --porcelain) || { echo "UNREADABLE $repo"; echo ` + keptWorkMarker + `; exit 0; }; ` +
		`printf '%s\n' "$wts" | sed -n 's/^worktree //p' | while IFS= read -r wt; do [ -d "$wt" ] || continue; ` +
		`s=$(g -C "$wt" status --porcelain --untracked-files=normal) || { echo "UNREADABLE $wt"; continue; }; ` +
		`[ -n "$s" ] && echo "UNCOMMITTED $wt"; ` +
		`n=$(g -C "$wt" rev-list --count HEAD --not --remotes 2>/dev/null) || { echo "UNREADABLE $wt"; continue; }; ` +
		`[ "$n" != 0 ] && echo "UNPUSHED $wt $n"; done; ` +
		`n=$(g -C "$repo" rev-list --count --branches --not --remotes 2>/dev/null) || n=unknown; ` +
		`[ "$n" != 0 ] && echo "UNPUSHED-BRANCHES $repo $n"; ` +
		`g -C "$repo" rev-parse -q --verify refs/stash >/dev/null && echo "STASHED $repo"; echo ` + keptWorkMarker
}

// keptWorkKinds are the answers the script gives, with what the operator can
// do about each on the host.
var keptWorkKinds = map[string]string{
	"UNCOMMITTED":       "commit and push it",
	"UNPUSHED":          "push it",
	"UNPUSHED-BRANCHES": "push those branches",
	"STASHED":           "apply and push the stash, or drop it",
	"UNREADABLE":        "check the workspace's git state",
}

// refuseReplacingUnsavedWork refuses a replacement whose reap would delete
// work the host still holds, or whose host may still hold it and does not
// answer (ErrKeptWorkspaceUnanswered). --force-reap, a runtime already reaped,
// and a workspace that is gone replace as before.
func (i *Instance) refuseReplacingUnsavedWork() error {
	if i.forceSandboxReplacement.Load() {
		return nil
	}
	b := i.currentBackend()
	i.mu.RLock()
	var p *sandboxProvisioner
	switch be := b.(type) {
	case *sandboxBackend:
		p = be.provisioner
	case *sshBackend:
		p = be.provisioner
	case *HookBackend:
		p = be.sandbox
	}
	var dp *dockerProvisioner
	if be, ok := i.backend.(*dockerBackend); ok {
		dp = be.provisioner
	}
	root := i.Path
	if i.gitWorktree != nil && i.gitWorktree.GetRepoPath() != "" {
		root = i.gitWorktree.GetRepoPath()
	}
	i.mu.RUnlock()
	force := shellsuggest.PositionalCommand("af", []string{"sessions", "restore", "--repo", root, "--force-reap"}, i.Title)
	if dp != nil {
		return dp.refuseReplacingUnsavedWork(i.Title, force)
	}
	if p == nil || p.sessionDir == "" {
		return nil
	}
	p.reapMu.Lock()
	reaped := p.reaped
	p.reapMu.Unlock()
	if reaped {
		return nil
	}
	// Stdout only: ssh's own warnings, a login banner or a noisy rc file
	// write to stderr and are not answers.
	out, err := p.Run(keptWorkCheckTimeout, keptWorkScript(p.sessionDir), nil, false)
	return keptWorkVerdict(i.Title, out, err, force)
}

// keptWorkVerdict turns the host check's output into the replacement's
// answer: nil to replace, ErrKeptWorkspaceUnanswered when the check did not
// run to its end, or a refusal naming what was found.
func keptWorkVerdict(title string, out []byte, err error, force string) error {
	if !strings.Contains(string(out), keptWorkMarker) {
		why := "its host did not answer"
		if errors.Is(err, context.DeadlineExceeded) {
			why = fmt.Sprintf("the check on its host ran out of time after %s", keptWorkCheckTimeout)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			why += ": " + printsafety.Field(string(exitErr.Stderr))
		}
		return fmt.Errorf("refusing to replace the sandbox for %q: %s, and the workspace it keeps may hold unsaved work that replacing it would delete (%w). This may pass once the host answers; af retries. To discard the workspace instead: %s",
			title, why, ErrKeptWorkspaceUnanswered, force)
	}
	var found, advice []string
	for _, line := range strings.Split(string(out), "\n") {
		// A line that is not an answer (a warning, a banner) is skipped: a
		// hostile host could print the marker alone anyway.
		kind, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		todo, known := keptWorkKinds[kind]
		if !known {
			continue
		}
		if !strings.Contains(strings.Join(advice, "; "), todo) {
			advice = append(advice, todo)
		}
		if len(found) < keptWorkFoundCap {
			found = append(found, strings.ToLower(kind)+" "+printsafety.Field(rest))
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("refusing to replace the sandbox for %q: its host still holds work that is not on origin (%s), and replacing it would delete that work. On the host: %s, then restore again. To discard it instead: %s",
		title, strings.Join(found, "; "), strings.Join(advice, "; "), force)
}
