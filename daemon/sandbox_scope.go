package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// The sandbox callback credential's scope (#5571 W3.5, revised to parity).
//
// A sandbox is user-controlled compute, the same as the operator's own machine:
// whatever an agent in a local session of this project can do with af, an agent
// in a sandbox does through its callback credential. The route table
// (HTTPRoute.sandboxAllowed) admits the session, tab and task route families;
// every admitted handler enforces its constraint from sandboxOwner(ctx), and
// sandboxConstrainedRoutes names each so a test pins both directions.
//
// Two bindings remain — they are what a scoped credential IS, not limits:
//
//   - Project bound. The target is resolved the way the unscoped handler would
//     resolve it, then required to live in the owner's project (the repo ID of
//     the owner's own row). The sandbox never names a repo: its request's
//     repo_id and repo_path are replaced by the owner's, because a sandbox does
//     not know (and must not learn) the daemon host's layout.
//   - Identity bound. The credential says who is calling: a session the sandbox
//     creates records its creator (CreatedBySandbox, on which the generic
//     credential-lending rules then operate), a task it adds records the owner,
//     a session claim on a send or create resolves to the caller, and --self
//     resolves to the caller.
//
// Everything else is parity with a local agent: any backend the project
// supports (local, listed hosts, hook), the same account selection, watch and
// cron tasks, spawn-or-deliver task shapes, and the ordinary session verbs.
// The credential-lending rules are generic and stay: hook_credentials.push
// licenses hook sandboxes, and the creator-eligibility verdict is evaluated and
// stamped on every sandbox hook create (#8267).
//
// The operator (unix socket, operator token) carries no sandbox owner and is
// delegated to the unscoped handler untouched.

var (
	errSandboxOutOfScope = errors.New("not permitted for a sandbox credential")
)

// sandboxRefusal is the one constructor of a refusal for a sandbox credential. Its
// text is a CONSTANT, never formatted: a refusal that reflected what the caller
// sent (a backend, a title, a path) would hand the caller a probe of the daemon
// host's layout, because the response boundary withholds layout strings and the
// reflected guess then comes back withheld only if it is a real one (#6014). The
// constant texts are registered as they are used, which is how the response
// boundary tells a typed refusal from any other error (see sandboxRefusalText).
func sandboxRefusal(text string) error {
	sandboxRefusalTexts.Store(text, struct{}{})
	return fmt.Errorf("%w: %s", errSandboxOutOfScope, text)
}

// sandboxRefusalTexts is the closed set of refusal texts sandboxRefusal has been
// given. Bounded: every call site passes a constant.
var sandboxRefusalTexts sync.Map

// sandboxRefusalMessage reports whether msg is exactly a typed refusal.
func sandboxRefusalMessage(msg string) bool {
	text, ok := strings.CutPrefix(msg, errSandboxOutOfScope.Error()+": ")
	if !ok {
		return false
	}
	// A refusal raised before a send carries the not-delivered marker (a pre-flight
	// tag, constant text) after it.
	text = strings.TrimSuffix(text, "; "+notDeliveredMarker)
	_, known := sandboxRefusalTexts.Load(text)
	return known
}

// instanceBackendType is the persisted backend type of a tracked session. A
// package var so a test can place sessions on a backend without provisioning one.
var instanceBackendType = func(i *session.Instance) string { return i.ToInstanceData().BackendType }

// offBoxBackendType reports whether a persisted backend type runs its workspace
// off the daemon box.
func offBoxBackendType(t string) bool {
	switch t {
	case "ssh", "sandbox", "docker", "remote":
		return true
	}
	return false
}

// sandboxProject is the project a credential owner's session belongs to.
type sandboxProject struct {
	repoID string
	path   string
}

// sandboxProjectOf finds the owner's own tracked row and returns its project.
// A still-provisioning create does NOT count: this lookup feeds every route
// that lets the credential ACT — sibling verbs, create, task add/remove — and
// authority must not start before the session commits (#6708 review). Only the
// Snapshot that answers the caller's identity may recognize a pending create,
// and it does so through sandboxCallerView.
func (m *Manager) sandboxProjectOf(owner string) (sandboxProject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, rid := m.trackedSessionByIDLocked(owner)
	if inst == nil {
		return sandboxProject{}, sandboxRefusal("the credential's session is no longer tracked")
	}
	return sandboxProject{repoID: rid, path: inst.Path}, nil
}

