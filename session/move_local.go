package session

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"github.com/sachiniyer/agent-factory/log"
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
	// Forced: they are af's own scratch refs, and a crash in an earlier move of
	// this session can have left them behind.
	if _, err := move.Git(repo, "fetch", "--no-tags", "--no-write-fetch-head", snap.BundlePath,
		"+"+branchRef+":"+move.FetchedHeadRef(key), "+"+snap.Ref+":"+move.SnapshotRef(key)); err != nil {
		return nil, fmt.Errorf("fetching the sandbox's bundle: %w", err)
	}
	before, _ := move.Git(repo, "rev-parse", "--verify", "--quiet", branchRef+"^{commit}")
	if before != "" && before != snap.Head {
		if _, err := move.Git(repo, "merge-base", "--is-ancestor", before, snap.Head); err != nil {
			if _, ahead := move.Git(repo, "merge-base", "--is-ancestor", snap.Head, before); ahead == nil {
				return nil, fmt.Errorf("the local branch %s (at %.12s) has commits the sandbox's (at %.12s) lacks; merge them into the sandbox's branch, or move the local branch back to %.12s, then move again", snap.Branch, before, snap.Head, snap.Head)
			}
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
	// Checked again now that it moved: a worktree that checked the branch out
	// since the plan would have its checkout moved under it.
	if wt, err := worktreeWithBranch(repo, "refs/heads/"+b.Name); err != nil || wt != "" {
		if uerr := undoBranchTip(repo, b); uerr != nil {
			return fmt.Errorf("the branch %s was checked out elsewhere while the move set it, and putting it back failed: %w", b.Name, uerr)
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("the branch %s was checked out in the worktree %s while the move set it; it was put back, and the move refused", b.Name, wt)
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
	cur, err := branchTip(repo, ref)
	if err != nil {
		return err // unknown is not "moved since": hold
	}
	if cur != b.Set {
		return nil
	}
	return undoBranchTip(repo, b)
}

// branchTip is ref's commit, or "" when it does not exist — rev-parse's exit 1
// under --quiet, exact to the ref (no "foo/bar" answering for "foo"); any other
// failure is an error, never read as absence.
func branchTip(repo, ref string) (string, error) {
	out, err := move.Git(repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", ref, err)
	}
	return out, nil
}

// undoBranchTip puts b's branch back from b.Set: deleted when the move created
// it, at b.Before otherwise.
func undoBranchTip(repo string, b *MoveBranchTip) error {
	ref := "refs/heads/" + b.Name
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
		var err error
		tree, err = snap.VerifyLocal(context.Background(), wt)
		if err != nil {
			return fmt.Errorf("laying the sandbox's work over the local worktree: %w", err)
		}
		return nil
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
	// The local agent goes first, and only a confirmed exit lets the rollback
	// go on: the sandbox's agent is relaunched next, and two must never run.
	if name := r.Destination.TmuxName; name != "" {
		wt := ""
		if r.Destination.Worktree != nil {
			wt = r.Destination.Worktree.WorktreePath
		}
		if err := stopMoveLocalAgent(title, name, r.Program, wt); err != nil {
			return fmt.Errorf("the local agent the move started could not be confirmed stopped: %w", err)
		}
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
	// Only the worktree the move made: git must list that path, on the move's
	// branch, as this repository's worktree. Anything else is left alone.
	listed, err := worktreeWithBranch(w.RepoPath, "refs/heads/"+w.BranchName)
	if err != nil {
		// Unknown is not "not ours": the move holds rather than leave a
		// worktree whose branch the rollback would then move under it.
		return fmt.Errorf("listing the repository's worktrees: %w", err)
	}
	if !samePath(listed, w.WorktreePath) {
		log.WarningLog.Printf("move: %q is not this repository's worktree on %s (git lists %q), so it is left as it is", w.WorktreePath, w.BranchName, listed)
		return nil
	}
	gw, err := git.NewGitWorktreeFromStorage(w.RepoPath, w.WorktreePath, title, w.BranchName, w.BaseCommitSHA, false, false)
	if err != nil {
		return err
	}
	_, err = gw.Cleanup()
	return err
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	ra, erra := filepath.EvalSymlinks(a)
	rb, errb := filepath.EvalSymlinks(b)
	return erra == nil && errb == nil && ra == rb
}

// stopMoveLocalAgent stops the local agent a move back started, by the tmux
// name the record holds, so it works after a restart too; a session that is
// gone needs no stop. A var for tests.
var stopMoveLocalAgent = func(title, tmuxName, program, worktree string) error {
	ts := restoreTmuxSession(tmuxName, program)
	if !ts.ExistsOrUnknown() {
		return nil
	}
	// The name is the title's, which another repository's session can share:
	// only a pane in the move's own worktree is the move's agent.
	cwd, err := ts.PaneCurrentPath()
	if err != nil {
		return err
	}
	if !within(cwd, worktree) {
		return fmt.Errorf("the tmux session %s is not in the move's worktree (its pane is in %s), so it was left running", tmuxName, cwd)
	}
	return confirmAgentStopped(title, ts, true, false)
}

// within reports whether p is dir or below it, through symlinks, including a
// path that no longer exists under a symlinked ancestor (macOS /var).
func within(p, dir string) bool {
	return pathutil.IsAtOrInside(pathutil.ResolveForCompare(p), pathutil.ResolveForCompare(dir))
}

// SetMoveLocalAgentStopForTest replaces how a rollback stops the local agent.
func SetMoveLocalAgentStopForTest(fn func(title, tmuxName string) error) func() {
	prev := stopMoveLocalAgent
	stopMoveLocalAgent = func(title, name, _, _ string) error { return fn(title, name) }
	return func() { stopMoveLocalAgent = prev }
}

// LocalTmuxName is the tmux session a local session titled title gets; the
// name follows the title alone.
func LocalTmuxName(title, program string) string {
	return tmux.NewTmuxSession(title, program).SanitizedName()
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
	d.TmuxName = LocalTmuxName(src.Title, src.Program)
	d.Tabs = moveTabs(src.Tabs, d.TmuxName, nil)
	d.Move = cloneMoveRecord(rec)
	return d
}

// RuntimeCleanupForMove is the row's off-box cleanup identity, as a move back to
// local records it for its source: what reaps the sandbox after a restart.
func (d InstanceData) RuntimeCleanupForMove() *RuntimeCleanupData { return d.runtimeCleanup.clone() }

// TeardownRemoteForMove releases a sandbox the session moved off: the row's own
// hook teardown (the synced account written back and released, delete_cmd), and
// on success the reset that revokes its callback credential.
// MoveBackTeardownRefusal is why i cannot move back from its sandbox, judged
// from the row's own cleanup record — the project's current hooks do not
// matter: the row must hold its sandbox's teardown, and the sandbox must be a
// provision_cmd one. A move there needs provision_cmd, and the way back covers
// the same sandboxes; a launch_cmd host may be pooled, where delete_cmd is a
// real risk.
func (i *Instance) MoveBackTeardownRefusal() error {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.moveBackTeardownRefusalLocked()
}

func (i *Instance) moveBackTeardownRefusalLocked() error {
	if i.runtimeTeardown == nil {
		return fmt.Errorf("af holds no way to delete its sandbox (the row records no delete_cmd for it), so a move back would leave the sandbox running")
	}
	var data *RuntimeCleanupData
	if provider, ok := i.backend.(runtimeCleanupProvider); ok {
		data = provider.runtimeCleanupData()
	}
	if data == nil || data.Hook == nil || !data.Hook.HasKnownHostsDir {
		return fmt.Errorf("its sandbox was not made by provision_cmd (a launch_cmd one, or a record too old to say), and a move back covers only provision_cmd sandboxes")
	}
	return nil
}

func (i *Instance) TeardownRemoteForMove() error {
	i.mu.RLock()
	teardown := i.runtimeTeardown
	i.mu.RUnlock()
	if teardown == nil {
		return fmt.Errorf("session %q holds no teardown for its sandbox", i.Title)
	}
	if err := teardown(); err != nil {
		return err
	}
	i.resetRemoteRuntime()
	return nil
}

// MoveBackIgnoredCap bounds how much of a sandbox-chosen list is ever
// printed: MoveSafeList shows this many entries before "and N more", so it
// is also the most a discard confirmation can list for consent.
const MoveBackIgnoredCap = 50

// MoveSafeList renders a list the sandbox chose for a terminal, a log or a
// reply: each entry quoted and escaped when it holds what must not reach a
// terminal (moveSafeName),
// at most MoveBackIgnoredCap of them, then how many more.
func MoveSafeList(items []string) string {
	shown := make([]string, 0, min(len(items), MoveBackIgnoredCap)+1)
	for _, p := range items[:min(len(items), MoveBackIgnoredCap)] {
		shown = append(shown, moveSafeName(p))
	}
	if more := len(items) - MoveBackIgnoredCap; more > 0 {
		shown = append(shown, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(shown, ", ")
}

// MoveBackRefusal is every reason the sandbox's workspace cannot move back
// as measured: a measurement that failed (unknown is not empty), stashes,
// anything outside the session's checkout (MoveBackBeyond: none of it moves,
// and the sandbox is deleted, and its absence refuses), and ignored
// files unless discarding them was asked for — and then, when admitted names
// the list that was confirmed, only those: an entry that appeared since is
// refused too, with the whole new list.
func MoveBackRefusal(f WorkspaceFacts, discard bool, admitted *WorkspaceFacts) error {
	var why []string
	if len(f.Unverified) > 0 {
		why = append(why, fmt.Sprintf("af could not measure %s in the sandbox, so it cannot say what the move would leave behind", MoveSafeList(f.Unverified)))
	}
	if !f.Exists {
		why = append(why, "the sandbox's workspace is gone")
	}
	if f.Stashes > 0 {
		why = append(why, fmt.Sprintf("the sandbox holds %d stash entr(ies), which do not move; apply or drop them first", f.Stashes))
	}
	// Everything outside the session's checkout: --discard-ignored never
	// covers it.
	why = append(why, moveBackBeyondRefusals(f.Beyond)...)
	lost := f.Ignored
	if discard && admitted != nil {
		lost = slices.DeleteFunc(slices.Clone(f.Ignored), func(p string) bool { return slices.Contains(admitted.Ignored, p) })
	}
	switch {
	case len(lost) > 0 && !discard:
		why = append(why, fmt.Sprintf("ignored files would be lost with the sandbox: %s; copy them out, or pass --discard-ignored", MoveSafeList(lost)))
	case len(lost) > 0 && admitted != nil:
		// Discarding covers only the list that was confirmed: a file that
		// appeared since refuses, and the refusal shows the whole new list.
		why = append(why, fmt.Sprintf("the sandbox's ignored files changed since they were confirmed (new: %s); they are now: %s", MoveSafeList(lost), MoveSafeList(f.Ignored)))
	}
	if len(why) == 0 {
		return nil
	}
	return errors.New(strings.Join(why, "; "))
}
