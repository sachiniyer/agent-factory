package session

import (
	"context"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The local side of a move back from a sandbox (#8656 PR 5): the sandbox's
// bundle arrives here (RemoteMoveSnapshot), the session's branch is set from it
// only by a fast-forward, and its worktree is made by the same code a local
// create uses — path, setup payload, post-worktree hooks — with the sandbox's
// uncommitted work laid over and verified before any hook writes the tree.

// PrepareLocalMoveBranch sets repo's branch to the snapshot's head from its
// bundle, refusing anything else: a bundle with other refs or ids than the
// snapshot's, a branch checked out in another worktree, or a local branch that
// has diverged from the sandbox's. The bundle is fetched by explicit refspecs
// into private refs (move.FetchedHeadRef, move.SnapshotRef under key); the
// branch itself is not moved. The returned tip — the one it has, the one the
// move will set — is recorded before ApplyLocalMoveBranch moves it, so a
// rollback can always restore it (RestoreLocalMoveBranch).
func PrepareLocalMoveBranch(repo, key string, snap *move.Snapshot) (*MoveBranchTip, error) {
	branchRef := "refs/heads/" + snap.Branch
	heads, err := move.Git(repo, "bundle", "list-heads", snap.BundlePath)
	if err != nil {
		return nil, fmt.Errorf("reading the sandbox's bundle: %w", err)
	}
	want := map[string]string{branchRef: snap.Head, snap.Ref: snap.Commit}
	got := map[string]string{}
	for _, line := range strings.Split(heads, "\n") {
		if id, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			got[ref] = id
		}
	}
	if len(got) != len(want) || got[branchRef] != snap.Head || got[snap.Ref] != snap.Commit {
		return nil, fmt.Errorf("the sandbox's bundle carries refs other than its snapshot (%s at %.12s, %s at %.12s); refusing it", branchRef, snap.Head, snap.Ref, snap.Commit)
	}
	if wt, err := worktreeWithBranch(repo, branchRef); err != nil {
		return nil, err
	} else if wt != "" {
		return nil, fmt.Errorf("the branch %s is checked out in the worktree %s; check out another branch there (or remove it) and move again", snap.Branch, wt)
	}
	if _, err := move.Git(repo, "fetch", "--no-tags", "--no-write-fetch-head", snap.BundlePath,
		branchRef+":"+move.FetchedHeadRef(key), snap.Ref+":"+move.SnapshotRef(key)); err != nil {
		return nil, fmt.Errorf("fetching the sandbox's bundle: %w", err)
	}
	before, _ := move.Git(repo, "rev-parse", "--verify", "--quiet", branchRef+"^{commit}")
	if before != "" && before != snap.Head {
		if _, err := move.Git(repo, "merge-base", "--is-ancestor", before, snap.Head); err != nil {
			return nil, fmt.Errorf("the local branch %s (at %.12s) and the sandbox's (at %.12s) have diverged; merge one into the other — or push the sandbox's and pull — then move again", snap.Branch, before, snap.Head)
		}
	}
	return &MoveBranchTip{Name: snap.Branch, Before: before, Set: snap.Head}, nil
}

// ApplyLocalMoveBranch moves the branch to b.Set, only from b.Before — a
// branch that moved since it was planned is refused, never overwritten.
func ApplyLocalMoveBranch(repo string, b *MoveBranchTip) error {
	if b.Before == b.Set {
		return nil
	}
	if _, err := move.Git(repo, "update-ref", "refs/heads/"+b.Name, b.Set, b.Before); err != nil {
		return fmt.Errorf("setting the local branch %s: %w", b.Name, err)
	}
	return nil
}

// worktreeWithBranch names the worktree of repo that has branchRef checked out.
func worktreeWithBranch(repo, branchRef string) (string, error) {
	out, err := move.Git(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	var path string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			path = p
		} else if line == "branch "+branchRef {
			return path, nil
		}
	}
	return "", nil
}

