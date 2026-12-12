package session

import (
	"errors"
	"fmt"
	"os"
	"path"

	"github.com/sachiniyer/agent-factory/session/git"
)

// `af sessions kill --forget-record` (#8265): the owner-decided escape hatch
// for rows af cannot otherwise kill. It drops af's session record — the
// instance row, tombstone, and the kill-retry/needs-operator bookkeeping —
// and NOTHING on disk: no delete, no move, no `git worktree remove`, no
// branch deletion, no registration change.
//
// The flag is deliberately NOT a lazy kill: it serves only rows whose kill
// cannot succeed, and this file holds the eligibility verdict — the
// classification of what the row's ordinary kill would do, asked WITHOUT
// deleting anything, from inside the kill's own operation fence. The verdict
// is not a parallel rule: it mirrors prepareKillTeardown's arm selection and
// ghostCleanup's modes so "the kill refuses on identity" is decided by the
// kill's own probes — verdict functions in session/git run the same bounded
// reads and return the same identity sentinels the teardown surfaces.

// ForgetKillVerdict is the eligibility classification for `kill
// --forget-record`.
type ForgetKillVerdict int

const (
	// ForgetKillEligible — the row is one af cannot otherwise kill: it
	// carries the durable needs-operator mark, its kill refuses on worktree
	// identity, or it is lost/dead. Its record may be dropped.
	ForgetKillEligible ForgetKillVerdict = iota
	// ForgetKillKillable — an ordinary `af sessions kill` settles the row:
	// it is live, or its cleanup proceeds (including rows whose kill keeps
	// the workspace and drops only the record, which is already the forget
	// contract). The flag refuses so it never becomes a lazy kill.
	ForgetKillKillable
	// ForgetKillUnproven — the verdict probes could not answer: af can prove
	// neither that the kill settles nor that it refuses on identity. The
	// flag refuses; the detail names what could not be established.
	ForgetKillUnproven
)

// ForgetKillVerdict classifies this instance for `kill --forget-record` —
// the materialized half of the verdict. For a row the daemon could not load
// into an Instance (a ghost), use ForgetKillVerdictData.
func (i *Instance) ForgetKillVerdict() (verdict ForgetKillVerdict, detail, occupant string) {
	i.mu.RLock()
	gw := i.gitWorktree
	archived := i.liveness == LiveArchived
	startupUnknown := i.startupStateUnknown || i.offBoxSwapInFlight != nil
	worktreeMissing := i.worktreeMissing
	liveness := i.liveness
	caps := i.capabilitiesLocked()
	i.mu.RUnlock()

	if mark := i.KillNeedsOperator(); mark != nil {
		return ForgetKillEligible, mark.Refusal, mark.Occupant
	}
	data := i.ToInstanceData()
	if !data.UserKilled {
		switch liveness {
		case LiveLost, LiveDead:
			return ForgetKillEligible, "the session is lost/dead — af cannot otherwise kill it", ""
		case LiveArchived:
			// An off-box archived row (docker/ssh/sandbox/hook) materializes
			// WITHOUT a daemon-side worktree — its gw is nil and its kill
			// drops the record through the backend's own teardown, not the
			// identity-refusing worktree probes this flag exists for. The
			// same holds for a local row whose record names no af-owned
			// worktree: its kill settles the record. Refusing as killable
			// keeps the flag from becoming a lazy kill (#8286 Codex).
			if gw == nil || gw.IsExternalWorktree() || gw.GetRepoPath() == "" || caps.Workspace != WorkspaceLocalWorktree {
				return ForgetKillKillable, "this session can be killed normally — use `af sessions kill`", ""
			}
			return forgetArchivedVerdict(gw.GetWorktreePath(), gw.GetRepoPath(), &data)
		default:
			return ForgetKillKillable, "the session is live — use `af sessions kill`", ""
		}
	}
	return forgetTombstonedVerdict(gw, caps, archived, startupUnknown, worktreeMissing, &data)
}

