package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// TestDeleteBySymlinkSpelledPathFindsTheRecord pins #3530 review id 3918120745.
//
// A delete request may spell an unavailable checkout through a symlinked
// ancestor while the record stores what registration resolved. Comparing those
// lexically misses the record, so the delete invents an identity, reports
// success, and leaves the real id's sessions and the durable registration
// untouched.
func TestDeleteBySymlinkSpelledPathFindsTheRecord(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	base := testguard.CanonicalTempDir(t)
	real := filepath.Join(base, "real")
	link := filepath.Join(base, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	repoPath := filepath.Join(real, "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	realID := repoID(t, repoPath)
	if project.RepoID != realID {
		t.Fatalf("fixture must record the resolved identity, got %q", project.RepoID)
	}
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}

	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	spelled := filepath.Join(link, "repo")
	result, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: spelled})
	if err != nil {
		t.Fatalf("DeleteProject by a symlink-spelled recorded path: %v", err)
	}
	if result.RepoID != realID {
		t.Fatalf("the delete invented %s for a path that names the record at %s: it reports success while the project's sessions and registration are untouched", result.RepoID, project.Root)
	}
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr == nil {
		t.Fatalf("and the durable record must be removed")
	}
}

// TestDeleteBySymlinkSpelledPathFindsALegacyRecord pins #3530 review id
// 3918379019 — the same symlink match, for a row that has recorded no identity
// yet.
//
// Such a row was skipped before it could be matched, so the delete fell through
// to an id invented from the REQUEST's spelling. DeregisterProject cannot
// reconcile that with the stored one — two missing paths cannot be SameFile —
// so the durable registration survives a delete that reported success.
func TestDeleteBySymlinkSpelledPathFindsALegacyRecord(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	base := testguard.CanonicalTempDir(t)
	real := filepath.Join(base, "real")
	link := filepath.Join(base, "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	repoPath := filepath.Join(real, "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	// A record written before Project.RepoID existed.
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}

	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	spelled := filepath.Join(link, "repo")
	result, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: spelled})
	if err != nil {
		t.Fatalf("DeleteProject by a symlink-spelled recorded path: %v", err)
	}
	if want := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(repoPath)); result.RepoID != want {
		t.Fatalf("a legacy row's provisional identity must come from its STORED root: got %s, want %s", result.RepoID, want)
	}
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr == nil {
		t.Fatalf("the durable record survived a delete that reported success")
	}
}

// TestProvisionalDeleteRefusesWhileSessionsRemainUnderTheOldHash pins #3530
// review id 3918535480.
//
// A provisional identity reaches nothing, which is the design — but the row it
// would still deregister may have live sessions filed under the historical hash
// of its recorded path. Deregistering while archiving nothing leaves them
// orphaned behind a success, and which project that hash names cannot be
// established from here.
func TestProvisionalDeleteRefusesWhileSessionsRemainUnderTheOldHash(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	// A repository with no enclosing one, so a removed checkout resolves to
	// nothing rather than upward into a parent.
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)
	historical := config.RepoIDFromRoot(filepath.Clean(repoPath))

	// The checkout disappears BEFORE the daemon starts, which is what leaves
	// the row unreconciled: a path that resolves at startup is backfilled
	// there and then, and the state this finding is about never arises.
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}
	// A live session filed under the identity the recorded path used to have,
	// which is how every session created before the upgrade is keyed.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "left-behind", Path: repoPath, Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(historical, "left-behind")] = inst
	manager.mu.Unlock()

	_, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath})
	err = delErr
	if err == nil {
		t.Fatalf("a delete that can archive nothing must not deregister the row out from under live sessions")
	}
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("the refusal must state that nothing was mutated: %v", err)
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("and the record must survive it: %v", statErr)
	}
}

