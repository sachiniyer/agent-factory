package apiclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/projectclone"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// This file grows the HTTP client past the read-only Snapshot path (PR2) onto
// the full control + task surface the TUI drives (#1592 Phase 2 PR3). Each
// method is the HTTP twin of the identically-named net/rpc client wrapper the
// daemon package used to expose: same request/response structs, same return
// shape, so a caller swaps `daemon.X(req)` for `client.X(req)` with no other
// change and gets byte-identical results (the envelope guarantees parity). The
// TUI is the first full consumer — it now routes create/kill/archive/restore/
// tab/task/poll-pause/limit-resume through here instead of net/rpc, so
// the gob control client stays only for CLI/internal callers.

// CreateSession asks the daemon to create, start, and persist a session.
func (c *Client) CreateSession(req daemon.CreateSessionRequest) (*session.InstanceData, error) {
	resp, err := c.CreateSessionWithResponse(req)
	if resp == nil {
		return nil, err
	}
	return &resp.Instance, err
}

// CreateSessionWithResponse is CreateSession returning the whole response, for
// the caller that reports its BackendNote (#5571 W10.6).
func (c *Client) CreateSessionWithResponse(req daemon.CreateSessionRequest) (*daemon.CreateSessionResponse, error) {
	var resp daemon.CreateSessionResponse
	err := c.call("CreateSession", req, &resp)
	// call() classifies a committed outcome generically; keep the payload on
	// that path — a retained failed create (#3233) still has a durable row the
	// caller may need to address. Only a clean failure has nothing to return.
	if err != nil && !IsMutationCommitted(err) {
		return nil, err
	}
	return &resp, err
}

// KillSession asks the daemon to kill a session and remove it from storage.
//
// It takes a ctx — unlike its siblings — because it is the one control call whose
// caller cannot survive waiting forever: the TUI fences the row with an in-flight
// OpKilling that only this call's reply clears, so a daemon that accepts the
// request and never answers strands the row in `Deleting` permanently. See
// callCtx for why the local socket has no deadline of its own.
func (c *Client) KillSession(ctx context.Context, req daemon.KillSessionRequest) error {
	_, err := c.KillSessionKept(ctx, req)
	return err
}

// KillSessionKept is KillSession that also returns the branch the kill left in
// place in the repo (#6233).
func (c *Client) KillSessionKept(ctx context.Context, req daemon.KillSessionRequest) (session.KeptBranch, error) {
	var resp daemon.KillSessionResponse
	err := c.callCtxMin(ctx, KillWakeBudget(), "KillSession", req, &resp)
	return resp.KeptBranch, err
}

// KillSessionForget is the `kill --forget-record` call (#8265): it returns the
// response's left-in-place report — the workspace the record drop did not
// touch, its occupant, and the note — which a refused or pre-flag daemon
// leaves nil.
//
// It is a DISTINCT route, not a flag on KillSession: the route's existence is
// the capability check. A daemon that predates it answers 404 —
// RouteNotServedError — which proves the escape hatch is unsupported where a
// silently-ignored request field never could: such a daemon would have run
// the REAL kill, the exact opposite of "nothing on disk" (#8286 Codex; the
// same argument as RebindProjectGuarded, #4822). The refusal names the
// upgrade remedy.
func (c *Client) KillSessionForget(ctx context.Context, req daemon.ForgetSessionRecordRequest) (*daemon.ForgetRecordInfo, error) {
	var resp daemon.ForgetSessionRecordResponse
	err := c.callCtx(ctx, "ForgetSessionRecord", req, &resp)
	if IsRouteNotServed(err) {
		return nil, fmt.Errorf("this daemon does not support kill --forget-record (upgrade the daemon), so the request was not sent — the record was kept and nothing on disk was touched")
	}
	return resp.ForgetRecord, err
}

// WorkspaceFacts asks the daemon to measure an off-box session's workspace for
// its kill confirmation (#5571 W8.2). It takes a ctx because the measurement
// crosses to another host and the kill dialog waits on it.
func (c *Client) WorkspaceFacts(ctx context.Context, req daemon.WorkspaceFactsRequest) (daemon.WorkspaceFactsResponse, error) {
	var resp daemon.WorkspaceFactsResponse
	err := c.callCtxMin(ctx, resumeAwareFloor(), "WorkspaceFacts", req, &resp)
	return resp, err
}

