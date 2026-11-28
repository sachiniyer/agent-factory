package daemon

// The absent-root belonging scan's real-id half (#7926): a row that recorded
// a REAL RepoID whose root is determinately absent gets the same scan a
// derived-id row already had — the pre-#3358 sibling-worktree session keyed
// under the bare clone's PARENT-directory identity is invisible to every
// other gate, and the row used to deregister while it stayed live.
//
// The widening is reach, not a new scan: the recorded root must be
// DETERMINATELY absent before a real-id delete scans, so an ordinary
// present-root delete — or one whose root cannot even be observed in time —
// stays exactly as on master: no probe, no refusal, no latency (#7926
// review R1/R4). Inside it the scan vets only the identities the delete
// would LEAVE live — a session keyed under the row's own identity is the
// teardown loop's to archive or kill, never a suspect (#7957 review R1).
// And a session that can never name a repository gets a remedy that
// actually reaches it rather than a retry that cannot (#7919 item 6).
//
// These tests share the helpers in deleteproject_belonging_test.go
// (bareWorktreeFixture, liveSessionUnderIdentity, sessionUnderRoot,
// runningInstance, assertAbsentRowSurvives) and the same hermetic rules:
// temp AGENT_FACTORY_HOME, the in-process fake backend, no real daemon.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestAbsentRootRealIDDeleteRefusesWhileAPre3358SessionKeysUnderTheClonesParent
// pins the reported #7926 shape against a row that recorded its REAL RepoID:
// a session created before #3358 from a sibling worktree of the row's bare
// clone is keyed under the clone's PARENT-directory identity — the marker
// that proves the clone owned the root lives one level down, inside the
// bare clone the parent holds — and no gate read that, so the row
// deregistered while the session stayed live. Master's derived-id test
// covers the same shape for a legacy row; this row keeps its real identity
// and must refuse identically.
func TestAbsentRootRealIDDeleteRefusesWhileAPre3358SessionKeysUnderTheClonesParent(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	// The parent is a repository in its own right — the dotfiles checkout
	// the pre-#3358 report described — so its own common dir is provably
	// not the row's.
	if err := exec.Command("git", "init", parent).Run(); err != nil {
		t.Fatalf("git init %s: %v", parent, err)
	}
	bare, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	realID := project.RepoID
	if realID == "" || config.IsDerivedRepoID(realID) {
		t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
	}
	parentID := repoID(t, parent)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if recorded := onlyIdentityFor(t, project.ID); recorded != realID {
		t.Fatalf("fixture must keep the row's real identity %s, got %q", realID, recorded)
	}
	// The pre-#3358 row persisted the unrelated parent as BOTH the
	// workspace and the identity root (manager_create_legacy_bare.go).
	inst := runningInstance(t, "legacy-sibling", parent, parent)
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(parentID, "legacy-sibling")] = inst
	manager.mu.Unlock()

	// Both request forms that deregister the row reach the same refusal:
	// by path, and by the row's recorded identity.
	for _, req := range []DeleteProjectRequest{
		{RepoPath: worktree},
		{RepoID: realID},
	} {
		result, delErr := manager.DeleteProject(req)
		if delErr == nil {
			t.Fatalf("request %+v: the delete deregistered a real-id row while a pre-#3358 sibling-worktree session stayed live — the reported bug", req)
		}
		for _, want := range []string{"nothing was changed", "legacy-sibling", bare, "checkout marker"} {
			if !strings.Contains(delErr.Error(), want) {
				t.Fatalf("request %+v: the refusal must name %q: %v", req, want, delErr)
			}
		}
		// A row that recorded a real identity is not the record that
		// "predates af's repository identities" — the diagnosis names the
		// wrong era (#7926 review R7).
		if strings.Contains(delErr.Error(), "predates af's repository identities") {
			t.Fatalf("request %+v: a real-id row must not be told it predates repository identities: %v", req, delErr)
		}
		if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
			t.Fatalf("request %+v: a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
				req, len(result.Archived), len(result.Killed), result.Deregistered)
		}
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{realID, parentID}, [][2]string{{parentID, "legacy-sibling"}})
}