// TestProvisionalDeleteRefusesForAnUnprovableLegacyRowPresentPath pins the
// silent-no-op the d-<hex> namespace created (#3530, #3638, #7829). A
// path-form delete that matches a legacy row (RepoID == "") whose recorded
// root is PRESENT but provably no longer a git checkout (.git removed) used
// to drop repoPath in the claimant scan, arming the target with only the
// invented d-<hex> id — so the delete returned a zero-count SUCCESS while
// the project's live sessions (keyed under the recorded path's historical
// hex hash) survived stranded behind it.
//
// The final rule (PR #7853 review, third round) makes this branch
// undeletable rather than routing it through the stranded gate: git's
// worktree ledger is too lossy for any scan to prove which identity the row
// was filed under, so the delete refuses at target resolution — before any
// session gate or durable write — with the root named and both remedies.
// The live session under the historical identity stays live to prove the
// refusal changed nothing.
func TestProvisionalDeleteRefusesForAnUnprovableLegacyRowPresentPath(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	historical := config.RepoIDFromRoot(filepath.Clean(repoPath))
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(repoPath))
	if derived == historical || !config.IsDerivedRepoID(derived) {
		t.Fatalf("fixture needs disjoint derived/historical identities, got derived=%s historical=%s", derived, historical)
	}
	clearRecordedRepoID(t, project.ID)
	// .git removed BEFORE NewManager so the row is never reconciled at boot: a
	// present, non-git directory is exactly the shape reconciliation cannot
	// upgrade, so the legacy row persists.
	if err := os.RemoveAll(filepath.Join(repoPath, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}
	// A live session keyed under the identity the recorded path used to have —
	// how every session created before the checkout broke is keyed.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "left-behind", Path: repoPath, Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(historical, "left-behind")] = inst
	manager.mu.Unlock()

	// The durable root_agents sweep must not run: the refusal claims nothing
	// was changed, so it must precede the durable mutation.
	mutated := false
	deleteProjectPreMutationHookForTest = func() error { mutated = true; return nil }
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath})
	if err = delErr; err == nil {
		t.Fatalf("a legacy row whose recorded root is present but no longer a git checkout must refuse rather than deregister behind a silent success")
	}
	for _, want := range []string{"nothing was changed", repoPath, "no longer a git checkout", "restore the checkout's git metadata", "remove the directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal must name %q: %v", want, err)
		}
	}
	if mutated {
		t.Fatalf("the refusal must precede the durable root_agents sweep — it claims nothing was changed")
	}
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	// The live session keyed under the historical identity must survive (not
	// torn down) — the derived id the buggy delete targeted can never key it.
	manager.mu.Lock()
	live := manager.instances[daemonInstanceKey(historical, "left-behind")]
	manager.mu.Unlock()
	if live == nil || live.GetStatus() != session.Running {
		t.Fatalf("the live session under the historical identity must survive the refused delete")
	}
	// The durable registry row must survive — the refusal changed nothing.
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the registry row must survive the refused delete: %v", statErr)
	}
}

