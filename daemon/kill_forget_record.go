package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
)

// `af sessions kill --forget-record` (#8265): the owner-decided escape hatch
// for rows af cannot otherwise kill. It drops af's session record — the
// instance row, tombstone, and the kill-retry/needs-operator bookkeeping —
// and NOTHING on disk: no delete, no move, no `git worktree remove`, no
// branch deletion, no registration change. What stays is the user's to
// inspect and remove by hand.
//
// The flag is deliberately NOT a lazy kill: the eligibility verdict
// (session.ForgetKillVerdict) refuses a row an ordinary `af sessions kill`
// settles, and refuses again whenever af can prove neither "the kill settles"
// nor "the kill refuses on identity". The verdict runs INSIDE the kill's own
// fence — the killsInFlight claim, the per-session op-lock, and the
// pending-prune fence — so the row the operator was shown cannot change
// between the verdict and the record drop.

// forgetRecordNote is the left-in-place note the response carries, in text
// and in JSON — the whole contract of the flag stated once.
const forgetRecordNote = "left in place — inspect and remove by hand"

// ForgetSessionRecord implements the ForgetSessionRecord verb (#8265). Same
// resolution and the same exclusive-admission prelude as
// killSessionRequestedBy, then the verdict, then the record drop. It returns
// the resolved stable identity and the ForgetRecordInfo the response carries;
// a refusal returns a nil info.
func (m *Manager) ForgetSessionRecord(req ForgetSessionRecordRequest) (session.InstanceData, *ForgetRecordInfo, error) {
	instance, repoID, title, resolvedID, data, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil && req.ID != "" && errors.Is(err, errSessionNotFound) {
		// The in-memory id arm cannot reach a ghost row, and the
		// unmaterializable rows are --forget-record's main case: fall back to
		// the on-disk scan by stable id, which is still authoritative — a
		// stale id names no other session.
		instance, repoID, title, resolvedID, data, err = m.resolveSessionDataByStableID(req.ID, req.RepoID)
	}
	if err != nil {
		return session.InstanceData{}, nil, err
	}
	m.info().Printf("ForgetSessionRecord requested for session %q (id %s, repo %s)", title, resolvedID, repoID)
	resolved := session.InstanceData{ID: resolvedID, Title: title}
	targetID := killTargetStableID(instance, data)

	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	if _, busy := m.killsInFlight[key]; busy {
		m.mu.Unlock()
		return session.InstanceData{}, nil, fmt.Errorf("kill already in progress for session %q", title)
	}
	m.killsInFlight[key] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.killsInFlight, key)
		delete(m.killRetries, key)
		m.mu.Unlock()
	}()
	if instance == nil && data != nil && m.ghostCleanupStallActive(key, targetID) {
		return session.InstanceData{}, nil, fmt.Errorf(
			"kill --forget-record of session %q was not run because its prior descriptor cleanup is still running in this daemon process; restart the daemon before retrying",
			title,
		)
	}

	// The same exclusive admission the kill takes: the op-lock serializes
	// against a Lost-recovery in flight and every other op on this session,
	// and the pending-prune fence refuses while a prune claims the row. The
	// verdict below is only trustworthy inside this fence.
	opLock := m.opLockFor(key)
	if acquired, _ := lockWithin(opLock, opLockTimeout); !acquired {
		m.warn().Printf("kill --forget-record of session %q could not acquire its operation lock within %s; another operation on this session is not releasing it", title, opLockTimeout)
		return session.InstanceData{}, nil, errKillBusy(title, opLockTimeout)
	}
	defer opLock.Unlock()

	if m.currentInstanceReplaced(key, instance, targetID) {
		return session.InstanceData{}, nil, fmt.Errorf(
			"kill --forget-record of session %q refused: the session's identity changed between lookup and the forget — retry", title)
	}
	if err := m.killPruneFence(repoID, title, instance); err != nil {
		return session.InstanceData{}, nil, err
	}

	var (
		verdict  session.ForgetKillVerdict
		detail   string
		occupant string
	)
	if instance != nil {
		verdict, detail, occupant = instance.ForgetKillVerdict()
	} else {
		verdict, detail, occupant = session.ForgetKillVerdictData(data)
	}
	switch verdict {
	case session.ForgetKillKillable:
		return session.InstanceData{}, nil, fmt.Errorf(
			"kill --forget-record of session %q refused: %s", title, detail)
	case session.ForgetKillUnproven:
		return session.InstanceData{}, nil, fmt.Errorf(
			"kill --forget-record of session %q refused: af can prove neither that its kill settles nor that it refuses on identity: %s", title, detail)
	}

	info, err := m.forgetSessionRecordDrop(repoID, title, key, targetID, instance, data, detail, occupant)
	if err != nil {
		return resolved, nil, fmt.Errorf("kill --forget-record of session %q could not delete its record: %w", title, err)
	}
	return resolved, info, nil
}