// sandboxCallerView answers, under ONE acquisition of m.mu, how the Snapshot
// may present a sandbox caller: the committed session's project, or — while
// its create is still registering — the caller's own provisional row (the
// pending entry carries the final stable id the credential was minted for,
// published before the credential reaches the sandbox, #6690). Both empty
// means GONE: absent from the committed set AND the pending set at the same
// instant. Judging the two sets under separate locks would let a commit
// landing between them — row inserted, pending entry dropped — read as gone
// and send the caller's --self down the terminal CallerGone path for a
// session that just committed (#6708 review).
//
// It is the ONLY lookup that may stand in for a committed session row before
// commit: the Snapshot that answers the caller's identity reads it, and it is
// read NOWHERE ELSE — a pending create is no authority for acting, so every
// acting route keeps using sandboxProjectOf.
func (m *Manager) sandboxCallerView(owner string) (sandboxProject, session.InstanceData) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if inst, rid := m.trackedSessionByIDLocked(owner); inst != nil {
		return sandboxProject{repoID: rid, path: inst.Path}, session.InstanceData{}
	}
	for _, pending := range m.pendingCreates {
		if pending.ID == owner {
			return sandboxProject{}, pending
		}
	}
	return sandboxProject{}, session.InstanceData{}
}

// authorizeSandboxSession resolves the session a sandbox request names and
// returns its canonical identity, refusing anything outside the owner's
// project. Under parity this is the ONLY constraint the session verbs carry:
// a session in the caller's project is a legal target whatever backend it
// runs on, exactly as for an agent in a local session of that project.
func (m *Manager) authorizeSandboxSession(owner, id, title string) (sandboxProject, *session.Instance, error) {
	proj, err := m.sandboxProjectOf(owner)
	if err != nil {
		return sandboxProject{}, nil, err
	}
	if id == "" && strings.TrimSpace(title) == "" {
		// A request naming nothing means "this session" to the in-sandbox CLI
		// (whoami, archive --self). Never "any".
		id = owner
	}
	// ONE answer for everything outside the credential's scope: a session that
	// does not exist and one in another project read the same — a different
	// message (or a different "not found") per case would be an existence
	// oracle across projects.
	unavailable := func() error {
		return sandboxRefusal("that session is not available to this credential")
	}
	inst, repoID, _, _, _, err := m.resolveActionSession(id, title, proj.repoID)
	if err != nil || inst == nil || repoID != proj.repoID {
		return sandboxProject{}, nil, unavailable()
	}
	return proj, inst, nil
}

// --- session verbs -----------------------------------------------------------

// testHookSandboxAfterAuthorize runs between a scoped session verb's
// authorization and its action, so a test can interleave a replacement or rebind
// there. Nil in production.
var testHookSandboxAfterAuthorize func()

func (s *controlServer) sendPromptScoped(ctx context.Context, req SendPromptRequest, resp *SendPromptResponse) error {
	owner, ok := sandboxOwner(ctx)
	if !ok {
		return s.sendPrompt(ctx, req, resp, nil)
	}
	proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
	if err != nil {
		return err
	}
	req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	req.TaskOrigin = false
	// The bound session is the caller — its sends dispatch their targets like
	// any session's send-prompt (#8235 PR 4). The credential decides the claim:
	// a caller cannot stamp another session as the sender.
	req.SessionID = owner
	if testHookSandboxAfterAuthorize != nil {
		testHookSandboxAfterAuthorize()
	}
	// Addressed by the authorized session's ID, never re-resolved by title, and
	// re-validated under the target's op lock on the instance the send reaches:
	// authorization is atomic with the action.
	return s.sendPrompt(ctx, req, resp, s.manager.sandboxSessionGuard(inst.ID, proj.repoID))
}