// TestProvisionalDeleteRefusesAnUnprovableLegacyRowPresentPathWithNoLiveSessions
// is the no-sessions half of the same frame, and it is the #7829 bug itself:
// a sessionless legacy row whose recorded root is present but no longer a git
// checkout. Master's buggy delete reported a zero-count success while the row
// and its opt-in survived; the intermediate fix swept and deregistered them.
// The third review's stop rule makes the branch undeletable instead — no
// scan can prove which identity the row was filed under once .git is gone —
// so even with nothing live the delete refuses at target resolution, naming
// the root and both remedies, and the row and opt-in stay exactly as they
// were. The row becomes deletable again the two ways the refusal says: its
// git metadata returns, or the directory is removed and it deletes as absent.
func TestProvisionalDeleteRefusesAnUnprovableLegacyRowPresentPathWithNoLiveSessions(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	historical := config.RepoIDFromRoot(filepath.Clean(repoPath))
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(repoPath))
	if derived == historical || !config.IsDerivedRepoID(derived) {
		t.Fatalf("fixture needs disjoint derived/historical identities, got derived=%s historical=%s", derived, historical)
	}
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(filepath.Join(repoPath, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != "" {
		t.Fatalf("fixture must keep the row unreconciled, got %q", recorded)
	}

	mutated := false
	deleteProjectPreMutationHookForTest = func() error { mutated = true; return nil }
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	for _, req := range []DeleteProjectRequest{
		{RepoPath: repoPath},
		{RepoID: derived},
	} {
		result, delErr := manager.DeleteProject(req)
		if err = delErr; err == nil {
			t.Fatalf("a sessionless legacy row whose recorded root is present but no longer a git checkout must refuse, not report a silent success (req %+v)", req)
		}
		for _, want := range []string{"nothing was changed", repoPath, "no longer a git checkout", "restore the checkout's git metadata", "remove the directory"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal must name %q (req %+v): %v", want, req, err)
			}
		}
		if mutated {
			t.Fatalf("the refusal must precede the durable root_agents sweep — it claims nothing was changed (req %+v)", req)
		}
		if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
			t.Fatalf("a refused delete must archive, kill and deregister nothing (req %+v)", req)
		}
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the registry record must survive the refused delete: %v", statErr)
	}
}

// TestProvisionalDeleteFencesTheHistoricalIdentity pins #3530 review id
// 3919194996. The historical-session preflight and the fence installation used
// to be separate acquisitions of m.mu, and the fence went on the provisional id
// alone — so a checkout reappearing in between let a create reserve under the
// historical id and commit after the registry row was removed.
func TestProvisionalDeleteFencesTheHistoricalIdentity(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)
	historical := config.RepoIDFromRoot(filepath.Clean(repoPath))
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	provisional := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(repoPath))

	// Observed while the delete runs — the pre-mutation hook is the one call
	// that happens with the fences installed.
	fencedMidDelete := map[string]bool{}
	deleteProjectPreMutationHookForTest = func() error {
		manager.mu.Lock()
		for id := range manager.projectDeletes {
			fencedMidDelete[id] = true
		}
		manager.mu.Unlock()
		return nil
	}
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	if _, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath}); err != nil {
		t.Fatalf("DeleteProject by the recorded path: %v", err)
	}
	if !fencedMidDelete[provisional] || !fencedMidDelete[historical] {
		t.Fatalf("a provisional delete must fence the historical identity too, or a create can reserve under it and commit after the row is gone; fenced %v", fencedMidDelete)
	}
	manager.mu.Lock()
	left := len(manager.projectDeletes)
	manager.mu.Unlock()
	if left != 0 {
		t.Fatalf("and it must remove exactly the fences it installed; %d left behind", left)
	}
}

// TestDeleteRefusesAnOperationalGitFailure pins #3530 review id 3919346198.
// A live checkout whose metadata git will not read exits normally, and reading
// that as "unresolved" sent the delete into the registry fallback — where it
// would archive and suppress a STALE row's project instead of the checkout the
// user selected.
func TestDeleteRefusesAnOperationalGitFailure(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// git COMPLETES with an operational failure for this path: a verdict about
	// the subprocess, not about the repository.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath(git): %v", err)
	}
	binDir := t.TempDir()
	shim := "#!/bin/sh\ncase \" $* \" in\n  *\"" + repoPath + "\"*) echo 'fatal: detected dubious ownership in repository' >&2; exit 128 ;;\nesac\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err = manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath})
	if err == nil {
		t.Fatalf("git failing to read a live checkout is not evidence that the path is unresolved; the delete must refuse rather than fall back to a registry row")
	}
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("the refusal must state that nothing was mutated: %v", err)
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("nor may the record be removed: %v", statErr)
	}
}