// forgetSessionRecordDrop is the shared tail of both forget paths — the kill
// flag's and prune's — AFTER each has established eligibility inside its own
// fence: build the left-in-place report, delete the record through the one
// choke point, and drop the bookkeeping under the same critical section as
// the map entry. The caller holds the row's operation claim.
func (m *Manager) forgetSessionRecordDrop(repoID, title, key, targetID string, instance *session.Instance, data *session.InstanceData, detail, occupant string) (*ForgetRecordInfo, error) {
	var evidence session.InstanceData
	if instance != nil {
		evidence = instance.ToInstanceData()
	} else if data != nil {
		evidence = *data
	}
	placement := session.ForgetRecordWorkspace(evidence)
	workspacePath, workspaceHost, workspaceBackend := "", "", ""
	if placement != nil {
		workspacePath = placement.Location
		workspaceHost = placement.Host
		workspaceBackend = placement.Backend
	}
	if occupant == "" {
		switch {
		case placement != nil && placement.Remote():
			// The workspace lives on another box — af has no local probe for
			// it, and running one on the remote path string could hit a
			// coincidental LOCAL directory (#8286 Codex). Honest unknown.
			occupant = "unknown"
		default:
			if branch, ok := sessiongit.OccupantBranchAt(workspacePath); ok {
				occupant = branch
			} else {
				occupant = "unregistered"
			}
		}
	}

	// The one choke point, with a nil teardown error: the verdict above is
	// the proof that nothing on disk is af's to tear down, so the record is
	// all that goes.
	deleted, err := m.deleteSessionRecord(repoID, title, targetID, nil, evidence)
	if err != nil {
		return nil, err
	}
	if !deleted {
		m.info().Printf("forget-record of session %q skipped storage delete: current record has a different instance identity", title)
		return nil, nil
	}

	m.mu.Lock()
	if current := m.instances[key]; current == nil || current == instance || stableIDMatchesForDaemon(current.ID, targetID) {
		delete(m.instances, key)
	}
	// The record's bookkeeping dies with it, for a ghost as well as a
	// materialized row: stableSessionKey takes the stable id first and the
	// repo-scoped title key otherwise, so clearing under both shapes covers
	// either case and the ghostCleanupStalls/process-fence entry alike.
	for _, rk := range []string{targetID, key} {
		delete(m.aliveObservations, rk)
		delete(m.handoffRetryDue, rk)
		delete(m.worktreeMissingUndurable, rk)
	}
	delete(m.ghostCleanupStalls, key)
	m.mu.Unlock()

	return &ForgetRecordInfo{
		WorkspacePath: workspacePath,
		Host:          workspaceHost,
		Backend:       workspaceBackend,
		Occupant:      occupant,
		Detail:        detail,
		Note:          forgetRecordNote,
	}, nil
}

// pruneForgetRecord drops one identity-skipped row's record for
// `prune --apply --forget-record`. The row was already refused by the prune
// verdict; here the kill flag's own eligibility verdict re-judges it under
// the row's claim (lockForPrune's op-lock + startLock + killsInFlight claim —
// no worktree admission, exactly as the apply's own lock). A row that no
// longer proves eligible keeps its record and reports the verdict's reason.
func (m *Manager) pruneForgetRecord(entry PruneSkippedEntry) (*PruneForgottenEntry, error) {
	instance, rid, data, err := m.findSessionByStableID(entry.ID, entry.Title, entry.RepoID)
	if err != nil {
		return nil, err
	}
	title := entry.Title
	if data != nil {
		title = data.Title
	}
	if instance != nil {
		title = instance.Title
	}
	key := daemonInstanceKey(rid, title)
	release, err := m.lockForPrune(rid, key, title, "forget-record", instance)
	if err != nil {
		return nil, err
	}
	defer release()
	targetID := killTargetStableID(instance, data)
	// The confirmation bound a record id, not a title: a resolved row whose
	// id is not the confirmed one — the confirmed record vanished and its
	// title was reused — is not this plan's target, however eligible the
	// replacement may be. Refuse rather than drop a record the plan never
	// named — the same check pruneApplyOne makes for its candidate id
	// (#8286 Codex).
	if entry.ID != "" && targetID != entry.ID {
		return nil, fmt.Errorf("the confirmed record (id %s) is no longer this row (id %s) — rerun the plan", entry.ID, targetID)
	}
	if m.currentInstanceReplaced(key, instance, targetID) {
		return nil, fmt.Errorf("the session's identity changed between the listing and the forget — rerun")
	}
	// A row whose own prune is pending or whose earlier prune step may still
	// be running is fenced by the same check every lifecycle operation makes.
	if err := m.killPruneFence(rid, title, instance); err != nil {
		return nil, err
	}

	var (
		verdict  session.ForgetKillVerdict
		detail   string
		occupant string
	)
	if instance != nil {
		verdict, detail, occupant = instance.ForgetKillVerdict()
	} else {
		verdict, detail, occupant = session.ForgetKillVerdictData(data)
	}
	if verdict != session.ForgetKillEligible {
		return nil, fmt.Errorf("the forget verdict no longer admits the row: %s", detail)
	}
	info, err := m.forgetSessionRecordDrop(rid, title, key, targetID, instance, data, detail, occupant)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("the record was already gone")
	}
	return &PruneForgottenEntry{
		ID:            targetID,
		Title:         title,
		RepoID:        rid,
		WorkspacePath: info.WorkspacePath,
		Host:          info.Host,
		Backend:       info.Backend,
		Occupant:      info.Occupant,
		Note:          info.Note,
		Detail:        info.Detail,
	}, nil
}

