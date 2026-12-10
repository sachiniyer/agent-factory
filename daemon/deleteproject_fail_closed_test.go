package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestProvisionalDeleteRefusesWhileSessionsMayKeyUnderAnUncomputableIdentity
// pins #7829's final rule (PR #7853 review, third round): a legacy row whose
// recorded root is present but no longer a git checkout is UNDELETABLE — it
// refuses rather than deregisters. A recorded root that was a linked worktree
// of a BARE repository keyed its sessions under the bare common directory's
// id — an identity neither the derived id nor the recorded path's hash can
// recompute — and git's worktree ledger is lossy enough (a routine `git
// worktree prune` erases it) that no scan can establish which live sessions
// still belong to the root. So the delete refuses at target resolution with
// the root named and both remedies, before any gate or durable write, on
// either request form — and this session stays live to prove the refusal
// genuinely changed nothing.
func TestProvisionalDeleteRefusesWhileSessionsMayKeyUnderAnUncomputableIdentity(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	seed := filepath.Join(parent, "seed")
	if err := exec.Command("git", "init", seed).Run(); err != nil {
		t.Fatalf("git init seed: %v", err)
	}
	for _, args := range [][]string{
		{"-C", seed, "config", "user.email", "t@t"},
		{"-C", seed, "config", "user.name", "t"},
		{"-C", seed, "commit", "--allow-empty", "-m", "init"},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	bare := filepath.Join(parent, "bare.git")
	if err := exec.Command("git", "clone", "--bare", seed, bare).Run(); err != nil {
		t.Fatalf("git clone --bare: %v", err)
	}
	worktree := filepath.Join(parent, "wt")
	if err := exec.Command("git", "-C", bare, "worktree", "add", worktree).Run(); err != nil {
		t.Fatalf("git worktree add: %v", err)
	}
	project := registerTestProject(t, worktree)
	// The recorded root is the linked worktree, but every session is keyed
	// under the BARE common directory — the identity the recorded path can no
	// longer recompute once .git is gone.
	bareID := repoID(t, bare)
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(worktree))
	clearRecordedRepoID(t, project.ID)
	// The linked worktree's .git entry is a FILE pointing into the bare
	// common dir; removing it leaves a present directory that resolves to
	// nothing.
	if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
		t.Fatalf("remove worktree .git file: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}
	// A live session keyed under the bare repo's id — exactly how a session
	// created while the worktree resolved is filed — with its workspace at
	// the recorded root.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "bare-session", Path: worktree, RepoIdentityPath: bare, Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(bareID, "bare-session")] = inst
	manager.mu.Unlock()

	// The durable removals must not run: the refusal claims nothing
	// was changed, so it must precede the durable mutation.
	mutated := false
	deleteProjectPreMutationHookForTest = func() error { mutated = true; return nil }
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	// Both forms must refuse: the path selector, and the derived RepoID the
	// record is filed under (#7829 R5 — it names the same row).
	for _, req := range []DeleteProjectRequest{
		{RepoPath: worktree},
		{RepoID: derived},
	} {
		result, delErr := manager.DeleteProject(req)
		if err = delErr; err == nil {
			t.Fatalf("a legacy row whose recorded root is present but no longer a git checkout must refuse, not deregister (req %+v)", req)
		}
		for _, want := range []string{"nothing was changed", worktree, "no longer a git checkout", "restore the checkout's git metadata", "remove the directory"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal must name %q (req %+v): %v", want, req, err)
			}
		}
		if mutated {
			t.Fatalf("the refusal must precede the durable removals — it claims nothing was changed (req %+v)", req)
		}
		if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
			t.Fatalf("a refused delete must archive, kill and deregister nothing (req %+v): archived=%d killed=%d deregistered=%v",
				req, len(result.Archived), len(result.Killed), result.Deregistered)
		}
	}
	// The live session keyed under the uncomputable identity must survive —
	// the stranded gate cannot see it, so only the path evidence kept it.
	manager.mu.Lock()
	live := manager.instances[daemonInstanceKey(bareID, "bare-session")]
	manager.mu.Unlock()
	if live == nil || live.GetStatus() != session.Running {
		t.Fatalf("the live session under the bare identity must survive the refused delete")
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the registry row must survive the refused delete: %v", statErr)
	}
}

