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
// review R1/R4). And inside the sweep, a directory af could never have
// written a marker into no longer holds the whole root unproven (#7919 item
// 4), while a session that can never name a repository gets a remedy that
// settles rather than a retry that cannot (#7919 item 6).
//
// These tests share the helpers in deleteproject_belonging_test.go
// (bareWorktreeFixture, liveSessionUnderIdentity, sessionUnderRoot,
// runningInstance, assertAbsentRowSurvives) and the same hermetic rules:
// temp AGENT_FACTORY_HOME, the in-process fake backend, no real daemon.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// clearRecordedCheckoutID rewrites a record without its checkout id, which
// is the shape every record written before checkout markers carries — the
// row a vacuous probe must never "disprove" (#7919).
func clearRecordedCheckoutID(t *testing.T, projectID string) {
	t.Helper()
	dir, err := config.ProjectRegistryDir()
	if err != nil {
		t.Fatalf("ProjectRegistryDir: %v", err)
	}
	path := filepath.Join(dir, projectID, "project.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("parse record: %v", err)
	}
	delete(record, "checkout_id")
	record["schema_version"] = 1
	out, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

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

// TestAbsentRootRealIDDeleteRefusesWhileASiblingKeysUnderTheBareIdentity is
// the post-#3358 twin of the same row: the sibling worktree's session keys
// under the bare identity itself, where the row's marker lives at the
// root. Real-id rows reach the scan exactly as derived rows do.
func TestAbsentRootRealIDDeleteRefusesWhileASiblingKeysUnderTheBareIdentity(t *testing.T) {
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
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	inst := liveSessionUnderIdentity(t, manager, bareID, "sibling-session", sibling)

	for _, req := range []DeleteProjectRequest{
		{RepoPath: worktree},
		{RepoID: realID},
	} {
		result, delErr := manager.DeleteProject(req)
		if delErr == nil {
			t.Fatalf("request %+v: the delete deregistered a real-id row while a sibling-worktree session stayed live", req)
		}
		for _, want := range []string{"nothing was changed", "sibling-session", bare, "checkout marker", inst.ID} {
			if !strings.Contains(delErr.Error(), want) {
				t.Fatalf("request %+v: the refusal must name %q: %v", req, want, delErr)
			}
		}
		if strings.Contains(delErr.Error(), "predates af's repository identities") {
			t.Fatalf("request %+v: a real-id row must not be told it predates repository identities: %v", req, delErr)
		}
		if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
			t.Fatalf("request %+v: a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
				req, len(result.Archived), len(result.Killed), result.Deregistered)
		}
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{realID, bareID}, [][2]string{{bareID, "sibling-session"}})
}

