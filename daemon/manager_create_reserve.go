package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The create path's reservation/admission layer — the pre-lock repo and
// runtime resolution, the worktree-admission and task-run caps, the title
// checks, and the reserved-name commit reserveCreate performs under m.mu
// (createSession in manager_create.go calls it via manager_create_titles.go).
// Split out of manager_create.go for the file-length limit.
//
// backendKindForCreate is the runtime resolution reserveCreate performs before
// taking the manager lock. A package var so a test can block inside it and prove
// m.mu is genuinely not held across it — the property is invisible otherwise,
// since the call succeeds either way and only its LOCK CONTEXT is the bug (#2931).
// Production never reassigns it.
var backendKindForCreate = session.BackendKindFor

// admitTaskRunFast is the pre-resolver half of the task-run cap, for a caller
// that does not hold m.mu. It returns the SAME errAtConcurrencyLimit sentinel as
// the authoritative check, so the watch-delivery path cannot tell the two apart
// and parks the event either way.
func (m *Manager) admitTaskRunFast(repoID, taskID string, limit int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.admitTaskRunLocked(repoID, taskID, limit)
}

// repoFromPathForCreate resolves the request's path to a repo identity. A
// package var so a test can block inside it and drive a delete through the
// window where reserveCreate does not yet know which repo it is talking about —
// a window nothing repo-keyed can be sampled in, which is what #2947 is about.
// Production never reassigns it.
var repoFromPathForCreate = config.RepoFromPath