func (s *controlServer) archiveSessionScoped(ctx context.Context, req *ArchiveSessionRequest, resp *ArchiveSessionResponse) error {
	owner, ok := sandboxOwner(ctx)
	if !ok {
		return s.archiveSession(ctx, req, resp)
	}
	proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
	if err != nil {
		return err
	}
	req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	if testHookSandboxAfterAuthorize != nil {
		testHookSandboxAfterAuthorize()
	}
	id := inst.ID
	guard := func(current *session.Instance) error {
		// Inside the archive fence, on the instance the manager holds right now.
		return sandboxSessionStillAuthorized(current, id)
	}
	err = s.archiveSessionGuarded(ctx, req, resp, guard)
	// The Instance in the response is the manager's row: a sandbox gets the
	// same projection the snapshot paths give it (projectSandboxCreateResponse
	// is the create-side precedent, #5888).
	resp.Instance = sandboxSafeInstanceData(resp.Instance)
	return err
}

// killSessionScoped is the scoped wrapper for /v1/KillSession: the resolved
// project session, then the ordinary handler — including self-teardown, which
// a hook lane uses to retire its own session (#5182's requester exemption is
// transport-bound and inert over a callback forward).
func (s *controlServer) killSessionScoped(ctx context.Context, req *KillSessionRequest, resp *KillSessionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.killSession(ctx, req, resp)
}

// restoreArchivedScoped is the scoped wrapper for /v1/RestoreArchived.
func (s *controlServer) restoreArchivedScoped(ctx context.Context, req RestoreArchivedRequest, resp *RestoreArchivedResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.RestoreArchived(req, resp)
}

// restoreSessionScoped is the scoped wrapper for /v1/RestoreSession.
func (s *controlServer) restoreSessionScoped(ctx context.Context, req RestoreSessionRequest, resp *RestoreSessionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.RestoreSession(req, resp)
}

// resumeFromLimitScoped is the scoped wrapper for /v1/ResumeFromLimit.
func (s *controlServer) resumeFromLimitScoped(ctx context.Context, req ResumeFromLimitRequest, resp *ResumeFromLimitResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.ResumeFromLimit(req, resp)
}

// confirmHandoffDeliveryScoped is the scoped wrapper for
// /v1/ConfirmHandoffDelivery.
func (s *controlServer) confirmHandoffDeliveryScoped(ctx context.Context, req ConfirmHandoffDeliveryRequest, resp *ConfirmHandoffDeliveryResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.ConfirmHandoffDelivery(req, resp)
}

// handoffSessionScoped is the scoped wrapper for /v1/HandoffSession and its
// versioned transport /v1/HandoffSessionV2, which shares the handler.
func (s *controlServer) handoffSessionScoped(ctx context.Context, req HandoffSessionRequest, resp *HandoffSessionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.HandoffSession(req, resp)
}

// setConversationScoped is the scoped wrapper for /v1/SetConversation: the
// guard slot the manager's setConversation exposes re-verifies the authorized
// identity under the op lock, so a row replaced between authorization and
// commit is refused rather than written under a stale identity.
func (s *controlServer) setConversationScoped(ctx context.Context, req SetConversationRequest, resp *SetConversationResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if err := s.requireStateMutationAdmission(); err != nil {
			return err
		}
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
		return s.setConversationGuarded(req, resp, s.manager.sandboxSessionGuard(inst.ID, proj.repoID))
	}
	return s.SetConversation(req, resp)
}

// previewSessionScoped is the scoped wrapper for /v1/PreviewSession: the
// request names the session by stable id only, so authorization resolves that
// id inside the caller's project and the read is pinned to it.
func (s *controlServer) previewSessionScoped(ctx context.Context, req PreviewSessionRequest, resp *PreviewSessionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		_, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, "")
		if err != nil {
			return err
		}
		req.ID = inst.ID
	}
	return s.PreviewSession(req, resp)
}

// deliverPromptScoped is the scoped wrapper for /v1/DeliverPrompt, the
// create-or-send behind `af sessions send-prompt --create`. The project path
// is the owner's (a sandbox cannot name a daemon host path), the session claim
// is the credential's own session, and the auto-created target records the
// sandbox as its creator — the same provenance createSessionScoped stamps.
func (s *controlServer) deliverPromptScoped(ctx context.Context, req DeliverPromptRequest, resp *DeliverPromptResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		req.RepoPath = proj.path
		req.SessionID = owner
		req.SandboxOwner = owner
	}
	return s.DeliverPrompt(req, resp)
}