// resolveSessionDataByStableID is the disk fallback of resolveActionSession's
// id arm for --forget-record: the target rows af cannot otherwise kill are
// precisely the rows refresh refuses to materialize, so the id lookup reaches
// them only through the persisted files. The materialization tail mirrors
// findSessionByStableID's: build from disk, give the instance the daemon's
// credential minter, then dedupe under m.mu so a row restored concurrently
// yields a tracked instance, not an orphan.
func (m *Manager) resolveSessionDataByStableID(id, repoID string) (*session.Instance, string, string, string, *session.InstanceData, error) {
	data, rid, err := findInstanceDataByStableID(id, repoID)
	if err != nil {
		return nil, "", "", "", nil, err
	}
	instance, restoreErr := fromInstanceDataForRefresh(*data, loadRestoreContext(rid, nil))
	if restoreErr != nil {
		return nil, rid, data.Title, data.ID, data, nil
	}
	attachSandboxCredentials(m, instance)
	key := daemonInstanceKey(rid, data.Title)
	m.mu.Lock()
	if tracked := m.instances[key]; tracked != nil {
		m.mu.Unlock()
		if err := instance.CloseAttachOnly(); err != nil {
			m.warn().Printf("resolveSessionDataByStableID %q: closing duplicate instance attach failed: %v", data.Title, err)
		}
		// A tracked instance whose stable id is NOT the resolved record's is a
		// title-reused replacement: the forget was requested against the record
		// the id named, and returning the successor's row would let the verdict
		// — and the record drop — land on a session the operator never
		// confirmed (#8286 Codex). Refuse; the retry resolves fresh.
		if tracked.ID != data.ID {
			return nil, rid, data.Title, data.ID, data, fmt.Errorf(
				"the session now answering for title %q is a different record (id %s) than the one the forget named (id %s) — retry against its current identity",
				data.Title, tracked.ID, data.ID)
		}
		return tracked, rid, data.Title, data.ID, data, nil
	}
	m.instances[key] = instance
	m.mu.Unlock()
	return instance, rid, data.Title, data.ID, data, nil
}

// findInstanceDataByStableID is findInstanceDataByTitle's id-keyed twin.
// Stable ids are globally unique, so no ambiguity arbitration applies — but
// an unreadable or corrupted file could hide the row, which refuses rather
// than reports a misleading miss.
func findInstanceDataByStableID(id, repoID string) (*session.InstanceData, string, error) {
	if repoID != "" {
		data, err := loadRepoInstanceData(repoID)
		if err != nil {
			return nil, "", err
		}
		for i := range data {
			if data[i].ID == id {
				return &data[i], repoID, nil
			}
		}
		return nil, "", fmt.Errorf("session with id %q %w", id, errSessionNotFound)
	}
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load instances: %w", err)
	}
	if len(unreadable) > 0 {
		return nil, "", fmt.Errorf("cannot resolve session id %q: %s, and any of them may hold it; %s",
			id, config.DescribeRepoInstancesSkips(unreadable), config.RepoInstancesSkipRemedy(unreadable))
	}
	var corrupted []string
	for rid, raw := range allInstances {
		var data []session.InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			log.WarningLog.Printf("daemon skipping repo %s while resolving a session id: corrupted instances.json: %v", rid, err)
			corrupted = append(corrupted, rid)
			continue
		}
		for i := range data {
			if data[i].ID == id {
				return &data[i], rid, nil
			}
		}
	}
	if len(corrupted) > 0 {
		sort.Strings(corrupted)
		return nil, "", fmt.Errorf("session with id %q not found; %d repo(s) have a corrupted instances.json that may be hiding it: %s",
			id, len(corrupted), strings.Join(corrupted, ", "))
	}
	return nil, "", fmt.Errorf("session with id %q %w", id, errSessionNotFound)
}