// TestUnregisteredMissingProjectDeletesByItsHistoricalID pins #3530 review id
// 3919346222 — a regression this change introduced.
//
// The picker names an unregistered project whose root no longer resolves by the
// historical hash of that path and sends both selectors. Normalization invents
// d-H for it, and rejecting H against d-H made the row undeletable, where
// master (which used the same value for both) deleted it.
func TestUnregisteredMissingProjectDeletesByItsHistoricalID(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	gone := filepath.Join(testguard.CanonicalTempDir(t), "removed-repo")
	historical := config.RepoIDFromRoot(filepath.Clean(gone))
	// Nothing names the project but the selectors the picker sent — the
	// not-yet-cloned shape it also shows under the historical hash.
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	result, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: gone, RepoID: historical})
	if err != nil {
		t.Fatalf("the picker's own id and path for an unregistered missing project must still delete it: %v", err)
	}
	if result.RepoID != historical {
		t.Fatalf("and under the identity the user is looking at: got %s, want %s", result.RepoID, historical)
	}
}

// TestAbsentPathDeletesEvenWhenGitCannotRun pins #3530 review id 3919749878.
//
// Absence is independent evidence: a path that provably holds nothing cannot be
// hiding a checkout, whichever way git failed. Asking the unanswered-probe
// question first made a sessionless missing project undeletable for as long as
// the git executable was unavailable.
func TestAbsentPathDeletesEvenWhenGitCannotRun(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	realID := repoID(t, repoPath)
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Every git from here on dies on a signal: nothing it is asked is answered.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath(git): %v", err)
	}
	binDir := t.TempDir()
	shim := "#!/bin/sh\nkill -9 $$\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	result, err := manager.DeleteProject(DeleteProjectRequest{RepoPath: repoPath})
	if err != nil {
		t.Fatalf("a provably absent path is evidence in its own right; the delete must proceed on the record's identity: %v", err)
	}
	if result.RepoID != realID {
		t.Fatalf("and under the identity the record wrote down: got %s, want %s", result.RepoID, realID)
	}
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr == nil {
		t.Fatalf("and the durable record must be removed")
	}
}

// TestReconciliationDuringADeleteStillDeregisters pins #3530 review id
// 3919900658.
//
// The selectors are resolved BEFORE the delete's fence, because they run Git
// probes and #3361 forbids holding taskTargetMu while one waits on a stalled
// mount. A reconciliation landing in that window writes an identity onto a row
// this delete had already failed to find — permanently — so without a second
// look the delete archives and suppresses the identity while the row brings the
// project back on the next start.
func TestReconciliationDuringADeleteStillDeregisters(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := setupControlRepo(t)
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)
	realID := repoID(t, repoPath)

	hidden := repoPath + ".hidden"
	if err := os.Rename(repoPath, hidden); err != nil {
		t.Fatalf("hide repo dir: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// With the row still filed under its provisional identity, a delete by the
	// REAL one finds no root.
	if root, err := registeredProjectRootForRepoID(realID); err != nil || root != "" {
		t.Fatalf("fixture must start with no row answering to %s, got %q (%v)", realID, root, err)
	}

	// The healer reconciles the row while the delete is in flight — after its
	// selectors resolved, after its fence went in.
	reconciled := false
	deleteProjectPreDeregisterHookForTest = func() {
		if reconciled {
			return
		}
		reconciled = true
		if _, err := config.ReconcileProjectRepoID(project.ID, realID, nil); err != nil {
			t.Fatalf("reconcile mid-delete: %v", err)
		}
	}
	t.Cleanup(func() { deleteProjectPreDeregisterHookForTest = nil })

	if _, err := manager.DeleteProject(DeleteProjectRequest{RepoID: realID}); err != nil {
		t.Fatalf("DeleteProject by the real identity: %v", err)
	}
	if !reconciled {
		t.Fatalf("fixture never reached the window, so it pins nothing")
	}
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr == nil {
		t.Fatalf("the row gained this delete's identity while it ran, so the delete must take it too — otherwise the project returns on the next start with its sessions archived")
	}
}

// TestBoundedRecordRootAbsentDeclinesRatherThanWedge pins #3530 review id
// 3919996261. The observation runs while DeleteProject holds taskTargetMu, so a
// recorded root on an unresponsive mount must cost a bounded wait rather than
// every task-target update and archive queueing behind a stat.
func TestBoundedRecordRootAbsentDeclinesRatherThanWedge(t *testing.T) {
	previousTimeout := boundedRecordRootAbsentTimeout
	boundedRecordRootAbsentTimeout = 20 * time.Millisecond
	previousProbe := recordRootAbsentProbe
	t.Cleanup(func() {
		boundedRecordRootAbsentTimeout = previousTimeout
		recordRootAbsentProbe = previousProbe
	})

	// An observation that never returns, which is what an unresponsive mount
	// gives: the syscall cannot be cancelled, so only the WAIT can be bounded.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	recordRootAbsentProbe = func(string) (bool, error) {
		<-release
		return true, nil
	}

	start := time.Now()
	absent, err := boundedRecordRootAbsent("/any/recorded/root")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("a bounded observation reports, it does not fail: %v", err)
	}
	if absent {
		t.Fatalf("an observation that did not answer must report NOT absent, which declines the removal")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("the wait must be bounded, took %s — that is taskTargetMu held behind a mount", elapsed)
	}

	// And when it answers, the answer is used.
	recordRootAbsentProbe = func(string) (bool, error) { return true, nil }
	if absent, err := boundedRecordRootAbsent("/any/recorded/root"); err != nil || !absent {
		t.Fatalf("an answered observation must pass through: absent=%v err=%v", absent, err)
	}
}