// ArchiveSession asks the daemon to archive a session (#1028) and returns the
// relocated worktree's new path alongside where an off-box session's work lives
// (the preserved directory on its host, or the pushed branch — #5571 W8.5) and
// the committed post-archive row (#8260). The workspace and the row are the
// authoritative values the daemon computed and returned; the CLI threads them
// straight to its output instead of re-deriving them through a snapshot
// read-back whose sandbox projection strips fields (#5804). A daemon that
// predates the row field leaves it zero — the caller falls back to the
// read-back.
func (c *Client) ArchiveSession(req daemon.ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
	var resp daemon.ArchiveSessionResponse
	err := c.callCtxMin(context.Background(), resumeAwareFloor(), "ArchiveSession", req, &resp)
	// call() classifies a committed outcome generically; this only keeps the
	// payload, which a committed archive still needs to report where it landed.
	if err != nil && !IsMutationCommitted(err) {
		return "", nil, session.InstanceData{}, err
	}
	return resp.ArchivedPath, resp.ArchivedWorkspace, resp.Instance, err
}

// RestoreSession asks the daemon to restore an archived, Lost, or Dead session.
func (c *Client) RestoreSession(req daemon.RestoreSessionRequest) (string, error) {
	var resp daemon.RestoreSessionResponse
	err := c.callCtxMin(context.Background(), resumeAwareFloor(), "RestoreSession", req, &resp)
	if err != nil && !IsMutationCommitted(err) {
		return "", err
	}
	return resp.WorktreePath, err
}

// DeleteProject asks the daemon to delete a project (#1735): archive its live
// sessions (restorable) and tear down in-place ones. Returns the daemon's
// response (archived/killed counts).
func (c *Client) DeleteProject(req daemon.DeleteProjectRequest) (daemon.DeleteProjectResponse, error) {
	var resp daemon.DeleteProjectResponse
	err := c.call("DeleteProject", req, &resp)
	if err != nil && !IsMutationCommitted(err) {
		return daemon.DeleteProjectResponse{}, err
	}
	return resp, err
}

// PruneSessions asks the daemon to enumerate reclaimable archived sessions —
// strictly a read (#5136). This is the remote-daemon route for
// `af sessions prune`: when --daemon-url/AF_DAEMON_URL names a remote, the
// request must cross the wire — the local control socket would report the
// WRONG host's archives.
//
// A request carrying ForgetRecord goes to a DISTINCT route: the route's
// existence is the capability check (#8286 — the same argument as
// KillSessionForget and RebindProjectGuarded). A pre-flag daemon answers 404
// — RouteNotServedError — where it would otherwise have decoded the request
// without forget_only: an apply bound only by forget_only would arrive with
// only EMPTY and read as an UNRESTRICTED plan-and-apply. The refusal names
// the upgrade remedy.
func (c *Client) PruneSessions(req daemon.PruneSessionsRequest) (daemon.PruneSessionsResponse, error) {
	var resp daemon.PruneSessionsResponse
	route := "PruneSessions"
	if req.ForgetRecord {
		route = "PruneSessionsForgetRecord"
	}
	err := c.call(route, req, &resp)
	if IsRouteNotServed(err) && req.ForgetRecord {
		return daemon.PruneSessionsResponse{}, fmt.Errorf("this daemon does not support prune --forget-record (upgrade the daemon), so the request was not sent — nothing was deleted or forgotten")
	}
	if err != nil {
		return daemon.PruneSessionsResponse{}, err
	}
	return resp, nil
}

// ResumeFromLimit asks the daemon to resume a usage-limit-blocked session
// (#1146) — the action behind the TUI's `c` key and the web's Retry button.
// The CLI reaches the same public handler over its gob control transport. The
// response travels with the error so its conversation outcome (#6768) survives
// the not-performed and committed paths.
func (c *Client) ResumeFromLimit(req daemon.ResumeFromLimitRequest) (daemon.ResumeFromLimitResponse, error) {
	var resp daemon.ResumeFromLimitResponse
	if err := c.call("ResumeFromLimit", req, &resp); err != nil {
		return resp, err
	}
	if !resp.OK {
		return resp, fmt.Errorf("resume was not performed: %s", resp.Reason)
	}
	return resp, nil
}

// SetConversation asks the daemon to validate and record a provider
// conversation id on a session's Agent tab (#6769) — the repair for a Codex
// conversation af never captured or recorded stale. A pre-verb daemon refuses
// loudly (route not served) rather than write an unvalidated id.
func (c *Client) SetConversation(req daemon.SetConversationRequest) error {
	var resp daemon.SetConversationResponse
	err := c.call("SetConversation", req, &resp)
	if IsRouteNotServed(err) {
		return fmt.Errorf("this daemon does not support set-conversation (upgrade the daemon), so the session's recorded conversation was left untouched")
	}
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("the conversation was not recorded: %s", resp.Reason)
	}
	return nil
}