// TestOrdinaryRealIDDeleteNeverRunsTheBelongingScan pins the boundary that
// makes the widening safe (#7926 review R1/R4): a real-id delete whose
// recorded root is PRESENT gets no absence probe, no new refusal and none
// of the scan's latency — a slow or spun-down mount must never make an
// ordinary delete refuse. The sibling session under the bare identity is
// exactly the session the scan would refuse over if it ran; asserting the
// delete still reports Deregistered beside it names the gap #7813 already
// owns for present-root deletes — this test must stay green on master AND
// with the widening, which is the point of the property.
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
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	liveSessionUnderIdentity(t, manager, bareID, "sibling-session", sibling)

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
	// The sibling stays live beside the deregistered row: a present-root
	// delete only tears down sessions under the deleted identity, which is
	// the known gap #7813 owns — never something this scan may newly
	// "fix" by refusing.
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(bareID, "sibling-session")]
	manager.mu.Unlock()
	if inst == nil || inst.GetStatus() != session.Running {
		t.Fatalf("the sibling must stay live through the ordinary delete (#7813)")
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

// TestAbsentRootDeleteIgnoresAChildAFCouldNeverMintInto pins #7919 item 4:
// a child directory af could NEVER have written a marker into — owned by a
// different uid than the daemon and not even traversable, the shape a
// container drops beside the clone as a mode-000 pgdata/ — must not hold
// the whole identity root unproven. On master the sweep kept it, its
// marker-directory read failed, and the delete refused over a directory
// nothing af wrote could ever have occupied. The foreign owner is the load-
// bearing half: af cannot chown a directory foreign on this box, so the
// owner seam is what lets the test name the case.
func TestAbsentRootDeleteIgnoresAChildAFCouldNeverMintInto(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	_, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)
	clearRecordedRepoID(t, project.ID)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// The session's identity root holds a readable bare-shaped child that
	// provably carries no marker, and beside it a directory af could never
	// have written into — foreign-owned and unwalkable, the mode-000
	// pgdata/ a container leaves. One unreadable stranger's child must not
	// hold the whole root unproven.
	stranger := filepath.Join(parent, "stranger")
	fakeCommonDir(t, filepath.Join(stranger, "clone"), "")
	pgdata := filepath.Join(stranger, "pgdata")
	if err := os.MkdirAll(pgdata, 0o755); err != nil {
		t.Fatalf("mkdir pgdata: %v", err)
	}
	if err := os.Chmod(pgdata, 0o000); err != nil {
		t.Fatalf("chmod pgdata: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(pgdata, 0o755) })
	strangerID := sessionUnderRoot(t, manager, "stranger-session", stranger)

	previous := childOwnerUID
	childOwnerUID = func(dir string) (uint32, bool) {
		if dir == pgdata {
			return 65534, true // nobody — a container's uid
		}
		return previous(dir)
	}
	t.Cleanup(func() { childOwnerUID = previous })

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr != nil {
		t.Fatalf("a child af could never have minted a marker into must not make the root unproven: %v", delErr)
	}
	if !result.Deregistered {
		t.Fatalf("the delete must deregister the row once the only unreadable child is one af never owned")
	}
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(strangerID, "stranger-session")]
	manager.mu.Unlock()
	if inst == nil || inst.GetStatus() != session.Running {
		t.Fatalf("the stranger session must stay live through the delete")
	}
}

// TestAbsentRootDeleteStillRefusesAnUnreadableAFOwnedChild pins the other
// half of the same line: a child af's OWN uid cannot read stays in the
// sweep — af could once have written a marker into it, so its unproven
// read refuses the delete rather than trusting absence. This is the
// mutation pin for narrowing the skip past foreign-owned children.
func TestAbsentRootDeleteStillRefusesAnUnreadableAFOwnedChild(t *testing.T) {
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
		t.Fatalf("an af-owned child af cannot read could still hold the row's marker — the delete must refuse")
	}
	for _, want := range []string{"nothing was changed", "opaque-session", "cannot describe", "unreadable entry"} {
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

// TestAbsentRootDeleteStillSweepsAForeignOwnedChildAfCanRead pins the
// second condition in the skip: a foreign-owned child af can still
// TRAVERSE is not "never mintable" — the mode-0711 bare clone a sudo
// checkout leaves lets af name every marker path inside it, so it stays
// in the sweep and its marker read decides. Skipping on read permission
// alone — R_OK instead of X_OK — is the Codex P1 shape: it would drop a
// real owner whose marker is fully reachable by name.
func TestAbsentRootDeleteStillSweepsAForeignOwnedChildAfCanRead(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	bare, worktree, _ := bareWorktreeFixture(t, parent)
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

	// The identity root's child is traverse-only and foreign-owned — af
	// can name every path inside it but cannot list it — and it holds the
	// row's own marker, so keeping it in the sweep is what refuses the
	// delete.
	stranger := filepath.Join(parent, "stranger")
	checkoutID := markerCheckoutID(t, bare)
	clone := filepath.Join(stranger, "clone")
	fakeCommonDir(t, clone, checkoutID)
	if err := os.Chmod(clone, 0o711); err != nil {
		t.Fatalf("chmod clone: %v", err)
	}
	strangerID := sessionUnderRoot(t, manager, "stranger-session", stranger)

	previous := childOwnerUID
	childOwnerUID = func(dir string) (uint32, bool) {
		if dir == clone {
			return 65534, true
		}
		return previous(dir)
	}
	t.Cleanup(func() { childOwnerUID = previous })

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr == nil {
		t.Fatalf("a readable foreign-owned child holding the row's marker is a real owner — the delete must refuse")
	}
	for _, want := range []string{"nothing was changed", "stranger-session", "checkout marker"} {
		if !strings.Contains(delErr.Error(), want) {
			t.Fatalf("the refusal must name %q: %v", want, delErr)
		}
	}
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{derived}, [][2]string{{strangerID, "stranger-session"}})
}

// TestAbsentRootDeleteNamesASettlingRemedyForAPreRootPathSession pins #7919
// item 6: a materialized session whose durable row predates af's
// repository-path recording can NEVER name its repository — no retry
// publishes one — so a refusal that tells the user "retry the delete once
// that settles" describes a remedy that never settles. The session gets the
// remedy that resolves it instead: archive it, or stop and remove it where
// archive cannot act.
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
	// be named for it. Its daemon key is whatever identity the row
	// hashed — any non-empty one reaches the scan.
	offboxID := config.RepoIDFromRoot(filepath.Clean("/remote/box-7"))
	inst := runningInstance(t, "offbox-sandbox", "/remote/box-7/workspace", "")
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(offboxID, "offbox-sandbox")] = inst
	manager.mu.Unlock()

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr == nil {
		t.Fatalf("a live session nothing can clear must refuse the delete")
	}
	for _, want := range []string{"nothing was changed", "offbox-sandbox", inst.ID, "predate af's repository paths", "archive"} {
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
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{derived}, [][2]string{{offboxID, "offbox-sandbox"}})
}