// pruneSessionsScoped is the scoped wrapper for /v1/PruneSessions: the repo
// scope is the caller's own project — `all` is cleared rather than honored,
// since the sandbox's project is the only scope the credential owns.
func (s *controlServer) pruneSessionsScoped(ctx context.Context, req PruneSessionsRequest, resp *PruneSessionsResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		req.RepoID = proj.repoID
		req.All = false
	}
	return s.pruneSessions(ctx, req, resp)
}

// listBackendsScoped is the scoped wrapper for /v1/ListBackends: the repo the
// backends answer for is the caller's project, never a caller-supplied path.
func (s *controlServer) listBackendsScoped(ctx context.Context, req ListBackendsRequest, resp *ListBackendsResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		req.RepoPath = proj.path
	}
	return s.ListBackends(req, resp)
}

// listProgramsScoped is the scoped wrapper for /v1/ListPrograms: RepoPath only
// sharpens the reported default, and it is bound to the caller's project.
func (s *controlServer) listProgramsScoped(ctx context.Context, req ListProgramsRequest, resp *ListProgramsResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		req.RepoPath = proj.path
	}
	return s.ListPrograms(req, resp)
}

// --- tab verbs ---------------------------------------------------------------

func (s *controlServer) createTabScoped(ctx context.Context, req CreateTabRequest, resp *CreateTabResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.CreateTab(req, resp)
}

func (s *controlServer) closeTabScoped(ctx context.Context, req CloseTabRequest, resp *CloseTabResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.closeTab(ctx, req, resp)
}

func (s *controlServer) renameTabScoped(ctx context.Context, req RenameTabRequest, resp *RenameTabResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.RenameTab(req, resp)
}

func (s *controlServer) reorderTabScoped(ctx context.Context, req ReorderTabRequest, resp *ReorderTabResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	return s.ReorderTab(req, resp)
}

// --- CreateSession -----------------------------------------------------------

func (s *controlServer) createSessionScoped(ctx context.Context, req CreateSessionRequest, resp *CreateSessionResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		// The hook lane's account rule is checked inside createSession
		// (gateAgentCredentialedHookCreate), where the resolved account and
		// backend kind are known; the push half stamps below and re-derives
		// there.
		// The project is the owner's, never the caller's: the sandbox's own
		// working directory is not a path on this host.
		req.RepoPath = proj.path
		// Durable provenance: the credential names who created the session —
		// the row records it, the parent stamps from it, and the generic
		// credential-lending rules read it (#5571 W7.8).
		req.CreatedBySandbox = owner
		// A backend the enum does not name is the create's own refusal — but
		// the daemon's "unknown backend %q" detail echoes the raw value into
		// the response body, where a layout-shaped guess would be answered
		// differently from an absent one (#6014's oracle class). Refused here
		// with the echo withheld: the closed enum still comes back, as
		// actionable as the operator's error.
		if req.Backend != "" {
			if _, err := session.ParseBackendKind(req.Backend); err != nil {
				return fmt.Errorf("unknown backend (valid: %s)", config.SupportedBackendsString())
			}
		}
		// Everything else is parity with a local create: any backend the
		// project resolves, any account, --here. The one generic rule a hook
		// create still carries is the credential licence (#8267): the creator's
		// push eligibility is evaluated and stamped on the row at EVERY sandbox
		// hook create, whatever the licence reads now, because the licence
		// resolves live per request — a lane dispatched while it was off must
		// not gain credentials when the operator turns it on. While the licence
		// IS on the same verdict refuses the create outright — a creator the
		// operator's own rules would not lend to must not launder that
		// authority through a session it creates and then prompts.
		if verdict, applies := s.manager.hookVerdictForSandboxCreate(req, proj.path); applies {
			if verdict != nil && hookPushLicenceForRoot(ctx, proj.path) {
				return verdict
			}
			req.creatorPushEligible = verdict == nil
		}
		create := s.createSession
		if s.createSessionFn != nil {
			create = s.createSessionFn
		}
		if err := create(ctx, req, resp); err != nil {
			return err
		}
		// The create response is the manager's complete InstanceData: the
		// daemon-host repository path, worktree and tmux name. A sandbox gets the
		// same projection the snapshot paths give it (#5888).
		projectSandboxCreateResponse(resp)
		return nil
	}
	return s.createSession(ctx, req, resp)
}