// ConfirmHandoffDelivery asks the daemon to retire a pending handoff mission
// on the operator's attestation that it already landed (#4429) — the "mark
// delivered" exit for a sent-unverified or could-not-confirm verdict, and the
// supported way out of a startup-unknown wedge. It never resends: a daemon
// predating the verb refuses loudly (route not served) rather than run a retry
// against a mission that may already be executing.
func (c *Client) ConfirmHandoffDelivery(req daemon.ConfirmHandoffDeliveryRequest) (daemon.ConfirmHandoffDeliveryResponse, error) {
	var resp daemon.ConfirmHandoffDeliveryResponse
	err := c.call("ConfirmHandoffDelivery", req, &resp)
	if IsRouteNotServed(err) {
		return resp, fmt.Errorf("this daemon does not support confirming a handoff delivery (upgrade the daemon), so the pending mission was left untouched")
	}
	if err != nil {
		return resp, err
	}
	if !resp.OK {
		return resp, fmt.Errorf("delivery was not confirmed: %s", resp.Reason)
	}
	return resp, nil
}

// CheckSessionMove asks whether a session can move to req.Backend now, moving
// nothing (#8656): every refusal, and a move back's ignored files, as data.
func (c *Client) CheckSessionMove(req daemon.HandoffSessionRequest) (daemon.CheckSessionMoveResponse, error) {
	var resp daemon.CheckSessionMoveResponse
	err := c.callCtxMin(context.Background(), daemon.MoveCheckBudget, daemon.CheckSessionMoveMethod, req, &resp)
	if IsRouteNotServed(err) {
		return daemon.CheckSessionMoveResponse{}, daemon.ErrBackendMoveUnsupported
	}
	return resp, err
}

// HandoffSession asks the daemon to continue a session under a different agent,
// in place (#2013) — the TUI's handoff action. Returns the swap the daemon
// actually performed (outgoing agent, incoming agent, attribution boundary).
func (c *Client) HandoffSession(req daemon.HandoffSessionRequest) (daemon.HandoffSessionResponse, error) {
	var resp daemon.HandoffSessionResponse
	if strings.TrimSpace(req.Backend) != "" {
		err := c.callCtxMin(context.Background(), daemon.MoveCallBudget, daemon.BackendMoveHandoffMethod, req, &resp)
		if IsRouteNotServed(err) {
			return daemon.HandoffSessionResponse{}, daemon.ErrBackendMoveUnsupported
		}
		return resp, err
	}
	err := c.callCtxMin(context.Background(), resumeAwareFloor(), daemon.AccountAwareHandoffMethod, req, &resp)
	if IsRouteNotServed(err) {
		return daemon.HandoffSessionResponse{}, daemon.ErrAccountHandoffUnsupported
	}
	if err != nil && !IsMutationCommitted(err) {
		return daemon.HandoffSessionResponse{}, err
	}
	requestedAccount := strings.TrimSpace(req.Account)
	// A response that names no swap (To empty) is the daemon asserting nothing:
	// the off-box indeterminate arm, whose host state is unknown, answers so
	// with its own committed warning. The missing account echo is not an older
	// daemon there, and saying so would contradict that warning (#8768).
	if requestedAccount != "" && resp.To != "" && resp.ToAccount != requestedAccount {
		mismatch := &mutationCommittedError{detail: fmt.Sprintf("daemon did not honor the requested account %q (likely an older daemon — upgrade it); the runtime was already restarted, but the resulting credential identity is unknown because the source account label may have carried across agent namespaces", requestedAccount)}
		return resp, errors.Join(err, mismatch)
	}
	return resp, err
}

// CreateTab asks the daemon to spawn, persist, and report a new tab. The
// response object keeps its stable ID with the two independent names, so a
// caller cannot accidentally discard the destructive-addressing handle.
func (c *Client) CreateTab(req daemon.CreateTabRequest) (daemon.CreateTabResponse, error) {
	var resp daemon.CreateTabResponse
	err := c.callCtxMin(context.Background(), resumeAwareFloor(), "CreateTab", req, &resp)
	// call() classifies a committed outcome generically; keep the payload on
	// that path — a spawned tab whose rollback could not prove it absent
	// (#3237) still has a minted identity the caller may need to target.
	if err != nil && !IsMutationCommitted(err) {
		return daemon.CreateTabResponse{}, err
	}
	return resp, err
}

// CloseTab asks the daemon to close a non-agent tab and returns the resolved
// name of the tab that was closed.
func (c *Client) CloseTab(req daemon.CloseTabRequest) (string, error) {
	var resp daemon.CloseTabResponse
	if err := c.callCtxMin(context.Background(), resumeAwareFloor(), "CloseTab", req, &resp); err != nil {
		return "", err
	}
	return resp.Name, nil
}