// reserveCreateWithWorktreeAdmission reserves a create's title, and — for a
// local create when holdWorktreeAdmission — its repository worktree admission.
// namespaceOut, when non-nil, receives the runtime namespace the reservation
// resolved, on success only: createSession reads it to know, before
// NewInstance provisions anything, whether this create builds a local worktree
// and so needs the repo start lock across its launch (#8342).
func (m *Manager) reserveCreateWithWorktreeAdmission(req CreateSessionRequest, holdWorktreeAdmission bool, preSampledDeleteSeq uint64, namespaceOut *runtimeNameNamespace) (_ *config.RepoContext, _ string, _ func(), _ *session.InstanceData, retErr error) {
	reservationCommitted := false
	defer func() {
		if !reservationCommitted {
			retErr = taskPreflightError(req.TaskOrigin, req.TaskID, req.TaskRepoID, retErr)
		}
	}()

	if req.RepoPath == "" {
		return nil, "", nil, nil, fmt.Errorf("repo path is required")
	}

	// Sample the fence-transition counter BEFORE resolving the repo, because
	// resolving the repo is itself part of the window (#2947).
	//
	// config.RepoFromPath shells out to `git rev-parse` with no context and no
	// deadline — the same unbounded call #2931 moved the manager lock off, and it
	// sits outside that lock here. A DeleteProject can install its fence, run to
	// completion, and remove it while this is stalled on an unreachable mount.
	//
	// Nothing repo-keyed can be sampled at this point: the key is what the call
	// below returns. That is why the counter is global and only the STAMP is per
	// repo — the sample needs no identity, while the later comparison still has
	// one, so another project's delete never refuses this create.
	//
	// A caller that already ran repo-keyed work ahead of this function — the
	// create-tree dispatch resolution resolves the same repo for its own
	// refusals — passes the sample it took before THAT lookup instead
	// (reserveCreateForSessionSampled); the fence window has to cover every
	// unlocked span, not only this function's.
	deleteSeq := preSampledDeleteSeq
	if deleteSeq == reserveUnsampledDeleteSeq {
		deleteSeq = m.projectDeleteSeqNow()
	}

	repo, err := repoFromPathForCreate(req.RepoPath)
	if err != nil {
		return nil, "", nil, nil, err
	}
	warnLegacyBareCloneSessions(repo)
	warnLegacyBareCloneTasks(repo)
	workspace := repo.WorkspacePath()
	identityRoot := repo.IdentityPath()
	if req.TaskRepoID != "" && req.TaskRepoID != repo.ID {
		return nil, "", nil, nil, fmt.Errorf("task is bound to repo %s, but project path %q now resolves to repo %s; session was not created and prompt not delivered — rebind the task to use this project", req.TaskRepoID, req.RepoPath, repo.ID)
	}

	// Resolve the runtime BEFORE taking the manager lock (#2931).
	//
	// Both resolvers below reach session.resolveBackendKind -> resolveRepoConfig ->
	// config.RepoFromPath, which shells out to `git rev-parse` with no context, no
	// timeout, and no WaitDelay. Under m.mu that turned one unreachable repo — a
	// stalled NFS/FUSE mount, a spun-down disk — into a daemon-wide outage: the
	// exec never returns, the deferred unlock never runs, and every operation that
	// needs m.mu blocks behind it. Snapshot (so every TUI and web client), the
	// liveness poll, kill, archive, delete-project, task delivery: all of them, in
	// every project, not just the broken one.
	//
	// Neither resolver reads any manager state — they are pure functions of the
	// request and the repo root — so hoisting them costs nothing and bounds the
	// damage to the one create that asked. The sibling git call this function makes
	// under the lock (branch holds) is already bounded with its own deadline (#856);
	// this was the path that was not.
	// Now that the identity exists, ask the two questions the sample enables, and
	// refuse HERE — ahead of the resolvers below, not after them.
	//
	// Deferring the refusal past the resolution would make a create that is
	// already known to be impossible wait on more unbounded git, which is exactly
	// the stall this hoist exists to bound. Before the hoist the fence check ran
	// ahead of backend resolution and such a create returned promptly; refusing
	// here preserves that. It is still behind everything a refusal needs — repo
	// identity and the task-binding check — and ahead of every mutation, so
	// admission order is unchanged.
	//
	// Together with the post-lock check this covers EVERY delete overlapping the
	// create. Writing the delete's fence interval as [install, remove] and the
	// create's unlocked span as [sample, check]:
	//
	//   - install before sample, remove after sample -> the stamp moved (remove)
	//   - install within the span                    -> the stamp moved (install)
	//   - fence still up when asked                  -> active, either check
	//   - install after check                        -> the create has reserved by
	//     then, so DeleteProject's own fail-closed preflight refuses instead
	//
	// The first arm is why the REMOVE is stamped and not only the install: such a
	// delete began before the sample, so its install stamp cannot exceed it, and
	// its fence may be gone by the time either check runs. A delete that finished
	// entirely before the sample leaves a stamp at or below it and is admitted —
	// an ordinary create after a completed delete, not a race.
	deleteActive, deleteMoved := m.projectDeleteStateFor(repo.ID, deleteSeq)
	if deleteActive || deleteMoved {
		return nil, "", nil, nil, projectDeleteRefusal(repo.ID, deleteActive)
	}

	// Same reasoning for the task-run cap, which the hoist also moved behind the
	// resolvers. A capped watch delivery for a stalled repo would otherwise hang
	// in unbounded git instead of returning errAtConcurrencyLimit promptly and
	// parking the event on the durable queue — the cap's whole contract is that a
	// refusal is cheap and the event retries when a slot frees.
	//
	// ADVISORY, and one-way on purpose. It reads the counts without the
	// refreshLocked below, so it may only REFUSE early, never admit: the
	// authoritative check still runs post-refresh, under the same lock hold as the
	// reservation. refreshLocked replaces m.instances wholesale, so a stale count
	// can be high as well as low, and a spurious refusal here costs one park and
	// retry — the same tradeoff releaseTaskRunLocked already documents for its
	// momentary over-count, and the opposite of admitting one too many.
	if err := m.admitTaskRunFast(repo.ID, req.TaskID, req.MaxConcurrentRuns); err != nil {
		return nil, "", nil, nil, err
	}

	runtimeKind := session.BackendLocal
	if req.ForceRemote {
		runtimeKind = session.BackendHook
	}
	backendOpts := req.backendSelection()
	// A kerr means either an unusable `backend` value or, since #5807, an in-repo
	// project config that exists but cannot be resolved (broken TOML, invalid
	// value). The canonical refusal used to live at NewInstance, but since #5801
	// that lands AFTER renameArchivedForReuseLocked has relocated and re-keyed the
	// archived session for a create that can never succeed, with no rollback
	// (#2127, #2415). Capture here and refuse below, ahead of the rename, mirroring
	// the unlisted --host hoist (#5744/#6988). The in-place/off-box contradiction
	// is resolved here too but REPORTED below, ahead of the archived rename and
	// behind the project-delete fence, exactly where it was (#2778/#2415).
	kind, backendResolveErr := createBackendKind(req, workspace)
	if backendResolveErr == nil {
		runtimeKind = kind
	}
	inPlaceConflict := session.InPlaceBackendConflict(backendOpts, workspace)
	nameNamespace := runtimeNamespaceForKind(runtimeKind)

	// Keep the create's final branch/path observation reserved until its live row
	// is published. Without this lock, two --here creates can both observe no
	// owner and then activate the same branch or detached worktree concurrently.
	releaseWorktreeAdmission := func() {}
	worktreeAdmissionHeld := false
	var branchHolds *createBranchHolds // taken under admission, before m.mu (#8861)
	if holdWorktreeAdmission && nameNamespace == runtimeNamespaceLocalTmux {
		// Recovery may hold admission across an intentionally unbounded worktree
		// add and operator hook. Bound this wait before manager reservations or an
		// archived-title rename, so one stuck rebuild cannot wedge every later
		// create in the repository and a timeout leaves no mutation to undo.
		lock, waited, acquired := m.lockWorktreeAdmissionWithin(repo.ID)
		if !acquired {
			// Typed so a task fire can re-attempt it (#8342): nothing above
			// this line reserved or mutated anything.
			return nil, "", nil, nil, &worktreeAdmissionTimeoutError{err: fmt.Errorf(
				"cannot create session: timed out after %s waiting for another worktree operation in this repository; retry after that operation finishes",
				waited,
			)}
		}
		releaseWorktreeAdmission = lock.Unlock
		worktreeAdmissionHeld = true
		branchHolds = m.listBranchHoldsForCreate(req, identityRoot)
	}
	defer func() {
		if worktreeAdmissionHeld {
			releaseWorktreeAdmission()
		}
	}()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.mu.noteStep("checking the project-delete fence")
	// The re-check, against the SAME sample. It catches a delete that began, or
	// began and finished, during the backend resolution above — the span the
	// pre-resolver check could not see.
	_, deleting := m.projectDeletes[repo.ID]
	if deleting || m.projectDeleteMovedLocked(repo.ID, deleteSeq) {
		return nil, "", nil, nil, projectDeleteRefusal(repo.ID, deleting)
	}
	m.mu.noteStep("refreshing sessions")
	if err := m.refreshLocked(); err != nil {
		return nil, "", nil, nil, err
	}

	m.mu.noteStep("reading the project's rows")
	// From the parse refreshLocked just made, not a second decode of the
	// file under m.mu (#8861).
	diskData, err := repoRowsViaPoll(repo.ID)
	if err != nil {
		return nil, "", nil, nil, err
	}

	// Admission control for a task's session-per-event deliveries (#1892), read-
	// only and placed BEFORE any title mutation. refreshLocked above populated
	// m.instances, so the count sees every session already on disk — which is what
	// makes the cap survive a daemon restart with sessions still in flight. Running
	// it here, ahead of the archived-name-reuse rename below, means a refusal never
	// leaves an archived session renamed for a create that then did not happen. The
	// matching reserveTaskRunLocked runs only once the create is committed to
	// succeeding; m.mu is held unbroken between the two, so the count cannot move in
	// the gap. On refusal the watch-task delivery path parks the event on the
	// durable queue and retries when a slot frees, so nothing is dropped by the cap.
	m.mu.noteStep("task admission")
	if err := m.admitTaskRunLocked(repo.ID, req.TaskID, req.MaxConcurrentRuns); err != nil {
		return nil, "", nil, nil, err
	}

	// Refuse the captured backend-resolution error before the archived rename
	// (see the capture above); InPlaceBackendConflict's nil-on-error clause
	// would otherwise carry it straight into the rename.
	if backendResolveErr != nil {
		return nil, "", nil, nil, backendResolveErr
	}
	// An in-place session and an off-box runtime are contradictory, and
	// NewInstance is where that is enforced — but it runs long after this
	// function, and this function MUTATES (#2778). For an explicit title held
	// only by an archived session, the reuse rename below relocates that
	// session's worktree and rewrites its durable record; a refusal raised later
	// at NewInstance would leave that rename standing for a create that could
	// never have succeeded, which is the one state reserveCreate's admission
	// comment promises it never produces (#2127, #2415).
	//
	// It also refuses the plain case earlier and better: `--here` against a
	// docker/ssh/hook repo now fails before a title is reserved, rather than
	// after provisioning work has begun.
	//
	// Through session.InPlaceBackendConflict rather than a local comparison
	// against runtimeKind, so the daemon's answer and NewInstance's cannot drift.
	// A kind that will not resolve yields nil here; the backendResolveErr check
	// above carries the canonical factory error instead.
	if inPlaceConflict != nil {
		return nil, "", nil, nil, inPlaceConflict
	}

	var renamedArchived *session.InstanceData
	title := req.Title
	if title == "" {
		base := req.TitleBase
		if base == "" {
			return nil, "", nil, nil, fmt.Errorf("session title is required")
		}
		// A derived title_base keeps auto-suffixing around every existing session,
		// archived rows included — the archived-name-reuse rename is reserved for an
		// EXPLICIT title the caller asked for by name (below).
		m.mu.noteStep("title suffix search")
		title, err = m.nextAvailableTitleLocked(repo.ID, identityRoot, base, req.Program, nameNamespace, diskData, req.InPlace, branchHolds)
		if err != nil {
			return nil, "", nil, nil, err
		}
		if req.InPlace {
			m.mu.noteStep("live branch check")
			if err := m.refuseLiveHeldBranchLocked(identityRoot, workspace, title, nameNamespace, true, diskData, branchHolds); err != nil {
				return nil, "", nil, nil, err
			}
		}
	} else {
		// When the requested title is held ONLY by an archived session, rename that
		// archived session out of the way so the new session can take the name
		// (feat: reuse archived name). A LIVE collision is left untouched, so
		// validateTitleAvailableLocked below still rejects it exactly as before.
		// Ask that record question before the worktree guard as well: once branch
		// admission has serialized concurrent creates, the winner of a same-title
		// race is both a title conflict and the live holder of the branch it just
		// created. The title conflict is the useful, established diagnosis; the
		// worktree refusal is reserved for a genuinely different live lane.
		m.mu.noteStep("title conflict check")
		if err := m.refuseNonReusableTitleConflictLocked(repo.ID, identityRoot, title, nameNamespace, diskData); err != nil {
			return nil, "", nil, nil, err
		}
		//
		// Ahead of that rename, refuse when the branch this create would derive is
		// already checked out somewhere (#2127) — freeing the title does not free
		// the branch, and moving that guaranteed failure EARLIER is the whole point:
		// discovering it at `git worktree add` leaves the archived session renamed
		// for a create that then did not happen, which is exactly the state the
		// admission comment above promises this function never produces.
		m.mu.noteStep("live branch check")
		if err := m.refuseLiveHeldBranchLocked(identityRoot, workspace, title, nameNamespace, req.InPlace, diskData, branchHolds); err != nil {
			return nil, "", nil, nil, err
		}
		m.mu.noteStep("held branch check")
		if err := m.refuseHeldBranchReuseLocked(repo.ID, identityRoot, title, nameNamespace, req.InPlace, diskData); err != nil {
			return nil, "", nil, nil, err
		}
		// And refuse for every other reason the rename cannot clear, still ahead
		// of it (#2415). Freeing the title does not free an orphan tmux session of
		// the same name or a hook slug another project owns — so
		// validateTitleAvailableLocked below could refuse AFTER the rename had
		// already relocated the archived worktree and rewritten its durable
		// record, leaving exactly the state this function promises never to
		// produce. Asking the record-independent half first turns those into
		// side-effect-free refusals.
		m.mu.noteStep("unclaimable title check")
		if err := m.refuseUnclaimableTitleReuseLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, diskData, req.InPlace, workspace); err != nil {
			return nil, "", nil, nil, err
		}
		m.mu.noteStep("archived rename")
		renamedArchived, err = m.renameArchivedForReuseLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, &diskData)
		if err != nil {
			return nil, "", nil, nil, err
		}
		m.mu.noteStep("title availability check")
		if err := m.validateTitleAvailableLocked(repo.ID, identityRoot, title, req.Program, nameNamespace, diskData, req.InPlace, workspace); err != nil {
			return nil, "", nil, nil, err
		}
	}
	m.mu.noteStep("reserving")

	key := daemonInstanceKey(repo.ID, title)
	tmuxReservationKey := ""
	if nameNamespace == runtimeNamespaceLocalTmux {
		tmuxReservationKey = daemonInstanceKey(repo.ID, tmux.SanitizedNameForRepo(title, identityRoot))
	}
	remoteName := ""
	if nameNamespace == runtimeNamespaceRemoteHook {
		// Keyed by the BARE slug on purpose: it is the exact string the hook
		// scripts receive as --name, and that namespace is global (see
		// reservedRemoteNames).
		remoteName = session.Slugify(title)
		if _, ok := m.reservedRemoteNames[remoteName]; ok {
			return nil, "", nil, nil, fmt.Errorf("remote hook name %q is already reserved", remoteName)
		}
	}

	// Everything that could refuse this create has now passed (admission above,
	// title/remote-name availability). Record the concurrency reservation on the
	// committed-to-succeed path so no later error return leaks it (reserveCreate
	// returns the release() only on success); m.mu has been held unbroken since
	// admitTaskRunLocked, so the count is exactly what admission saw.
	m.reservedTitles[key] = struct{}{}
	reservationCommitted = true
	if nameNamespace == runtimeNamespaceLocalTmux && !req.InPlace {
		if m.reservedArchiveTitles == nil {
			m.reservedArchiveTitles = make(map[string]struct{})
		}
		m.reservedArchiveTitles[key] = struct{}{}
	}
	if tmuxReservationKey != "" {
		if m.reservedTmuxNames == nil {
			m.reservedTmuxNames = make(map[string]string)
		}
		m.reservedTmuxNames[tmuxReservationKey] = title
	}
	if remoteName != "" {
		m.reservedRemoteNames[remoteName] = struct{}{}
	}
	m.reserveTaskRunLocked(repo.ID, req.TaskID, req.MaxConcurrentRuns)
	release := func() {
		m.mu.Lock()
		delete(m.reservedTitles, key)
		delete(m.reservedArchiveTitles, key)
		if tmuxReservationKey != "" {
			delete(m.reservedTmuxNames, tmuxReservationKey)
		}
		if remoteName != "" {
			delete(m.reservedRemoteNames, remoteName)
		}
		// CreateSession defers release(), so this runs only after the new instance
		// is registered in m.instances and counts against the cap on its own —
		// handing the slot over with no gap. On a failed create nothing was
		// registered, and dropping the reservation is exactly the right refund.
		m.releaseTaskRunLocked(repo.ID, req.TaskID)
		m.mu.Unlock()
		releaseWorktreeAdmission()
	}

	worktreeAdmissionHeld = false
	if namespaceOut != nil {
		*namespaceOut = nameNamespace
	}
	return repo, title, release, renamedArchived, nil
}