// ForgetKillVerdictData is the ghost half of the verdict: the classification
// for a persisted row with no live instance, mirroring ghostCleanup's mode
// selection (manager_persist_ghost.go) the way ForgetKillVerdict mirrors
// prepareKillTeardown.
func ForgetKillVerdictData(data *InstanceData) (verdict ForgetKillVerdict, detail, occupant string) {
	if data.PruneIntent != nil {
		// A durable prune intent is a deletion already committed mid-flight —
		// the rename may have moved the worktree to TombstonePath, so the
		// verdict cannot prove what the record's paths even name, and dropping
		// the record strands the intent permanently. The ghost path has no
		// instance fence (killPruneFence no-ops on nil) to catch this; the
		// verdict itself must (#8286 review P2-3).
		return ForgetKillUnproven, "a prune of this archive is in flight — finish or retry it with `af sessions prune --apply`", ""
	}
	if mark := data.KillNeedsOperator; mark != nil {
		return ForgetKillEligible, mark.Refusal, mark.Occupant
	}
	if !data.UserKilled {
		switch liveness := livenessFromData(*data); liveness {
		case LiveLost, LiveDead:
			return ForgetKillEligible, "the session is lost/dead — af cannot otherwise kill it", ""
		case LiveArchived:
			// An off-box or otherwise worktree-less archived row (a
			// docker/ssh/sandbox/hook session records no local worktree) has
			// a kill that settles the record through the backend's own
			// teardown — never the identity refusal this flag serves.
			if data.Worktree.RepoPath == "" || data.Worktree.WorktreePath == "" || data.Worktree.ExternalWorktree {
				return ForgetKillKillable, "the record names no af-owned local worktree — its kill settles without a cleanup; use `af sessions kill`", ""
			}
			return forgetArchivedVerdict(data.Worktree.WorktreePath, data.Worktree.RepoPath, data)
		default:
			return ForgetKillKillable, "the session is live — use `af sessions kill`", ""
		}
	}
	// The tombstoned ghost mirrors ghostCleanup: an unremovable record
	// settles the kill immediately; an unresolved relocation recovery owns
	// the row (its own repair path, not identity); an archived row takes the
	// registered-only identity checks; anything else takes the ordinary
	// cleanup's registration arbitration.
	if data.Worktree.RepoPath == "" || data.Worktree.WorktreePath == "" || data.Worktree.ExternalWorktree {
		return ForgetKillKillable, "the record names no af-owned local worktree — its kill settles without a cleanup", ""
	}
	if data.Worktree.RelocationRecovery != nil {
		return ForgetKillUnproven, "the row carries an unresolved worktree relocation recovery — its kill owns that path, not the identity refusal this flag serves", ""
	}
	if data.Status == Archived {
		return forgetArchivedVerdict(data.Worktree.WorktreePath, data.Worktree.RepoPath, data)
	}
	return forgetListingVerdict(data.Worktree.RepoPath, data.Worktree.WorktreePath)
}

// forgetTombstonedVerdict mirrors prepareKillTeardown's arm selection for a
// kill-tombstoned row: the next explicit kill re-enters it, so the verdict
// asks each arm's question with the teardown's own probes.
func forgetTombstonedVerdict(gw *git.GitWorktree, caps Capabilities, archived, startupUnknown, worktreeMissing bool, data *InstanceData) (verdict ForgetKillVerdict, detail, occupant string) {
	if gw == nil {
		// No local worktree handle (remote/hook row, or a reaped row): the
		// worktree half of teardown is a no-op, so the kill's outcome rides
		// on teardown af cannot prove from here. For a runtime on another
		// machine the operator's word decides it (#8339).
		return forgetOffBoxTombstoned(data)
	}
	if startupUnknown {
		// keepWorkspace: the kill drops the record and leaves the workspace
		// untouched — already the forget contract, so a plain kill serves it.
		return ForgetKillKillable, "the row's workspace was never proven af's — its kill already leaves it in place and drops only the record; use `af sessions kill`", ""
	}
	if gw.CleanupRetryPending() {
		return ForgetKillUnproven, "the kill cleanup previously stalled mid-removal — restart the daemon to retry the kill from the persisted record", ""
	}
	_, _, unresolved := gw.RelocationSnapshot()
	if unresolved {
		return ForgetKillUnproven, "the row carries an unresolved worktree relocation recovery — its kill owns that path, not the identity refusal this flag serves", ""
	}
	local := !gw.IsExternalWorktree() && gw.GetRepoPath() != "" && caps.Workspace == WorkspaceLocalWorktree
	if archived && local {
		// The recheckOrigin arm — identity only applies while the origin is
		// present; a gone origin answers unknown at the boundary itself.
		return forgetArchivedVerdict(gw.GetWorktreePath(), gw.GetRepoPath(), data)
	}
	if local && (worktreeMissing || gw.AbsentStallSettled() || worktreeAbsentAtEntry(gw.GetWorktreePath())) {
		// The armed recheckMissing arm: any occupant at the path refuses
		// identity; a conclusive ENOENT lets the registered-only cleanup
		// settle; a probe that cannot answer proves nothing.
		info, statErr := git.BoundedLstat(gw.GetWorktreePath())
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			return ForgetKillKillable, "the recorded worktree path is absent — its kill settles the record", ""
		case statErr != nil:
			return ForgetKillUnproven, fmt.Sprintf("the worktree's state at %s could not be established: %v", gw.GetWorktreePath(), statErr), ""
		default:
			kind := "a directory"
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				kind = "a symlink"
			case !info.IsDir():
				kind = "a file"
			}
			return ForgetKillEligible, fmt.Sprintf(
				"the session's worktree was deleted outside af, and %s has since appeared at %s — af has not verified it and will not delete it",
				kind, gw.GetWorktreePath()), kind
		}
	}
	return forgetListingVerdict(gw.GetRepoPath(), gw.GetWorktreePath())
}