// TestAbsentRootRealIDDeleteTearsDownASessionKeyedUnderItsOwnBareIdentity
// pins the #7957-review regression the other way: the scan vets only
// identities the delete would leave live, and a session keyed under the
// row's OWN real identity is not one of them. For a linked-worktree
// registration the bare common dir's id IS the row's real RepoID, so the
// "sibling" session here is keyed under the deleted identity itself — the
// teardown loop archives or kills it exactly as on master, then the row
// deregisters. Refusing over it would be refusing the delete its own job.
func TestAbsentRootRealIDDeleteTearsDownASessionKeyedUnderItsOwnBareIdentity(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	bare, worktree, sibling := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	realID := project.RepoID
	if realID == "" || config.IsDerivedRepoID(realID) {
		t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
	}
	bareID := repoID(t, bare)
	if bareID != realID {
		t.Fatalf("a linked-worktree row's real identity is the bare common dir's — got real %q vs bare %q", realID, bareID)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	inst := liveSessionUnderIdentity(t, manager, realID, "sibling-session", sibling)

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr != nil {
		t.Fatalf("a session under the delete's own identity is the teardown loop's, never a suspect: %v", delErr)
	}
	if !result.Deregistered {
		t.Fatalf("the delete must deregister the row once its own-identity session is torn down")
	}
	// The sibling is an in-place session — archive cannot relocate an
	// external worktree — so its teardown lands in Killed, exactly as on
	// master.
	tornDown := false
	for _, s := range result.Killed {
		if s.ID == inst.ID {
			tornDown = true
		}
	}
	if !tornDown {
		t.Fatalf("the session under the deleted identity must be torn down by the delete: %+v", result)
	}
}

// TestAbsentRootRealIDDeleteTearsDownItsOwnSessionThenProceeds is the
// #7957 review's exact setup: a bare clone plus a registered linked
// workspace W, a live session of the project whose workspace is W itself,
// then W is removed. The delete proceeds as on master — the session is
// under the deleted identity, so the teardown loop removes it rather than
// the scan refusing over it — and the row comes off.
func TestAbsentRootRealIDDeleteTearsDownItsOwnSessionThenProceeds(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	bare, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	realID := project.RepoID
	if realID == "" || config.IsDerivedRepoID(realID) {
		t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
	}
	bareID := repoID(t, bare)
	if bareID != realID {
		t.Fatalf("a linked-worktree row's real identity is the bare common dir's — got real %q vs bare %q", realID, bareID)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// The session's workspace is the recorded root itself: the "removed
	// the checkout, now delete the project" flow the review describes.
	inst := liveSessionUnderIdentity(t, manager, realID, "own-session", worktree)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoID: realID})
	if delErr != nil {
		t.Fatalf("a live session of the project must be torn down, never refused over: %v", delErr)
	}
	if !result.Deregistered {
		t.Fatalf("the row must be deregistered")
	}
	tornDown := false
	for _, s := range result.Killed {
		if s.ID == inst.ID {
			tornDown = true
		}
	}
	if !tornDown {
		t.Fatalf("the project's own session must be torn down by the delete: %+v", result)
	}
}