// TestDeleteByIdentityRefusesAnUnattributableLegacyRecord pins #3363's third
// window — the one #3638 left open because the linkage it added is not
// retroactive.
//
// #3638 writes the identity a project resolved to onto its record, so an absent
// recorded path is addressed through what the record wrote down. A record from
// BEFORE that field has nothing written down: it is addressed by an invented
// id, which by construction matches nothing — including a delete arriving from
// the other side, naming the REAL identity that project's sessions were keyed
// under when they were created. That delete located no record, archived the
// sessions, swept the opt-in and reported success, while the durable
// registration survived to bring the project back on the next start.
//
// Silent partial success is the failure mode in every window of this issue, so
// this one becomes a refusal that names the path and what is live under the
// identity.
func TestDeleteByIdentityRefusesAnUnattributableLegacyRecord(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	repoPath := filepath.Join(parent, "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	realID := repoID(t, repoPath)
	clearRecordedRepoID(t, project.ID)

	// A SECOND record of the same vintage, somewhere else entirely. A legacy
	// record is ambiguous only about the identity its own recorded path would
	// have been keyed under; this one must not be named, or every unrelated
	// stale record in the registry becomes a delete blocker.
	otherPath := filepath.Join(parent, "other")
	if err := exec.Command("git", "init", otherPath).Run(); err != nil {
		t.Fatalf("git init other: %v", err)
	}
	other := registerTestProject(t, otherPath)
	clearRecordedRepoID(t, other.ID)

	// Both checkouts go away before the daemon starts, so nothing backfills
	// either record: this is the shape of every project registered before
	// #3638 whose path stopped resolving, seen after the next restart.
	for _, gone := range []string{repoPath, otherPath} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatalf("remove the checkout %s: %v", gone, err)
		}
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if root, err := registeredProjectRootForRepoID(realID); err != nil || root != "" {
		t.Fatalf("fixture must leave the real identity with no record answering to it, got %q (%v)", root, err)
	}

	// A session still keyed under the identity it was created with: the restart
	// that emptied the in-memory alias did not re-key it. In place, like the
	// always-on root this window is usually about, so the delete TEARS IT DOWN
	// rather than archiving — the teardown succeeds, and success is exactly what
	// makes the surviving registration silent.
	inst, err := session.NewInstance(session.InstanceOptions{Title: "left-behind", Path: repoPath, Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	gw, err := sessiongit.NewGitWorktreeFromStorage(repoPath, repoPath, "left-behind", "af/left-behind", "", true, false)
	if err != nil {
		t.Fatalf("NewGitWorktreeFromStorage: %v", err)
	}
	inst.SetGitWorktreeForTest(gw)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	seedDiskInstanceWithID(t, realID, inst.ID, "left-behind", repoPath)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(realID, "left-behind")] = inst
	manager.mu.Unlock()

	mutated := false
	deleteProjectPreMutationHookForTest = func() error { mutated = true; return nil }
	t.Cleanup(func() { deleteProjectPreMutationHookForTest = nil })

	_, err = manager.DeleteProject(DeleteProjectRequest{RepoID: realID})
	if err == nil {
		t.Fatalf("a delete that removes live sessions while it can locate no record for them must refuse, not report success")
	}
	for _, want := range []string{"nothing was changed", repoPath, "left-behind", project.ID} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal must name %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), otherPath) || strings.Contains(err.Error(), other.ID) {
		t.Fatalf("and must name only the record whose recorded path this identity would have come from: %v", err)
	}
	if mutated {
		t.Fatalf("the refusal must precede the durable root_agents sweep — it claims nothing was changed")
	}
	manager.mu.Lock()
	live := manager.instances[daemonInstanceKey(realID, "left-behind")]
	manager.mu.Unlock()
	if live == nil || live.GetStatus() != session.Running {
		t.Fatalf("nor tear down the session it named")
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("and the record it could not attribute must survive: %v", statErr)
	}
}