// RenameTab asks the daemon to relabel one tab of an existing session and
// persist the roster (daemon.Manager.RenameTab over /v1/RenameTab). It returns
// the RESOLVED name — sanitized and collision-suffixed — which is what the
// caller must render and what the other tab verbs now address the tab by.
func (c *Client) RenameTab(req daemon.RenameTabRequest) (string, error) {
	var resp daemon.RenameTabResponse
	if err := c.callCtxMin(context.Background(), resumeAwareFloor(), "RenameTab", req, &resp); err != nil {
		return "", err
	}
	return resp.Name, nil
}

// ReorderTab asks the daemon to move one tab within a session's roster and
// returns the moved tab's name and resolved final index (#1813). It is the
// TUI's </> tab-move path — the same /v1/ReorderTab route the web's drag
// reorder calls (web/src/api.ts) and `af sessions tab-reorder` reaches over the
// gob control socket (daemon.ReorderTab), so all three surfaces permute one
// roster through one method.
func (c *Client) ReorderTab(req daemon.ReorderTabRequest) (daemon.ReorderTabResponse, error) {
	var resp daemon.ReorderTabResponse
	if err := c.callCtxMin(context.Background(), resumeAwareFloor(), "ReorderTab", req, &resp); err != nil {
		return daemon.ReorderTabResponse{}, err
	}
	return resp, nil
}

// SetAttention sets or clears a session's attention request over /v1/SetAttention
// — the same route the web clears it with, and the one `af sessions attention`
// reaches under a remote target or a sandbox credential.
func (c *Client) SetAttention(req daemon.SetAttentionRequest) (daemon.SetAttentionResponse, error) {
	var resp daemon.SetAttentionResponse
	if err := c.call("SetAttention", req, &resp); err != nil {
		return daemon.SetAttentionResponse{}, err
	}
	return resp, nil
}

// ReparentSession moves a session in the tree over /v1/ReparentSession — the
// route the web's move control uses, and the one `af sessions reparent`
// reaches under a remote target or a sandbox credential.
func (c *Client) ReparentSession(req daemon.ReparentSessionRequest) (daemon.ReparentSessionResponse, error) {
	var resp daemon.ReparentSessionResponse
	if err := c.call("ReparentSession", req, &resp); err != nil {
		return daemon.ReparentSessionResponse{}, err
	}
	return resp, nil
}

// PauseStatusPoll asks the daemon to pause its capture-pane liveness poll for
// one attached session (#1160). Best-effort attach coordination; it rides an
// internal (non-cataloged) route because it is daemon infra, not a public verb.
func (c *Client) PauseStatusPoll(req daemon.PauseStatusPollRequest) error {
	return c.call("PauseStatusPoll", req, &daemon.PauseStatusPollResponse{})
}

// ResumeStatusPoll asks the daemon to resume polling a session on a clean
// detach (#1160). Internal (non-cataloged) route, like PauseStatusPoll.
func (c *Client) ResumeStatusPoll(req daemon.ResumeStatusPollRequest) error {
	return c.call("ResumeStatusPoll", req, &daemon.ResumeStatusPollResponse{})
}

// AddTask asks the daemon to append a task and re-arm its schedule set. actor
// names the calling surface for the task's audit trail (#3623) — the TUI reaches
// the daemon over these same HTTP routes the web UI uses, so the transport alone
// cannot tell them apart and each client says which it is.
func (c *Client) AddTask(t task.Task, actor task.Actor) error {
	_, err := c.AddTaskResult(t, actor)
	return err
}

// AddTaskResult is AddTask returning the record the daemon stored, or nil when
// the daemon predates the field or answered a committed-with-warning error. For a
// remote target it also asks the daemon to validate the task's project path on its
// own host (#5859).
func (c *Client) AddTaskResult(t task.Task, actor task.Actor) (*task.Task, error) {
	var resp daemon.AddTaskResponse
	if err := c.call("AddTask", daemon.AddTaskRequest{Task: t, Actor: string(actor), ValidatePath: c.isRemote()}, &resp); err != nil {
		return nil, err
	}
	return resp.Task, nil
}

// UpdateTask asks the daemon to apply a field-level patch to the task with the
// given id and re-arm its schedule, returning the merged record (#1700). Only
// the patch's non-nil fields are written, so a single-field edit never clobbers
// a concurrent edit another client made to a different field.
//
// expect carries the project binding the caller authorized the id against
// (task.ExpectProject on the record it displayed), re-verified by the daemon
// atomically with the write — see task.ProjectExpectation (#3230). It is a
// required parameter, not an option: dropping it silently reopens the
// stale-authorization race the CAS exists to close.
//
// actor names the calling surface for the audit trail — see AddTask.
func (c *Client) UpdateTask(id string, update task.TaskUpdate, expect task.ProjectExpectation, actor task.Actor) (task.Task, error) {
	var resp daemon.UpdateTaskResponse
	if err := c.call("UpdateTask", daemon.UpdateTaskRequest{ID: id, Update: update, Expect: expect, Actor: string(actor), ValidatePath: c.isRemote()}, &resp); err != nil {
		return task.Task{}, err
	}
	return resp.Task, nil
}