// projectSandboxCreateResponse narrows a create response to what a sandbox may
// learn about the session it just started (#5888).
//
// Host is the one field this preserves that sandboxSafeInstanceData withholds.
// The shared snapshot projection (projectRowsForSandbox) projects every session in
// the owner's project, so returning Host there would leak operator-chosen host
// aliases from sibling sessions this sandbox did not create. Here the row is the
// session the sandbox itself just started with --host, so the host is the caller's
// own pick, and the create's post-create guard (api/sessions.go) audits what came
// BACK against it — withholding it here would report a false "daemon did not record
// host" skew failure for every sandbox-credentialed create.
//
// BackendNote is withheld: it is about the host user's own default_backend,
// which a sandboxed session did not set and cannot change.
func projectSandboxCreateResponse(resp *CreateSessionResponse) {
	host := resp.Instance.Host
	resp.Instance = sandboxSafeInstanceData(resp.Instance)
	resp.Instance.Host = host
	resp.BackendNote = ""
}

// --- tasks -------------------------------------------------------------------

// stampSandboxTask binds a sandbox-created task to its owner and project, over
// anything the caller sent. The owner it sets keeps this record saying what
// will be stored, but the store does not depend on it: AddTaskChecked clears
// any client-supplied owner and re-stamps the one s.addTask reads from the
// credential (#7048). The project is stamped likewise — the caller's own
// project_path cannot name a path on the daemon host. Every other field is the
// caller's, as a local agent's add carries it: any trigger shape, a target
// session, a host pick, an on_complete policy.
func stampSandboxTask(t task.Task, owner string, proj sandboxProject) task.Task {
	t.ProjectPath, t.RepoID = proj.path, ""
	t.SandboxOwner = owner
	return t
}

func (s *controlServer) addTaskScoped(ctx context.Context, req AddTaskRequest, resp *AddTaskResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		proj, err := s.manager.sandboxProjectOf(owner)
		if err != nil {
			return err
		}
		req.Actor = fmt.Sprintf("sandbox session %s", owner)
		req.Task = stampSandboxTask(req.Task, owner, proj)
		if err := s.addTask(ctx, req, resp); err != nil {
			return err
		}
		// The stored record returned to the caller is the sandbox-safe
		// projection: the full row carries the daemon's project path and bound
		// repo id.
		if resp.Task != nil {
			safe := sandboxSafeTask(*resp.Task)
			resp.Task = &safe
		}
		return nil
	}
	return s.addTask(ctx, req, resp)
}

// sandboxTaskInProject reports whether t belongs to the owner's project. It keys
// on the task's retained RepoID — the project's identity — and never on its
// path, which can be rebound or reused. A task with no retained RepoID is not
// provably in any project and fails closed.
func sandboxTaskInProject(t task.Task, proj sandboxProject) bool {
	return t.RepoID != "" && t.RepoID == proj.repoID
}

func (s *controlServer) listTasksScoped(ctx context.Context, req ListTasksRequest, resp *ListTasksResponse) error {
	owner, ok := sandboxOwner(ctx)
	if !ok {
		return s.ListTasks(req, resp)
	}
	// Scope first: a credential that is not tracked learns nothing from the
	// scheduler's own state.
	proj, err := s.manager.sandboxProjectOf(owner)
	if err != nil {
		return err
	}
	if err := s.ListTasks(req, resp); err != nil {
		return err
	}
	kept := make([]task.Task, 0, len(resp.Tasks))
	for _, t := range resp.Tasks {
		// Every kept record is projected: the full record carries the daemon's
		// absolute project path and repo id.
		if sandboxTaskInProject(t, proj) {
			kept = append(kept, sandboxSafeTask(t))
		}
	}
	resp.Tasks = kept
	return nil
}