// RestoreLocalMoveBranch undoes PrepareLocalMoveBranch — deleting a branch the
// move created, or putting back the tip it replaced — only while the branch
// still points where the move set it; one that moved since is left as it is.
func RestoreLocalMoveBranch(repo string, b *MoveBranchTip) error {
	if b == nil {
		return nil
	}
	ref := "refs/heads/" + b.Name
	if cur, _ := move.Git(repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); cur != b.Set {
		return nil
	}
	if b.Before == "" {
		_, err := move.Git(repo, "update-ref", "-d", ref, b.Set)
		return err
	}
	_, err := move.Git(repo, "update-ref", ref, b.Before, b.Set)
	return err
}

// LocalMoveWorktree is the worktree a move back to local creates for i, made by
// the local create's own code: the path a local session of this title gets, its
// setup payload and post-worktree hooks. Its data is returned before anything
// is created, so the record can name it first.
func (i *Instance) LocalMoveWorktree(branch string) (*git.GitWorktree, GitWorktreeData, error) {
	gw, name, err := git.NewGitWorktreeNamed(i.Path, i.Title, branch)
	if err != nil {
		return nil, GitWorktreeData{}, err
	}
	gw.SetSetupOverlayDir(setupOverlayDirFor(i))
	ours := false
	return gw, GitWorktreeData{RepoPath: gw.GetRepoPath(), WorktreePath: gw.GetWorktreePath(), SessionName: i.Title,
		BranchName: name, BranchCreatedByUs: &ours}, nil
}

// SetupLocalMoveWorktree creates gw and, before its setup payload and hooks
// touch it, lays the snapshot's work over it and verifies the result. It
// returns the verified tree.
func SetupLocalMoveWorktree(gw *git.GitWorktree, snap *move.Snapshot) (string, error) {
	var tree string
	gw.SetBeforeHooks(func(wt string) error {
		ctx := context.Background()
		if err := snap.Overlay(ctx, wt); err != nil {
			return fmt.Errorf("laying the sandbox's work over the local worktree: %w", err)
		}
		var err error
		if tree, err = move.WorkingTree(ctx, wt); err != nil {
			return err
		}
		return snap.CheckTree(tree)
	})
	err := gw.Setup()
	return tree, err
}

// ReapDestination removes the move's destination by what the record holds: a
// sandbox through its cleanup identity, or the worktree a move back to local
// created and the branch tip it set.
func (r *MoveRecord) ReapDestination(ctx context.Context, title string) error {
	if r.Destination.BackendType != "local" {
		return ReapMoveDestination(ctx, title, r.Destination)
	}
	if err := removeMoveWorktree(title, r.Destination.Worktree); err != nil {
		return err
	}
	if w := r.Destination.Worktree; w != nil {
		return RestoreLocalMoveBranch(w.RepoPath, r.Branch)
	}
	return nil
}

// removeMoveWorktree removes a worktree a move created, through the worktree's
// own cleanup (hooks stopped first; the branch, not created by the move, kept).
func removeMoveWorktree(title string, w *GitWorktreeData) error {
	if w == nil {
		return nil
	}
	gw, err := git.NewGitWorktreeFromStorage(w.RepoPath, w.WorktreePath, title, w.BranchName, w.BaseCommitSHA, false, false)
	if err != nil {
		return err
	}
	_, err = gw.Cleanup()
	return err
}

// MoveLocalData is the row in a local destination's shape: the worktree the
// move created, the tmux session a local session of this title gets, no
// sandbox, and a fresh conversation.
func MoveLocalData(src InstanceData, w GitWorktreeData, rec *MoveRecord) InstanceData {
	d := src
	d.BackendType = "local"
	d.Program = moveDestinationProgram(src.Program)
	d.Worktree = w
	d.RuntimeCleanup = nil
	d.AgentConversation = nil
	d.RuntimeProgram, d.RuntimePID, d.RuntimeStartID = "", 0, 0
	d.TmuxName = tmux.NewTmuxSession(src.Title, d.Program).SanitizedName()
	d.Tabs = moveTabs(src.Tabs, d.TmuxName, nil)
	d.Move = cloneMoveRecord(rec)
	return d
}
