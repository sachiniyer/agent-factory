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
	"github.com/sachiniyer/agent-factory/session/tmux"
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
//
// An off-box row offers no such proof: once its kill is recorded, the operator's
// word that the sandbox is gone decides it, and the drop also cleans af's own
// bookkeeping on this machine (forget_remote.go, #8339).

// forgetRecordNote is the left-in-place note the response carries, in text
// and in JSON — the whole contract of the flag stated once.
const forgetRecordNote = "left in place — inspect and remove by hand"

// forgetProbeTmuxByName is the bounded has-session probe the forget runs over
// a row's recorded tmux handles before dropping its record — the verdict is
// deliberately worktree-only, so this is where a verifiably-live agent stops
// the record drop (#8286 review P2-2). Package var so tests can answer
// without a real tmux server; production probes the real names. A recorded
// name outside af's prefix is not this row's handle — the same guard
// ghostKillTmuxByName keeps for kills — and answers dead.
var forgetProbeTmuxByName = func(sanitizedName string) (exists, known bool) {
	if !strings.HasPrefix(sanitizedName, tmux.TmuxPrefix) {
		return false, true
	}
	return tmux.NewTmuxSessionFromSanitizedName(sanitizedName, "").ProbeSession()
}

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
	if err := m.archiveCleanupBusyLocked(key, title); err != nil {
		m.mu.Unlock()
		return session.InstanceData{}, nil, err
	}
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
	if m.movedWhileWaiting(key, instance) {
		return session.InstanceData{}, nil, errMovedWhileKillWaited(title)
	}
	if err := m.killPruneFence(repoID, title, instance); err != nil {
		return session.InstanceData{}, nil, err
	}
	// Re-check the ghost stall INSIDE the fence: the admission-time check
	// above ran before the op-lock wait, and a stall can activate in the gap
	// (#8286 review P2-1).
	if instance == nil && data != nil && m.ghostCleanupStallActive(key, targetID) {
		return session.InstanceData{}, nil, fmt.Errorf(
			"kill --forget-record of session %q was not run because its prior descriptor cleanup is still running in this daemon process; restart the daemon before retrying",
			title,
		)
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
	if info == nil {
		// deleteSessionRecord declined the delete — the durable row's identity
		// changed under the fence. Nothing was dropped, so report nothing:
		// ok:true plus a session.killed event for a drop that never ran is the
		// lie the prune twin already refuses (#8286 review P3-1).
		return resolved, nil, fmt.Errorf(
			"kill --forget-record of session %q could not delete its record: the record was already gone", title)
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

	// The verdict is worktree-only by design, but a row eligible for this flag
	// — tombstoned, marked, or a lost/dead ghost — may still own a LIVE tmux
	// handle: the retry-storm class the flag serves is exactly "pane teardown
	// kept failing". Probe every recorded tmux name before dropping the row's
	// only bookkeeping (#8286 review P2-2). A live answer refuses outright;
	// an unanswerable probe (a wedged server) is not proof of death, the same
	// conservative read PaneState/pane-may-be-live takes everywhere else.
	tmuxNames := ghostTmuxNames(&evidence)
	probedNames := tmuxNames
	if placement != nil && placement.Remote() {
		// The handles live on the remote host's tmux server — a local
		// has-session answers a different question, and a coincidental local
		// match would falsely refuse. af probes nothing off-box; the names
		// are still logged (unprobed) on the durable line below.
		probedNames = nil
	}
	var liveTmux, unprobedTmux []string
	for _, name := range probedNames {
		exists, known := forgetProbeTmuxByName(name)
		switch {
		case exists && known:
			liveTmux = append(liveTmux, name)
		case !known:
			unprobedTmux = append(unprobedTmux, name)
		}
	}
	if len(liveTmux) > 0 {
		return nil, fmt.Errorf(
			"the row's recorded tmux session(s) %s still answer has-session — an agent may still be running there; kill the pane(s) by hand (`tmux kill-session -t %s`) or retry the ordinary `af sessions kill`, then re-run the forget",
			strings.Join(liveTmux, ", "), liveTmux[0])
	}
	if len(unprobedTmux) > 0 {
		return nil, fmt.Errorf(
			"the row's recorded tmux session(s) %s could not be probed — the tmux server may be wedged, so af cannot prove the agent is dead; check `tmux has-session -t %s` by hand and retry",
			strings.Join(unprobedTmux, ", "), unprobedTmux[0])
	}

	forgotten := readForgottenRuntime(evidence)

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
	// An empty targetID is a wildcard under stableIDCompatible — a
	// forget of a legacy no-id record must not untrack whatever live same-key
	// entry a racing title-reuse just tracked (#8286 review P3-2).
	if current := m.instances[key]; current == nil || current == instance || (targetID != "" && current.ID == targetID) {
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
		delete(m.hostWakes, rk)
	}
	delete(m.ghostCleanupStalls, key)
	// The schedule dies with the tombstone it describes, on both forget paths:
	// killRetries is keyed by repo+title, and a later session reusing that
	// title would otherwise inherit a retired entry and never be finished at
	// all (#8286 — the prune twin ran this tail without this line, leaking the
	// schedule the RPC path's defer was clearing). The RPC path's defer still
	// covers its refusal/decline cases, where the operator is actively
	// managing the row and no record was dropped here.
	delete(m.killRetries, key)
	m.mu.Unlock()

	// A durable line for the completed drop (#8286 review P3-3): the record is
	// gone after this, so the daemon log is the only lasting trace of WHERE
	// the orphaned workspace lives — the RPC response and the session.killed
	// event are ephemeral.
	branch := evidence.Worktree.BranchName
	if branch == "" {
		branch = evidence.Branch
	}
	remote := ""
	switch {
	case workspaceHost != "" && workspaceBackend != "":
		remote = fmt.Sprintf(" on host %s (backend %s)", workspaceHost, workspaceBackend)
	case workspaceHost != "":
		remote = fmt.Sprintf(" on host %s", workspaceHost)
	case workspaceBackend != "":
		remote = fmt.Sprintf(" (backend %s)", workspaceBackend)
	}
	unprobedRemote := ""
	if len(tmuxNames) > len(probedNames) {
		unprobedRemote = fmt.Sprintf("; %d remote tmux handle(s) recorded but not probed — they live on the host: %s",
			len(tmuxNames)-len(probedNames), strings.Join(tmuxNames, ", "))
	}
	m.info().Printf(
		"forget-record dropped the af record for session %q (stable id %s, repo %s): workspace left at %s%s, branch %s kept, %d recorded tmux handle(s) probed not-live%s — inspect and remove by hand",
		title, targetID, repoID, workspacePath, remote, branch, len(probedNames), unprobedRemote)

	m.releaseForgottenRuntime(title, targetID, instance, forgotten)
	sandboxLabel := ""
	if forgotten != nil {
		sandboxLabel = forgotten.remote.SandboxLabel
	}

	return &ForgetRecordInfo{
		WorkspacePath: workspacePath,
		Host:          workspaceHost,
		SandboxLabel:  sandboxLabel,
		Backend:       workspaceBackend,
		Occupant:      occupant,
		TmuxSessions:  probedNames,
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
	// A ghost row whose late descriptor cleanup is still running must not be
	// forgotten mid-flight — the worker's checkpoint would resurrect the row
	// (or delete it out from under a completed "forgotten" report, lying about
	// an event already published). The same fence ForgetSessionRecord takes,
	// inside the prune lock's own critical section (#8286 review P2-1).
	if instance == nil && data != nil && m.ghostCleanupStallActive(key, targetID) {
		return nil, fmt.Errorf(
			"the row's prior descriptor cleanup is still running in this daemon process; restart the daemon before retrying")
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
		TmuxSessions:  info.TmuxSessions,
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
	pinRowToFile(instance, rid)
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
	// Run the #7880 rollback fence on the freshly built instance BEFORE
	// publishing it to m.instances, mirroring findSessionByStableID's fence-
	// before-publish order. resolveSessionDataByStableID is the fourth
	// materialization-and-registration site for session rows (the other three
	// are restoreInstances, refreshLocked, and findSessionByStableID); without
	// the fence here, a row the forget-record fallback materializes from disk
	// with an erased TaskTargetSession flag is published unfenced, and
	// refreshDaemonInstances's pointer reuse (prior == inst) then excludes it
	// from the refresh-path fence for the rest of the generation — so the owed
	// on_complete drain later reaps the durable, reusable target the fence
	// exists to protect. The fence runs under m.mu, the same lock refreshLocked
	// holds when it calls the fence, so the pre-publish write is visible to
	// every post-publish reader of the otherwise immutable-after-construct
	// TaskTargetSession field. armOwedTaskLifecyclesLocked re-parks any
	// restored owed lifecycle so the drain sees the restored flag, the same
	// order refreshLocked uses (fence, publish, arm — all under m.mu).
	m.restoreTaskTargetSessionFence(map[string]*session.Instance{key: instance})
	m.instances[key] = instance
	m.armOwedTaskLifecyclesLocked()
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