// ListTasks returns the daemon's task list, every record carrying both halves
// of its schedule health: the derivation any reader can do, plus the LIVE
// arming state only the process holding the scheduler can observe (#3623).
//
// It is a read for the arming half specifically. A caller that already reads
// tasks.json itself — the TUI's automations rail does, every 750ms — keeps its
// own repo-scoped records as the definition and adopts only the observation,
// through task.ApplyLiveArming (#3626).
func (c *Client) ListTasks(ctx context.Context) ([]task.Task, error) {
	var resp daemon.ListTasksResponse
	// Context-bound, and that is not optional for this one. ListTasks takes the
	// task-control lock — the same lock every task mutation holds across its write
	// AND its scheduler reload — so it can legitimately block for seconds behind a
	// watch edit waiting out a SIGTERM-resistant watcher. The local socket carries
	// no overall deadline by design (see callCtx), so an unbounded call here would
	// wedge whatever goroutine is waiting on it (#3626 review).
	if err := c.callCtx(ctx, "ListTasks", daemon.ListTasksRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Tasks, nil
}

// RemoveTask asks the daemon to delete a task and re-arm its schedule. expect
// is the same required project compare-and-swap as UpdateTask's — this is the
// destructive verb the CAS most exists for (#3230).
func (c *Client) RemoveTask(id string, expect task.ProjectExpectation) error {
	return c.call("RemoveTask", daemon.RemoveTaskRequest{ID: id, Expect: expect}, &daemon.RemoveTaskResponse{})
}

// TriggerTask asks the daemon to fire a task now through the shared RunTask
// firing path (the same entrypoint the scheduler uses). expect is the same
// required project compare-and-swap as UpdateTask's (#3230).
// actor names the calling surface for the task's audit trail (#6318).
func (c *Client) TriggerTask(id string, expect task.ProjectExpectation, actor task.Actor) error {
	return c.call("TriggerTask", daemon.TriggerTaskRequest{ID: id, Expect: expect, Actor: string(actor)}, &daemon.TriggerTaskResponse{})
}

// RestartTask asks the daemon to stop one enabled watch command and start a
// single replacement, waiting until the old process tree is gone so an edited
// script is re-read without double-emitting events. expect is the same required
// project compare-and-swap as UpdateTask's (#3230).
//
// It completes the task set on this client. The other five twins predate it
// because the TUI has no restart affordance, so `af tasks restart` was the one
// verb with no HTTP path to a route the daemon has served since #2359. Routing
// the CLI's task group at a remote daemon (#3730) is what needed it — and
// RestartTask is the NEWEST of the six task routes, so it is the one a daemon
// old enough to be missing any of them is missing first. That caller refuses on
// RouteNotServedError rather than falling back to this machine.
func (c *Client) RestartTask(id string, expect task.ProjectExpectation) error {
	return c.call("RestartTask", daemon.RestartTaskRequest{ID: id, Expect: expect}, &daemon.RestartTaskResponse{})
}

// There is deliberately no ListOnComplete here (#3961). The daemon serves
// /v1/ListOnComplete for the web, whose task modal renders the lifecycle choices
// and their consequence text (web/src/api.ts listOnComplete); being TypeScript,
// it has no way to read them but over the wire. Go does: the handler only zips
// task.OnCompleteValues() together with task.OnCompleteHint(), both compiled-in
// constants, so anything that links apiclient links those too and computes a
// byte-identical answer with no round trip. The TUI takes exactly that path —
// ui/task_pane.go builds the "On done" row from task.OnCompleteValues() and
// ui/task_pane_edit.go renders the same hints — as does the CLI's
// `af tasks add/update --on-complete`. A wrapper here would be dead code whose
// only caller was its own test.
//
// Contrast ListBackends below, which IS a round trip: that answer is a property
// of the daemon's host and repo, so computing it locally would describe the
// wrong machine. A fixed enum carries no such host dependency. Add a wrapper the
// day the choices stop being constants and start depending on daemon state.

// SnapshotWithAlarms is Snapshot plus the persistent delivery-failure alarms
// carried on the same authoritative response (#1238). It is the TUI's read
// path: the session list and the alarm projection arrive from one call, so the
// alarm is a field on the snapshot, not a side channel. Plain Snapshot (which
// drops the alarms) stays the read path for CLI/API callers that only need the
// session list.
func (c *Client) SnapshotWithAlarms(req daemon.SnapshotRequest) (daemon.SnapshotResponse, error) {
	return c.SnapshotWithAlarmsCtx(context.Background(), req)
}

// SnapshotWithAlarmsCtx is SnapshotWithAlarms bounded by ctx. The local socket
// carries no request deadline of its own, so a caller that must not park a
// goroutine on a never-answered read — the rebind-conflict refresh, whose
// deadline re-arms an inert form — bounds the transport itself rather than
// only the wait on it (#4888 review).
func (c *Client) SnapshotWithAlarmsCtx(ctx context.Context, req daemon.SnapshotRequest) (daemon.SnapshotResponse, error) {
	var resp daemon.SnapshotResponse
	if err := c.callCtx(ctx, "Snapshot", req, &resp); err != nil {
		return daemon.SnapshotResponse{}, err
	}
	return resp, nil
}

// ListBackends asks the daemon which runtimes a create against this repo may
// select, with the tri-state availability answer per backend (#1933). It is the
// TUI's backend picker's only source of truth — the same route the web's picker
// calls, so both surfaces render one catalog computed in one place. HTTP twin of
// daemon.ListBackends, which `af sessions backends` takes over the gob socket
// (#2584): three transports, one controlServer.ListBackends, no second catalog.
//
// This one IS a round trip, unlike the in-process reads described below, and the
// difference is not stylistic: a backend's availability is a property of the box
// that will PROVISION it (is `docker` on its PATH? does the repo's config parse
// there?) and of the repo as the daemon sees it. apiclient.NewTargeted may point
// at a REMOTE daemon, so deriving the answer from the client's own host would
// confidently describe the wrong machine — the fabricated-answer failure the
// tri-state exists to prevent.
func (c *Client) ListBackends(req daemon.ListBackendsRequest) (daemon.ListBackendsResponse, error) {
	var resp daemon.ListBackendsResponse
	if err := c.call("ListBackends", req, &resp); err != nil {
		return daemon.ListBackendsResponse{}, err
	}
	return resp, nil
}

// CheckHost asks the daemon to probe a listed host (empty: every listed host)
// and record its readiness — POST /v1/CheckHost, the same route the web's
// Hosts section calls. It dials the host, so unlike ListBackends it is not
// free; the daemon refuses a name outside its own global host list before
// anything is dialed.
func (c *Client) CheckHost(req daemon.CheckHostRequest) (daemon.CheckHostResponse, error) {
	var resp daemon.CheckHostResponse
	if err := c.call("CheckHost", req, &resp); err != nil {
		return daemon.CheckHostResponse{}, err
	}
	return resp, nil
}

// ListPrograms reports the daemon host's program catalog and the default a
// program-less create resolves to for repoPath (#4889). For a remote target
// this is the only honest answer — the remote daemon's default_program is
// remote state the client's local config files cannot see.
func (c *Client) ListPrograms(repoPath string) (daemon.ListProgramsResponse, error) {
	var resp daemon.ListProgramsResponse
	req := daemon.ListProgramsRequest{RepoPath: repoPath}
	if err := c.call("ListPrograms", req, &resp); err != nil {
		return daemon.ListProgramsResponse{}, err
	}
	return resp, nil
}

// ListAccounts reads the daemon host's registered accounts and their logged-in
// state, plus the per-agent account defaults configured for repoPath (#3386).
// HTTP twin of ListAccounts.
//
// repoPath is optional and only sharpens the defaults: the registry and the
// roster are the daemon host's regardless of project.
func (c *Client) ListAccounts(agent, repoPath string) (daemon.ListAccountsResponse, error) {
	var resp daemon.ListAccountsResponse
	req := daemon.ListAccountsRequest{Agent: agent, RepoPath: repoPath}
	if err := c.call("ListAccounts", req, &resp); err != nil {
		return daemon.ListAccountsResponse{}, err
	}
	return resp, nil
}

// There is deliberately no AccountLogin wrapper here (#3949), for the same
// reason as ListProjects below: the daemon exposes the route and the web calls
// it over HTTP directly, but it has no Go consumer. The config pane's Accounts
// section reaches daemon.AccountLogin through the gob control client on the local
// socket, and that is the honest shape rather than an oversight — its response
// names a tmux session on the DAEMON'S host, so a client on another machine could
// read the outcome but could never attach to the pane. That is why both the pane
// and `af accounts login` refuse a remote daemon outright instead of pretending
// otherwise. ListAccounts above stays because the create flow's account picker
// has to ask the daemon the session will actually be created on
// (app/account_picker.go), as does the config pane's Accounts section (#3950).
//
// RegisterAccount was removed alongside AccountLogin in #3949 when neither had
// a Go consumer. Unlike login, registration needs no terminal on the daemon
// host: #3950 deliberately restores it for the config pane's remote target.

// QuotaReport reads the daemon host's per-agent usage/quota report (#2983) —
// the web's usage section and a remote `af quota` both render it. HTTP twin of
// daemon.QuotaReport: the daemon reads ITS host's session records, so the
// answer describes the daemon a remote client is actually pointed at — the
// local-records read `af quota` used to refuse for exactly that reason.
func (c *Client) QuotaReport() (daemon.QuotaReportResponse, error) {
	var resp daemon.QuotaReportResponse
	if err := c.call("QuotaReport", daemon.QuotaReportRequest{}, &resp); err != nil {
		return daemon.QuotaReportResponse{}, err
	}
	return resp, nil
}

// HandoffStatus reads the daemon host's auto-handoff rails state (#6776
// slice 5) — HTTP twin of daemon.HandoffStatus, so a remote
// `af accounts handoff status` describes the daemon it is pointed at.
func (c *Client) HandoffStatus() (daemon.HandoffStatusResponse, error) {
	var resp daemon.HandoffStatusResponse
	if err := c.call("HandoffStatus", daemon.HandoffStatusRequest{}, &resp); err != nil {
		return daemon.HandoffStatusResponse{}, err
	}
	return resp, nil
}

// HandoffReset clears one named auto-handoff rail record on the daemon host
// (#6776 slice 5) — HTTP twin of daemon.HandoffReset. One call is one
// mutation: c.call does not replay, so an uncertain transport answer is the
// caller's to surface, never resend behind the operator's back.
func (c *Client) HandoffReset(req daemon.HandoffResetRequest) (daemon.HandoffResetResponse, error) {
	var resp daemon.HandoffResetResponse
	if err := c.call("HandoffReset", req, &resp); err != nil {
		return daemon.HandoffResetResponse{}, err
	}
	return resp, nil
}

// RegisterAccount creates an account's credential directory on the daemon host
// without logging in, for the config pane's Accounts section.
func (c *Client) RegisterAccount(agent, name string) (daemon.RegisterAccountResponse, error) {
	var resp daemon.RegisterAccountResponse
	if err := c.call("RegisterAccount", daemon.RegisterAccountRequest{Agent: agent, Name: name}, &resp); err != nil {
		return daemon.RegisterAccountResponse{}, err
	}
	return resp, nil
}

// RegisterProject registers a git checkout as a durable project through the
// daemon (#2456) — the single-writer path the TUI's add-project action routes
// through. The path is
// resolved on the daemon's filesystem. HTTP twin of RegisterProject.
func (c *Client) RegisterProject(path string) (config.Project, error) {
	return c.registerProject(daemon.RegisterProjectRequest{Path: path})
}

// registerURLSlack is the transport margin added to the daemon's clone budget.
const registerURLSlack = time.Minute

// resumeAwareFloor is the REST budget floor for the synchronous calls that
// can land on a paused sandbox and wait out its wake inside the request —
// resume_cmd's contract budget (session.RemoteResumeBudget) plus the
// transport rebind and the op's own work after it. A request that outlives
// the generic REST bound this way does not report a failure for work the
// daemon still completes, where a retry would then duplicate it (#5571 W11).
// Read per call: the budget var is test-shrinkable.
func resumeAwareFloor() time.Duration {
	return session.RemoteResumeBudget() + time.Minute
}

// KillWakeBudget is how long a kill of a remote-hook session may legitimately
// take: a teardown that cannot reach its host runs resume_cmd and then tears
// down once more, all inside the request (#8339).
func KillWakeBudget() time.Duration {
	return resumeAwareFloor() + 2*time.Minute
}

// RegisterProjectURL asks the daemon to clone a git URL on ITS host, with its
// credentials, under its projects_root, and register the checkout (W9.10).
func (c *Client) RegisterProjectURL(url string) (config.Project, error) {
	return c.registerProject(daemon.RegisterProjectRequest{URL: url})
}

func (c *Client) registerProject(req daemon.RegisterProjectRequest) (config.Project, error) {
	var resp daemon.RegisterProjectResponse
	// A URL registration runs the clone inside the request, so the wait is
	// derived from the daemon's own clone budget rather than a private shorter
	// number that would report failure for a clone that then succeeds (#6093).
	wait := time.Duration(0)
	if req.URL != "" {
		wait = projectclone.Budget + registerURLSlack
	}
	if err := c.callCtxMin(context.Background(), wait, "RegisterProject", req, &resp); err != nil {
		return config.Project{}, err
	}
	return resp.Project, nil
}

// SetProjectColor sets or clears (empty color) a registered project's display
// color through the daemon — the single writer. HTTP twin of SetProjectColor.
func (c *Client) SetProjectColor(req daemon.SetProjectColorRequest) (config.Project, error) {
	var resp daemon.SetProjectColorResponse
	if err := c.call("SetProjectColor", req, &resp); err != nil {
		return config.Project{}, err
	}
	return resp.Project, nil
}

// RebindProject moves a registered project's stable identity to the checkout at
// path through the daemon — the single writer (#960) — which resolves the path
// on its own filesystem, refuses a root another project owns, and publishes
// projects.changed. HTTP twin of RebindProject.
//
// expectedRoot and expectedCheckoutID are the (root, checkout) pair the caller
// showed the user; the daemon applies the rebind only while the registry still
// records BOTH, and otherwise answers with a *ProjectReboundError (#4822 spec).
// Both empty means no precondition.
//
// A guarded send goes to RebindProjectGuarded: the ROUTE is the capability
// check, atomic with the mutation (#4888 review). A daemon that predates it
// answers its marked catch-all 404 — definitive proof the precondition would
// be ignored — mapped here to daemon.ErrGuardedRebindUnsupported; an
// intermediary's unmarked 404 stays UnconfirmedHTTPResponseError, since a proxy
// cannot prove the request did not reach a handler. No Ping probe decides:
// it is never affine with the mutation it predicts.
func (c *Client) RebindProject(id, expectedRoot, expectedCheckoutID, path string) (config.Project, error) {
	method := "RebindProject"
	if expectedRoot != "" || expectedCheckoutID != "" {
		method = "RebindProjectGuarded"
	}
	var resp daemon.RebindProjectResponse
	req := daemon.RebindProjectRequest{ID: id, Path: path, ExpectedRoot: expectedRoot, ExpectedCheckoutID: expectedCheckoutID}
	if err := c.call(method, req, &resp); err != nil {
		if method == "RebindProjectGuarded" && IsRouteNotServed(err) {
			return config.Project{}, daemon.ErrGuardedRebindUnsupported
		}
		return config.Project{}, err
	}
	return resp.Project, nil
}

// ProjectReboundError is the daemon's definitive refusal of a rebind whose
// expected root no longer matched the registry: another rebind landed first
// (apiproto.ErrorCodeProjectRebound, #4822). Nothing was written. Detail is the
// daemon's message, which names the root the project is bound to now.
type ProjectReboundError struct {
	Detail string
}

func (e *ProjectReboundError) Error() string { return e.Detail }

// IsProjectRebound reports whether err (or anything it wraps) is a
// ProjectReboundError.
func IsProjectRebound(err error) bool {
	var rebound *ProjectReboundError
	return errors.As(err, &rebound)
}

// SendPrompt asks the daemon to deliver a prompt to an existing session and
// returns the delivery observation, HTTP twin of daemon.SendPromptWithStatus. A
// daemon that predates the Status field answers without one; that proves only
// that submission returned, so it reports could-not-confirm rather than a
// manufactured "delivered".
func (c *Client) SendPrompt(req daemon.SendPromptRequest) (session.PromptDeliveryStatus, error) {
	var resp daemon.SendPromptResponse
	// A prompt to a paused sandbox waits out the wake inside the request —
	// resume_cmd's contract budget plus the transport rebind and the delivery
	// after it — so this call's floor clears the resume contract rather than
	// reporting a failure for a prompt the daemon still delivers (a retry
	// would then duplicate it) (#5571 W11).
	if err := c.callCtxMin(context.Background(), resumeAwareFloor(), "SendPrompt", req, &resp); err != nil {
		return session.PromptCouldNotConfirm, err
	}
	if !resp.Status.Valid() {
		return session.PromptCouldNotConfirm, nil
	}
	return resp.Status, nil
}

// ListProjects reads the daemon's own project registry (HTTP twin of
// config.ListProjects run on the daemon's host), so a remote `af projects list`
// describes the targeted machine rather than this one.
func (c *Client) ListProjects() ([]config.Project, error) {
	return c.ListProjectsContext(context.Background())
}

// ListProjectsContext is ListProjects bound to ctx, for a caller (the TUI's
// poll) that must be able to abandon the read.
func (c *Client) ListProjectsContext(ctx context.Context) ([]config.Project, error) {
	var resp daemon.ListProjectsResponse
	if err := c.callCtx(ctx, "ListProjects", daemon.ListProjectsRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Projects, nil
}

// FollowClaudeConversation sends af's Claude SessionStart hook report (#8670).
func (c *Client) FollowClaudeConversation(req daemon.FollowClaudeConversationRequest) (daemon.FollowClaudeConversationResponse, error) {
	var resp daemon.FollowClaudeConversationResponse
	err := c.call("FollowClaudeConversation", req, &resp)
	return resp, err
}