// sandboxSafeTask projects a task to what a sandbox may learn about it. Built by
// CONSTRUCTION, like sandboxSafeInstanceData: a field added to task.Task later is
// withheld until someone decides otherwise. Withheld: ProjectPath, RepoID,
// SandboxOwner and the audit trail — the daemon's absolute path, the retained
// project identity, internal provenance, and free-form actor text. The rest is
// the task itself, the same shape a local agent's `af tasks list` returns,
// except last_run_status and last_failed_run_status, which are projected to
// their closed heads (the tail is free-form daemon text that can embed a path).
func sandboxSafeTask(t task.Task) task.Task {
	return task.Task{
		ID:                      t.ID,
		Name:                    t.Name,
		Prompt:                  t.Prompt,
		CronExpr:                t.CronExpr,
		WatchCmd:                t.WatchCmd,
		TargetSession:           t.TargetSession,
		MaxConcurrentRuns:       t.MaxConcurrentRuns,
		OnComplete:              t.OnComplete,
		Deliver:                 t.Deliver,
		Host:                    t.Host,
		Program:                 t.Program,
		Enabled:                 t.Enabled,
		CreatedAt:               t.CreatedAt,
		LastRunAt:               t.LastRunAt,
		LastRunStatus:           sandboxRunStatusHead(t.LastRunStatus),
		LastRunTarget:           t.LastRunTarget,
		LastRunID:               t.LastRunID,
		LastRunStartedAt:        t.LastRunStartedAt,
		LastFailedRunAt:         t.LastFailedRunAt,
		LastFailedRunStatus:     sandboxRunStatusHead(t.LastFailedRunStatus),
		AddedBy:                 t.AddedBy,
		Overdue:                 t.Overdue,
		MissedOccurrences:       t.MissedOccurrences,
		MissedOccurrencesCapped: t.MissedOccurrencesCapped,
		Unschedulable:           t.Unschedulable,
		UnschedulableReason:     t.UnschedulableReason,
		Unassessable:            t.Unassessable,
		NextRunAt:               t.NextRunAt,
		NextRunFar:              t.NextRunFar,
		Arming:                  t.Arming,
		Ordinal:                 t.Ordinal,
	}
}

// testHookSandboxRemoveAfterPrecheck runs between a scoped task verb's early
// refusal and the locked operation, so a test can rebind or convert the task
// there.
var testHookSandboxRemoveAfterPrecheck func()

// sandboxTaskUnavailable is the ONE answer a scoped task verb gives for a task
// that does not exist or belongs to another project: the id space is not an
// existence oracle.
func sandboxTaskUnavailable() error {
	return sandboxRefusal("that task is not available to this credential")
}

// precheckSandboxTask loads the task req names and requires it to live in the
// owner's project, then rewrites the request's expectation to pin the record
// this check read. The caller's own expectation is never consulted: a sandbox
// cannot name the daemon's path, so ProjectExpectation's string compare could
// only ever be composed from the withheld field the projection omits. The
// daemon instead substitutes the binding it just authorized, and the store's
// own CAS (Verify inside the locked operation, on the record it mutates)
// refuses the write if the row is rebound between this read and the write —
// the same atomicity the remove path gets from its under-lock admit.
func (m *Manager) precheckSandboxTask(owner, id string) (task.Task, sandboxProject, error) {
	proj, err := m.sandboxProjectOf(owner)
	if err != nil {
		return task.Task{}, sandboxProject{}, err
	}
	t, err := task.GetTask(id)
	if err != nil || !sandboxTaskInProject(*t, proj) {
		return task.Task{}, sandboxProject{}, sandboxTaskUnavailable()
	}
	return *t, proj, nil
}

func (s *controlServer) removeTaskScoped(ctx context.Context, req RemoveTaskRequest, resp *RemoveTaskResponse) error {
	owner, ok := sandboxOwner(ctx)
	if !ok {
		return s.RemoveTask(req, resp)
	}
	// Scope before existence, with ONE answer: a task that does not exist and
	// one in another project are the same refusal, so the id space is not an
	// oracle. This early read only decides which refusal the caller sees; it
	// authorizes nothing — the locked removal re-runs the admission predicate
	// on the record it loads itself.
	proj, err := s.manager.sandboxProjectOf(owner)
	if err != nil {
		return err
	}
	admit := func(t task.Task) error {
		if !sandboxTaskInProject(t, proj) {
			return sandboxTaskUnavailable()
		}
		return nil
	}
	if _, err := task.GetTask(req.ID); err != nil {
		return sandboxTaskUnavailable()
	}
	if testHookSandboxRemoveAfterPrecheck != nil {
		testHookSandboxRemoveAfterPrecheck()
	}
	req.Expect = task.ProjectExpectation{}
	if err := s.removeTask(req, resp, admit); err != nil {
		var nf *task.NotFoundError
		if errors.As(err, &nf) {
			return sandboxTaskUnavailable()
		}
		return err
	}
	return nil
}