// TestAnUnattributableRecordWithoutLiveSessionsStillDeletes is the other half
// of the boundary above: the ambiguity is only worth refusing over when
// something would be destroyed by acting on it.
//
// With no session under the identity, the delete removes nothing that the
// surviving record could strand, so it stays the idempotent no-op #3638 made
// it. Refusing here instead would make an upgraded, sessionless project
// undeletable by identity for no gain — and it is the state
// TestReconciliationDuringADeleteStillDeregisters drives through, where a
// reconciliation landing mid-delete is what lets the row be taken after all.
func TestAnUnattributableRecordWithoutLiveSessionsStillDeletes(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	realID := repoID(t, repoPath)
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := manager.DeleteProject(DeleteProjectRequest{RepoID: realID}); err != nil {
		t.Fatalf("with nothing live under the identity there is nothing to strand, so the delete must stay a no-op: %v", err)
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr != nil {
		t.Fatalf("the unattributable record is still not this delete's to take: %v", statErr)
	}
}

// TestARecordedIdentityAnswersADeleteByIdentity is the remedy the refusal
// names, and the reason it is a refusal rather than a permanent block: a record
// that HAS been seen to resolve carries the identity, so the same delete finds
// it and takes it.
func TestARecordedIdentityAnswersADeleteByIdentity(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	repoPath := filepath.Join(testguard.CanonicalTempDir(t), "repo")
	if err := exec.Command("git", "init", repoPath).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	project := registerTestProject(t, repoPath)
	realID := repoID(t, repoPath)
	if recorded := onlyIdentityFor(t, project.ID); recorded != realID {
		t.Fatalf("registration must record the identity it resolved, got %q want %s", recorded, realID)
	}
	if err := os.RemoveAll(repoPath); err != nil {
		t.Fatalf("remove the checkout: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	result, err := manager.DeleteProject(DeleteProjectRequest{RepoID: realID})
	if err != nil {
		t.Fatalf("a record carrying this identity answers the delete: %v", err)
	}
	if !result.Deregistered {
		t.Fatalf("and its durable registration must go with it")
	}
	dir, dirErr := config.ProjectRegistryDir()
	if dirErr != nil {
		t.Fatalf("ProjectRegistryDir: %v", dirErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, project.ID)); statErr == nil {
		t.Fatalf("the record survived a delete that reported removing it")
	}
}