// forgetArchivedVerdict classifies an archived row's record-free kill: the
// registered-only cleanup's identity verdict, which is the same question for
// a materialized row's recheckOrigin arm and a ghost's archivedRecordFree
// arm. branchName falls back across the two fields the record carries.
func forgetArchivedVerdict(worktreePath, repoPath string, data *InstanceData) (verdict ForgetKillVerdict, detail, occupant string) {
	branch := data.Worktree.BranchName
	if branch == "" {
		branch = data.Branch
	}
	err := git.ArchivedCleanupRefusal(repoPath, worktreePath, branch, data.ArchiveNonce)
	switch {
	case err == nil:
		return ForgetKillKillable, "this session can be killed normally — use `af sessions kill`", ""
	case git.IsWorktreeIdentityMismatch(err):
		return ForgetKillEligible, err.Error(), git.WorktreeIdentityOccupant(err)
	default:
		return ForgetKillUnproven, err.Error(), ""
	}
}

// forgetListingVerdict classifies a tombstoned row's ordinary cleanup: the
// registration probe and listing-miss arbitration Cleanup() runs at its
// deletion boundary.
func forgetListingVerdict(repoPath, worktreePath string) (verdict ForgetKillVerdict, detail, occupant string) {
	err := git.TombstonedCleanupRefusal(repoPath, worktreePath)
	switch {
	case err == nil:
		return ForgetKillKillable, "this session can be killed normally — use `af sessions kill`", ""
	case git.IsWorktreeIdentityMismatch(err):
		return ForgetKillEligible, err.Error(), git.WorktreeIdentityOccupant(err)
	default:
		return ForgetKillUnproven, err.Error(), ""
	}
}

// ForgetRecordWorkspace resolves where --forget-record reports the workspace
// lives, in the placement vocabulary (Host names the box, Location the
// directory on it, Backend the runtime type).
//
// For a LOCAL row the workspace is on this filesystem: the recorded worktree
// path first — the workspace the verdict weighed — then the record's other
// path fields, the same precedence sessionDisplayPath keeps.
//
// For an OFF-BOX row (ssh, sandbox, docker, hook) the workspace never lived
// here: Path names the daemon's LOCAL project checkout, and reporting it —
// or probing it for an occupant — would mislead the "inspect and remove by
// hand" the note asks for (#8286 Codex). The remote location is resolved
// from the record's own cleanup metadata — the live placement projection
// first (ToInstanceData already derives it from the staged handle), then the
// preserved-archive dir, then the persisted runtime cleanup handle — and the
// host is named so the operator knows which box to inspect. When nothing on
// the record names the workspace (a docker container's filesystem, a hook
// row), Location stays empty rather than substitute a local path.
func ForgetRecordWorkspace(data InstanceData) *PlacementData {
	if !isSandboxBackendType(data.BackendType) {
		for _, p := range []string{data.Worktree.WorktreePath, data.Path, data.Worktree.RepoPath} {
			if p != "" {
				return &PlacementData{Kind: PlacementLocal, Location: p}
			}
		}
		return &PlacementData{Kind: PlacementLocal}
	}
	// A live-projected placement answers only when it carries a location —
	// one that has just the host (a docker row's container filesystem) adds
	// nothing the cleanup metadata below cannot still name.
	if p := data.Placement; p != nil && p.Remote() && p.Location != "" {
		return clonePlacement(p)
	}
	host, location := data.Host, ""
	if w := data.ArchivedWorkspace; w != nil {
		if w.Host != "" {
			host = w.Host
		}
		if w.Dir != "" {
			location = path.Join(w.Dir, sshWorkspaceSubdir)
		}
	}
	if location == "" {
		if rc := data.cleanupRecord(); rc != nil {
			switch {
			case rc.SSH != nil && rc.SSH.SessionDir != "":
				location = path.Join(rc.SSH.SessionDir, sshWorkspaceSubdir)
				if rc.SSH.HostName != "" {
					host = rc.SSH.HostName
				} else if host == "" {
					host = rc.SSH.DialAddress
				}
			case rc.Sandbox != nil && rc.Sandbox.SessionDir != "":
				location = path.Join(rc.Sandbox.SessionDir, sshWorkspaceSubdir)
			case rc.Hook != nil && rc.Hook.SessionDir != "":
				location = path.Join(rc.Hook.SessionDir, sshWorkspaceSubdir)
				if rc.Hook.Host != "" {
					host = rc.Hook.Host
				}
			}
		}
	}
	return &PlacementData{
		Kind:     PlacementRemote,
		Host:     host,
		Backend:  data.BackendType,
		Location: location,
	}
}