// TestHealProbeStaysInconclusiveForARowWithNoCheckoutID pins the third
// false-refusal cause named on #7919: a row recorded before checkout ids
// has no marker to compare, and `exists && id == ""` is always false — so
// any checkout a probe resolved at the recorded path "disproved" the row,
// and every delete that read that probe treated a vacuous observation as
// proof. The probe's only honest verdict for such a row is inconclusive.
func TestHealProbeStaysInconclusiveForARowWithNoCheckoutID(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installOptionsRecordingBackend(t)
	parent := testguard.CanonicalTempDir(t)
	_, worktree, _ := bareWorktreeFixture(t, parent)
	project := registerTestProject(t, worktree)

	probe := &rootReattributionProbe{done: make(chan struct{})}
	runRootReattributionProbe(probe, unresolvedProjectRecord{
		root:      worktree,
		projectID: project.ID,
		// checkoutID empty — the pre-marker record.
	})
	verified, disproven := probeProvedItsCheckout(probe)
	if verified || disproven {
		t.Fatalf("an empty-checkout-id record can neither be verified nor disproven — the marker read is vacuous: verified=%v disproven=%v", verified, disproven)
	}
	if !probe.inconclusive() {
		t.Fatalf("inconclusive is the only honest verdict a probe can give a marker-less record")
	}
	if probe.candidate.Load() != nil {
		t.Fatalf("no candidate may publish off a verdict the probe could not reach")
	}

	// The delete path must read that probe the same way: install it as the
	// row's settled observation, give the row a plain directory at its
	// recorded root, and the #7829 refusal — restore-or-remove, not a
	// release — is what answers.
	derived := config.DerivedRepoIDForUnresolvedRoot(filepath.Clean(worktree))
	clearRecordedRepoID(t, project.ID)
	clearRecordedCheckoutID(t, project.ID)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatalf("remove the recorded root: %v", err)
	}
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("materialize the plain dir: %v", err)
	}
	manager, err := NewManager(config.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	manager.mu.Lock()
	manager.rootHealProbes[derived] = probe
	manager.mu.Unlock()

	result, delErr := manager.DeleteProject(DeleteProjectRequest{RepoPath: worktree})
	if delErr == nil {
		t.Fatalf("a probe that could not disprove the row must not release the delete")
	}
	for _, want := range []string{"nothing was changed", worktree, "no longer a git checkout", "restore the checkout's git metadata"} {
		if !strings.Contains(delErr.Error(), want) {
			t.Fatalf("the #7829 refusal must name %q: %v", want, delErr)
		}
	}
	if len(result.Archived) != 0 || len(result.Killed) != 0 || result.Deregistered {
		t.Fatalf("a refused delete must archive, kill and deregister nothing: archived=%d killed=%d deregistered=%v",
			len(result.Archived), len(result.Killed), result.Deregistered)
	}
	assertAbsentRowSurvives(t, manager, project.ID, []string{derived}, nil)
}