// updateTaskScoped is the scoped wrapper for /v1/UpdateTask. The project check
// reads the CURRENT record; ProjectExpectation then pins it so the locked
// merge refuses if the row moved. A project_path patch is dropped rather than
// consulted: a sandbox can never spell a daemon host path, and resolving the
// patch — vs refusing it — would make "does this path live in my checkout" a
// layout-membership oracle the response boundary is built to close.
func (s *controlServer) updateTaskScoped(ctx context.Context, req UpdateTaskRequest, resp *UpdateTaskResponse) error {
	owner, ok := sandboxOwner(ctx)
	if !ok {
		return s.updateTask(ctx, req, resp)
	}
	existing, _, err := s.manager.precheckSandboxTask(owner, req.ID)
	if err != nil {
		return err
	}
	req.Update.ProjectPath = nil
	// An executable edit — what a run launches (prompt, watch_cmd), where it
	// lands (target_session, host), or what governs the session it spawns
	// (program, on_complete) — makes the sandbox the spawn's creator. Left at
	// the row's original owner, an operator task rewritten by a sandbox would
	// stamp operator-created onto a session the sandbox authored: in a
	// hook-backend project under the licence, a credentialed create the
	// caller's own direct create refuses would sail through the spawn (Codex
	// P1). Metadata edits — name, cron schedule, enabled, the caps — change
	// no launchable content and keep the original author.
	if u := req.Update; u.Prompt != nil || u.WatchCmd != nil || u.TargetSession != nil ||
		u.Host != nil || u.Program != nil || u.OnComplete != nil {
		req.Update.SandboxOwner = &owner
	}
	req.Expect = task.ExpectProject(existing)
	req.Actor = fmt.Sprintf("sandbox session %s", owner)
	if testHookSandboxRemoveAfterPrecheck != nil {
		testHookSandboxRemoveAfterPrecheck()
	}
	if err := s.updateTask(ctx, req, resp); err != nil {
		var nf *task.NotFoundError
		if errors.As(err, &nf) {
			return sandboxTaskUnavailable()
		}
		return err
	}
	resp.Task = sandboxSafeTask(resp.Task)
	return nil
}

// triggerTaskScoped is the scoped wrapper for /v1/TriggerTask: the expectation
// substitution above is what keeps the fire atomic with the authorization.
func (s *controlServer) triggerTaskScoped(ctx context.Context, req TriggerTaskRequest, resp *TriggerTaskResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		existing, _, err := s.manager.precheckSandboxTask(owner, req.ID)
		if err != nil {
			return err
		}
		req.Expect = task.ExpectProject(existing)
		req.Actor = fmt.Sprintf("sandbox session %s", owner)
	}
	return s.triggerTask(ctx, req, resp)
}

// restartTaskScoped is the scoped wrapper for /v1/RestartTask.
func (s *controlServer) restartTaskScoped(ctx context.Context, req RestartTaskRequest, resp *RestartTaskResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		existing, _, err := s.manager.precheckSandboxTask(owner, req.ID)
		if err != nil {
			return err
		}
		req.Expect = task.ExpectProject(existing)
	}
	return s.RestartTask(req, resp)
}

// sandboxSessionStillAuthorized is the re-check every scoped session mutation
// runs on the instance it is about to act on, under the lock that performs the
// action: it is still the authorized session (by ID, never by title).
func sandboxSessionStillAuthorized(inst *session.Instance, id string) error {
	if inst == nil || id == "" || inst.ID != id {
		return sandboxRefusal("that session is not available to this credential")
	}
	return nil
}

// sandboxSessionGuard is sandboxSessionStillAuthorized plus the project check,
// shaped for the send path, which also learns the repo it resolved.
func (m *Manager) sandboxSessionGuard(id, repoID string) func(*session.Instance, string) error {
	return func(inst *session.Instance, resolvedRepo string) error {
		if err := sandboxSessionStillAuthorized(inst, id); err != nil {
			return err
		}
		if resolvedRepo != repoID {
			return sandboxRefusal("that session is not available to this credential")
		}
		return nil
	}
}