// TestStaleDerivedIDDoesNotSelectARowWhoseRootResolvesAgain pins the boundary
// the derived-id match must hold (PR #7853 review R5 setup A, R13): the
// invented namespace exists for roots that cannot answer. Once the recorded
// root resolves again the row has a knowable real identity, and honoring the
// stale derived id would deregister the row while the durable removal skips
// the record's path — which a resolving checkout does not own under its path
// hash — leaving the registration behind so the project returns on the next
// start. The request stays the no-op it was before the derived match existed:
// the row answers to its real id and its recorded path, not to this selector.
//
// The row must stay unreconciled THROUGH startup, which is why the recorded
// root is present-but-not-git while NewManager runs its startup identity
// reconciliation — project_identity.go re-attributes a resolving root into the
// row's RepoID before the fixture can exercise the selector. The checkout is
// restored only after startup, without the marker proof reconciliation needs —
// exactly how production reaches the stale selector: .git returns before the
// row's RepoID is backfilled.
func TestStaleDerivedIDDoesNotSelectARowWhoseRootResolvesAgain(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(repoPath))
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(filepath.Join(repoPath, ".git")); err != nil {
		t.Fatalf("remove .git so startup cannot reconcile the row: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}
	// The checkout reappears now that startup is over: a fresh .git with no
	// checkout marker, so nothing backfills the row's identity — the derived
	// id it was filed under is simply stale.
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("restore the checkout after startup: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("the restore carries no marker proof, so the row must still be unreconciled, got %q", recorded)
	}
	if root, selErr := registeredProjectRootForRepoID(derived); selErr != nil || root != "" {
		t.Fatalf("a resolving root must not answer to a stale derived id, got root=%q err=%v", root, selErr)
	}
	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoID: derived})
	if err = delErr; err != nil {
		t.Fatalf("the stale derived id must remain the idempotent no-op it was, not an error: %v", err)
	}
	if result.Deregistered || len(result.Archived) != 0 || len(result.Killed) != 0 {
		t.Fatalf("a selector that names an identity the row no longer is must change nothing: deregistered=%v archived=%d killed=%d",
			result.Deregistered, len(result.Archived), len(result.Killed))
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the row must survive a delete that names an identity it no longer is: %v", statErr)
	}
}