// TestOrdinaryRealIDDeleteNeverRunsTheBelongingScan pins the boundary that
// makes the widening safe (#7926 review R1/R4): a real-id delete whose
// recorded root is PRESENT gets no absence probe, no new refusal and none
// of the scan's latency — a slow or spun-down mount must never make an
// ordinary delete refuse. The sibling session keys under the bare
// identity, which for a linked-worktree registration IS the row's own real
// id — exactly the session the scan would refuse over if it ran — so the
// hook never firing is what proves the scan stayed off while the ordinary
// path did its own teardown beside it.
func TestOrdinaryRealIDDeleteNeverRunsTheBelongingScan(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	bare, worktree, sibling := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	realID := project.RepoID
	if realID == "" || config.IsDerivedRepoID(realID) {
		t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
	}
	bareID := repoID(t, bare)
	if bareID != realID {
		t.Fatalf("a linked-worktree row's real identity is the bare common dir's — got real %q vs bare %q", realID, bareID)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	inst := liveSessionUnderIdentity(t, manager, bareID, "sibling-session", sibling)

	probed := false
	previousHook := probeRootBelongingHookForTest
	probeRootBelongingHookForTest = func(string) { probed = true }
	t.Cleanup(func() { probeRootBelongingHookForTest = previousHook })

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr != nil {
		t.Fatalf("an ordinary present-root real-id delete must stay as on master — no probe, no refusal: %v", delErr)
	}
	if probed {
		t.Fatalf("the belonging scan ran on an ordinary present-root delete — a slow or spun-down mount must never make one refuse")
	}
	if !result.Deregistered {
		t.Fatalf("the ordinary delete must deregister the row")
	}
	// The sibling sits under the deleted identity itself, so the ordinary
	// delete tears it down — killed, since an in-place worktree cannot be
	// archived — exactly as on master. Its teardown is the answer the scan
	// would have replaced with a refusal had it run.
	tornDown := false
	for _, s := range result.Killed {
		if s.ID == inst.ID {
			tornDown = true
		}
	}
	if !tornDown {
		t.Fatalf("the ordinary delete must still tear down the session under the deleted identity")
	}
}

// TestPresentRealIDDeleteProceedsWhenTheAbsenceProbeCannotAnswer pins the
// other half of the same gate's fail direction (#7957 review R4): for a
// real-id row the scan admits only a DETERMINATE absent answer — a stat
// error, or a bound that lapses on an unresponsive filesystem, selects
// master's own path: the ordinary delete that was never in question. The
// hook never firing is what proves the scan stayed off, and the delete's
// own teardown still runs beside it.
func TestPresentRealIDDeleteProceedsWhenTheAbsenceProbeCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func(<-chan struct{}) func(string) (bool, error)
	}{
		{"stat error", func(<-chan struct{}) func(string) (bool, error) {
			return func(string) (bool, error) { return false, errors.New("stat failed: i/o error") }
		}},
		{"bound lapses", func(block <-chan struct{}) func(string) (bool, error) {
			return func(string) (bool, error) { <-block; return false, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
			installOptionsRecordingBackend(t)
			parent := testguard.CanonicalTempDir(t)
			_, worktree, sibling := bareWorktreeFixture(t, parent)
			project := registerTestProject(t, worktree)
			realID := project.RepoID
			if realID == "" || config.IsDerivedRepoID(realID) {
				t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
			}
			manager, err := NewManager(config.DefaultConfig())
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			inst := liveSessionUnderIdentity(t, manager, realID, "sibling-session", sibling)

			probed := false
			previousHook := probeRootBelongingHookForTest
			probeRootBelongingHookForTest = func(string) { probed = true }
			t.Cleanup(func() { probeRootBelongingHookForTest = previousHook })

			// The gate's seam returns the non-answer: an outright error,
			// or a probe that never resolves inside a shrunken bound.
			block := make(chan struct{})
			t.Cleanup(func() { close(block) })
			previousProbe := recordRootAbsentProbe
			recordRootAbsentProbe = tc.probe(block)
			t.Cleanup(func() { recordRootAbsentProbe = previousProbe })
			previousTimeout := boundedRecordRootAbsentTimeout
			boundedRecordRootAbsentTimeout = 20 * time.Millisecond
			t.Cleanup(func() { boundedRecordRootAbsentTimeout = previousTimeout })

			result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
			if delErr != nil {
				t.Fatalf("a present-root real-id delete whose absence probe cannot answer must proceed exactly as on master: %v", delErr)
			}
			if probed {
				t.Fatalf("the belonging scan ran on a delete that never observed an absent root")
			}
			if !result.Deregistered {
				t.Fatalf("the ordinary delete must deregister the row")
			}
			tornDown := false
			for _, s := range result.Killed {
				if s.ID == inst.ID {
					tornDown = true
				}
			}
			if !tornDown {
				t.Fatalf("the ordinary delete must tear down the session under the deleted identity")
			}
		})
	}
}