// TestProvisionalDeleteRefusesWhileASessionKeysUnderAnIdentityItsPathsCannotReach
// pins the hardest present-but-not-git shape (PR #7853 review R6): the
// recorded root's own .git is gone, and the bare repository it was a linked
// worktree of still names it in worktrees/*/gitdir — evidence a routine `git
// worktree prune` erases, which is why the branch refuses rather than
// trusting any ownership scan. A session created from a SIBLING worktree of
// that bare repo carries none of the recorded root in its paths, so nothing
// af can read proves it belongs — and the delete refuses anyway, because
// nothing can prove it does not.
func TestProvisionalDeleteRefusesWhileASessionKeysUnderAnIdentityItsPathsCannotReach(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	seed := filepath.Join(parent, "seed")
	if err := exec.Command("git", "init", seed).Run(); err != nil {
		t.Fatalf("git init seed: %v", err)
	}
	for _, args := range [][]string{
		{"-C", seed, "config", "user.email", "t@t"},
		{"-C", seed, "config", "user.name", "t"},
		{"-C", seed, "commit", "--allow-empty", "-m", "init"},
	} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	bare := filepath.Join(parent, "bare.git")
	if err := exec.Command("git", "clone", "--bare", seed, bare).Run(); err != nil {
		t.Fatalf("git clone --bare: %v", err)
	}
	worktree := filepath.Join(parent, "wt")
	sibling := filepath.Join(parent, "wt2")
	for _, wt := range []string{worktree, sibling} {
		if err := exec.Command("git", "-C", bare, "worktree", "add", "--detach", wt).Run(); err != nil {
			t.Fatalf("git worktree add %s: %v", wt, err)
		}
	}
	project := registerTestProject(t, worktree)
	bareID := repoID(t, bare)
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(worktree))
	clearRecordedRepoID(t, project.ID)
	// The recorded root loses its .git file; the sibling stays a real worktree,
	// and the bare repo's worktrees/<wt>/gitdir still names <root>/.git.
	if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
		t.Fatalf("remove worktree .git file: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}
	// The session's own paths sit BESIDE the recorded root: its workspace is
	// the sibling worktree, its identity path the bare common dir. Nothing it
	// records touches the root — the bare repo's worktree records do.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "sibling-session", Path: sibling, RepoIdentityPath: bare, Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(bareID, "sibling-session")] = inst
	manager.mu.Unlock()

	mutated := false
	deleteProjectPreMutationHookForTest = func() error { mutated = true; return nil }
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	for _, req := range []DeleteProjectRequest{
		{RepoPath: worktree},
		{RepoID: derived},
	} {
		result, delErr := manager.DeleteProject(req)
		if err = delErr; err == nil {
			t.Fatalf("a legacy row whose recorded root is present but no longer a git checkout must refuse, not deregister (req %+v)", req)
		}
		for _, want := range []string{"nothing was changed", worktree, "no longer a git checkout", "restore the checkout's git metadata", "remove the directory"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal must name %q (req %+v): %v", want, req, err)
			}
		}
		if mutated {
			t.Fatalf("the refusal must precede the durable removals — it claims nothing was changed (req %+v)", req)
		}
		if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
			t.Fatalf("a refused delete must archive, kill and deregister nothing (req %+v): archived=%d killed=%d deregistered=%v",
				req, len(result.Archived), len(result.Killed), result.Deregistered)
		}
	}
	manager.mu.Lock()
	live := manager.instances[daemonInstanceKey(bareID, "sibling-session")]
	manager.mu.Unlock()
	if live == nil || live.GetStatus() != session.Running {
		t.Fatalf("the live session under the bare identity must survive the refused delete")
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the registry row must survive the refused delete: %v", statErr)
	}
}

// TestProvisionalDeleteDoesNotBlameAnEnclosingWorkspaceSession pins the
// absent branch's restored master behavior (PR #7853 review R7/R9): an
// enclosing workspace is a bigger project, not the recorded root's owner. An
// absent legacy row beneath a live dotfiles checkout must delete as it did on
// master — a session whose paths merely contain the recorded root was never
// evidence it belonged to it.
func TestProvisionalDeleteDoesNotBlameAnEnclosingWorkspaceSession(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	container := filepath.Join(testguard.CanonicalTempDir(t), "dotfiles")
	repoPath := filepath.Join(container, "old")
	if err := exec.Command("git", "init", container).Run(); err != nil {
		t.Fatalf("git init container: %v", err)
	}
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init old: %v", err)
	}
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	containerID := repoID(t, container)
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// A live session of the ENCLOSING repository — the dotfiles repo rooted at
	// the container — whose workspace contains the absent recorded root.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "dotfiles-session", Path: container, RepoIdentityPath: filepath.Join(container, ".git"), Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(containerID, "dotfiles-session")] = inst
	manager.mu.Unlock()

	result, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath})
	if err != nil {
		t.Fatalf("a session whose workspace merely contains the recorded root must not refuse the delete — master completed it: %v", err)
	}
	if !result.Deregistered {
		t.Fatalf("the absent row must deregister exactly as on master")
	}
	manager.mu.Lock()
	live := manager.instances[daemonInstanceKey(containerID, "dotfiles-session")]
	manager.mu.Unlock()
	if live == nil || live.GetStatus() != session.Running {
		t.Fatalf("the enclosing repo's session must stay live — it was never this project's")
	}
}