// TestAbsentRootRealIDDeleteProceedsWhenNothingCouldBelong pins the
// proceed half: with the root determinately absent and no live session the
// scan cannot clear, a real-id delete deregisters exactly as it did on
// master — the scan adds a refusal only where belonging is unproven.
func TestAbsentRootRealIDDeleteProceedsWhenNothingCouldBelong(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	_, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	realID := project.RepoID
	if realID == "" || config.IsDerivedRepoID(realID) {
		t.Fatalf("the fixture must keep the row's real identity, got %q", realID)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// A session keyed under a repository that never hosted this row is
	// cleared by its own marker read, not skipped — the scan has to have
	// run to know that.
	otherParent := testguard.CanonicalTempDir(t)
	normal := filepath.Join(otherParent, "normal")
	seedRepoFixture(t, normal)
	normalID := repoID(t, normal)
	liveSessionUnderIdentity(t, manager, normalID, "other-session", normal)

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoID: realID})
	if delErr != nil {
		t.Fatalf("an absent-root real-id delete with nothing possibly-belonging must proceed: %v", delErr)
	}
	if !result.Deregistered {
		t.Fatalf("the row must be deregistered once no possibly-belonging session survives")
	}
	// The path form after the row is gone is the idempotent no-op a second
	// delete must be — no row, no sessions, nothing refused.
	if _, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree}); delErr != nil {
		t.Fatalf("the repeat delete over an already-deregistered row must be the clean no-op: %v", delErr)
	}
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(normalID, "other-session")]
	manager.mu.Unlock()
	if inst == nil || inst.GetStatus() != session.Running {
		t.Fatalf("the unrelated session must stay live through the delete")
	}
}

// TestAbsentRootDeleteStillRefusesAnUnreadableChild pins the fail-closed
// half of #7919 item 4 after its never-mintable skip was removed (#7957
// review R2): a child af cannot read stays in the sweep, because a child's
// current owner uid and mode cannot prove af never wrote a marker into it
// — chown, chmod, a group change or a uid-shifting restore all postdate
// af's write. The delete refuses, and the refusal names the offending
// entry's own path and what clears it.
func TestAbsentRootDeleteStillRefusesAnUnreadableChild(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root runner walks a mode-000 directory, so the unreadable shape cannot exist for it")
	}
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	_, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(worktree))
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	opaque := filepath.Join(parent, "opaque")
	fakeCommonDir(t, filepath.Join(opaque, "clone"), "")
	private := filepath.Join(opaque, "private")
	if err := os.MkdirAll(private, 0o755); err != nil {
		t.Fatalf("mkdir private: %v", err)
	}
	if err := os.Chmod(private, 0o000); err != nil {
		t.Fatalf("chmod private: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o755) })
	opaqueID := sessionUnderRoot(t, manager, "opaque-session", opaque)

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr == nil {
		t.Fatalf("a child af cannot read could still hold the row's marker — the delete must refuse")
	}
	// The refusal names the offending entry's own path and the remedy that
	// clears it — make it readable to the daemon user or move it out of
	// the parent, then delete again (#7957 review R2).
	for _, want := range []string{"nothing was changed", "opaque-session", "cannot describe", private, "unreadable entry"} {
		if !strings.Contains(delErr.Error(), want) {
			t.Fatalf("the refusal must name %q: %v", want, delErr)
		}
	}
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{derived}, [][2]string{{opaqueID, "opaque-session"}})
}

// TestAbsentRootDeleteNamesASettlingRemedyForAPreRootPathSession pins #7919
// item 6: a materialized session whose durable row predates af's
// repository-path recording can NEVER name its repository — no retry
// publishes one — so the refusal must name a surface that actually
// reaches it. The project-scoped surfaces do not: the web lists a session
// only under a project, and the TUI's project rail skips a row with no
// RepoPath. A bare `af sessions` command cannot be the remedy either —
// the CLI scopes a bare title to the current checkout's project, missing
// the session or hitting a same-titled one there (#7957 Codex). The
// surface that reaches it identity-safely is the TUI's own session list:
// it shows every session the daemon tracks and acts on the selected row
// by its stable id (#7957 review R3). The test then follows that surface
// — the same ID-addressed request the TUI sends — and a re-delete
// proceeds.
func TestAbsentRootDeleteNamesASettlingRemedyForAPreRootPathSession(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	_, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(worktree))
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// A pre-#1933 off-box row: a materialized session (it has a session
	// id) whose row never recorded a RepoPath, so no repository can ever
	// be named for it — and being remote it has no local worktree for
	// archive to relocate, so archive cannot act on it either. The
	// daemon keys a session under the repo file its durable row was
	// loaded from — for a worktree-less row, the path-derived rid its
	// own storage checkpoint resolves — so the fixture's map key and
	// storage identity agree the way a loaded row always has them
	// agree; keying them apart would make the checkpoint write a second
	// repo's file and the title stop resolving unscoped.
	offboxID := session.RepoIDForStoragePath("/remote/box-7/workspace")
	inst := runningInstance(t, "offbox-sandbox", "/remote/box-7/workspace", "")
	inst.PinStorageRepoID(offboxID)
	inst.SetBackend(fakeRemoteBackend{session.NewFakeBackend()})
	// Its durable row, filed under the same rid the daemon keys it by:
	// a materialized session is on disk — its pre-#1933 record just has
	// no RepoPath — and the remedy's storage delete removes exactly this
	// row.
	raw, err := json.Marshal([]session.InstanceData{inst.ToInstanceData()})
	if err != nil {
		t.Fatalf("marshal the offbox row: %v", err)
	}
	if err := config.SaveRepoInstances(offboxID, raw); err != nil {
		t.Fatalf("write the offbox row: %v", err)
	}
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(offboxID, "offbox-sandbox")] = inst
	manager.mu.Unlock()

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr == nil {
		t.Fatalf("a live session nothing can clear must refuse the delete")
	}
	for _, want := range []string{"nothing was changed", "offbox-sandbox", inst.ID, "predate af's repository paths", "session list", "by its own id"} {
		if !strings.Contains(delErr.Error(), want) {
			t.Fatalf("the refusal must name %q: %v", want, delErr)
		}
	}
	// The transient clause's remedy — "retry the delete once that
	// settles" — never settles for a session that can never name a
	// repository, so it must not be what this refusal advises.
	if strings.Contains(delErr.Error(), "retry the delete once that settles") {
		t.Fatalf("a session that can never name a repository must not get a remedy that never settles: %v", delErr)
	}
	// No printed `af sessions` command can reach it either: the CLI
	// scopes a bare title to the current checkout's project — missing
	// the session, or hitting a same-titled one there — and no --repo
	// scope can be named (#7957 Codex).
	if strings.Contains(delErr.Error(), "af sessions") {
		t.Fatalf("a bare `af sessions` command must not be the remedy for a session the CLI cannot scope to: %v", delErr)
	}
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{derived}, [][2]string{{offboxID, "offbox-sandbox"}})

	// Following the named surface must settle: the TUI's session list
	// acts on the row by its stable id — the ID-addressed kill request
	// the TUI itself sends — and the re-delete then proceeds.
	if _, killErr := manager.KillSession(KillSessionRequest{ID: inst.ID}); killErr != nil {
		t.Fatalf("the named surface must reach the session: %v", killErr)
	}
	result, delErr = manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr != nil {
		t.Fatalf("a re-delete after following the named remedy must proceed: %v", delErr)
	}
	if !result.Deregistered {
		t.Fatalf("the row must deregister once the unnameable session is removed")
	}
}
