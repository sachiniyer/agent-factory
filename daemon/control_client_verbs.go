package daemon

// The general control-plane client verbs: the callDaemon wrappers behind the
// session, tab, project, account, quota, and config-agent RPCs, split out of
// control_client.go so that file keeps the transport it owns (ensure/ping/call
// plumbing and wire-error classification) and the verb surface reads the way
// the server side already groups it (control_server_session_ops.go and kin,
// control_types_*.go for the request/response types). #1145

import (
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// CreateSession asks the daemon to create, start, and persist a session.
func CreateSession(req CreateSessionRequest) (*session.InstanceData, error) {
	resp, err := CreateSessionWithResponse(req)
	if resp == nil {
		return nil, err
	}
	return &resp.Instance, err
}

// CreateSessionWithResponse is CreateSession returning the whole response, for
// the caller that reports its BackendNote (#5571 W10.6).
func CreateSessionWithResponse(req CreateSessionRequest) (*CreateSessionResponse, error) {
	var resp CreateSessionResponse
	err := callDaemon("CreateSession", req, &resp)
	// callDaemon classifies the committed outcome generically; keep the payload
	// on that path — a retained failed create (#3233) still has a durable row
	// the CLI may need to report. Only a clean failure has nothing to return.
	if err != nil && !isMutationCommitted(err) {
		return nil, err
	}
	return &resp, err
}

// PingCapabilities asks the daemon for its Ping reply, ensuring one is running
// like every other control call. A client reads a capability bit from it before
// sending a field an older daemon would silently drop (HostPick).
func PingCapabilities() (PingResponse, error) {
	var resp PingResponse
	err := callDaemon("Ping", PingRequest{}, &resp)
	return resp, err
}

// ListBackends asks the daemon which runtimes a create against req.RepoPath may
// select, and which one an unspecified create resolves to. It is the read that
// makes CreateSession's Backend field choosable rather than guessable, and it
// answers from the same controlServer.ListBackends the web's picker reaches over
// /v1/ListBackends — one catalog, two transports, so the CLI and the web can
// never describe a repo's backends differently.
//
// Read-only: it provisions nothing and dials nothing. Like every other CLI
// control call it goes to the LOCAL daemon, which is the daemon that would serve
// the create it describes.
func ListBackends(req ListBackendsRequest) (ListBackendsResponse, error) {
	var resp ListBackendsResponse
	if err := callDaemon("ListBackends", req, &resp); err != nil {
		return ListBackendsResponse{}, err
	}
	return resp, nil
}

// CheckHost asks the daemon to probe a listed host (empty: every listed host)
// and record its readiness. It dials the host, so unlike ListBackends it is not
// free; the daemon refuses a name outside the global host list.
func CheckHost(req CheckHostRequest) (CheckHostResponse, error) {
	var resp CheckHostResponse
	if err := callDaemon("CheckHost", req, &resp); err != nil {
		return CheckHostResponse{}, err
	}
	return resp, nil
}

// CreateTab asks the daemon to spawn, persist, and report a new tab on an
// existing session. Returning the response object keeps the daemon-minted ID
// together with its resolved and tmux names across the gob transport.
func CreateTab(req CreateTabRequest) (CreateTabResponse, error) {
	var resp CreateTabResponse
	err := callDaemon("CreateTab", req, &resp)
	// callDaemon classifies the committed outcome generically; keep the payload
	// on that path — a spawned tab whose rollback could not prove it absent
	// (#3237) still has a minted identity the CLI must report so the survivor
	// can be targeted. Only a clean failure has nothing to return.
	if err != nil && !isMutationCommitted(err) {
		return CreateTabResponse{}, err
	}
	return resp, err
}

// CloseTab asks the daemon to close a non-agent tab on an existing session and
// returns the resolved name of the tab that was closed. It is the close-side
// counterpart of CreateTab.
func CloseTab(req CloseTabRequest) (string, error) {
	var resp CloseTabResponse
	if err := callDaemon("CloseTab", req, &resp); err != nil {
		return "", err
	}
	return resp.Name, nil
}

// RenameTab asks the daemon to relabel one tab of an existing session. It
// returns the RESOLVED name — sanitized and collision-suffixed — which is what
// the tab is actually called afterwards, so callers print that rather than the
// name that was requested.
func RenameTab(req RenameTabRequest) (string, error) {
	var resp RenameTabResponse
	if err := callDaemon("RenameTab", req, &resp); err != nil {
		return "", err
	}
	return resp.Name, nil
}

// ReorderTab asks the daemon to move one tab within a session's roster,
// returning the moved tab's name and its final index.
func ReorderTab(req ReorderTabRequest) (string, int, error) {
	var resp ReorderTabResponse
	if err := callDaemon("ReorderTab", req, &resp); err != nil {
		return "", 0, err
	}
	return resp.Name, resp.Index, nil
}

// The TUI's control + read path moved onto the HTTP apiclient in #1592 Phase 2
// PR3, so the net/rpc client wrappers only the TUI called — PauseStatusPoll, ResumeStatusPoll
// (here) and ResumeFromLimit /
// SnapshotWithAlarms (in limit.go / snapshot.go) — are gone.
// The controlServer handlers stay: the gob control socket still SERVES every
// verb for CLI/internal callers; only the TUI-only Go client wrappers were
// removed. The sessions read (SnapshotNoSpawn) moved to apiclient in Phase 2
// PR2; ListTasksNoSpawn below remains the CLI's non-spawning, instances-only
// read on net/rpc.

// ErrDaemonUnavailable signals that a non-spawning daemon read (e.g.
// ListTasksNoSpawn) found no reachable, ready daemon: the control socket is
// absent/refused or the daemon is still restoring instances (#829). It is the
// CLI read path's cue to fall back to reading off disk — never to spawn a
// daemon or to surface a transient RPC error from a read-only command
// (#1029 PR 2).
var ErrDaemonUnavailable = errors.New("daemon not available")

// ErrDaemonNotAnswering is the other half of ErrDaemonUnavailable (#6503): a
// daemon IS there — the socket accepted or half-accepted the request — but gave
// no authoritative answer: it is still restoring, the dial timed out under
// load, or the reply could not be decoded. ErrDaemonUnavailable means no daemon
// exists, where the on-disk records are the only truth there is; this means a
// live daemon whose in-memory state the disk may lag, so a fallback must not be
// presented as the answer for a scope the disk cannot vouch for.
var ErrDaemonNotAnswering = errors.New("daemon is running but did not give an authoritative answer")

// PreviewSessionSnapshot captures one session tab through the daemon's sole
// Preview handler and returns the WHOLE response, mirroring
// apiclient.PreviewSnapshot on the remote side. Unlike ListTasksNoSpawn,
// previewing a live terminal is an active read: it ensures the daemon is
// running and waits through daemon warm-up, just like the other session control
// calls.
//
// It returns everything because both transports already decode every field and
// only the old narrowing wrappers threw them away — so a caller that needs to
// know a capture was partial (#3169) had no way to ask, on either path. That
// narrowing wrapper (PreviewSession) kept no callers once api/sessions.go moved
// here, and #3734 removed it.
func PreviewSessionSnapshot(req PreviewRequest) (PreviewResponse, error) {
	var resp PreviewResponse
	if err := callDaemon("Preview", req, &resp); err != nil {
		return PreviewResponse{}, err
	}
	return resp, nil
}

// KillSession asks the daemon to kill a session and remove it from storage.
//
// callDaemon classifies the committed outcome generically. On the committed
// path the kill's durable tombstone landed but a post-commit
// teardown/storage/delete follow-up failed, and the tombstoned row is retained
// for the asynchronous reap — that is NOT a clean failure a caller may freely
// retry. Preserve the committed error (do not swallow it as nil) so the CLI's
// apiclient.IsMutationCommitted branch reports it as success-with-warning,
// the way ArchiveSession preserves its committed error for the same outcome
// class (#3252).
func KillSession(req KillSessionRequest) error {
	var resp KillSessionResponse
	err := callDaemon("KillSession", req, &resp)
	if err != nil && !isMutationCommitted(err) {
		return err // clean failure → caller hard-fails
	}
	return err // success (nil) OR committed path → caller classifies via IsMutationCommitted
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
func ArchiveSession(req ArchiveSessionRequest) (string, *session.ArchivedWorkspaceData, session.InstanceData, error) {
	var resp ArchiveSessionResponse
	err := callDaemon("ArchiveSession", req, &resp)
	// callDaemon classifies the committed outcome generically. Keep the payload
	// on that path: the archive IS durable, and the CLI still has to report
	// where it landed. Only a clean failure has no path to report.
	if err != nil && !isMutationCommitted(err) {
		return "", nil, session.InstanceData{}, err
	}
	return resp.ArchivedPath, resp.ArchivedWorkspace, resp.Instance, err
}

// ErrPruneForgetUnsupported is returned for a prune request carrying
// ForgetRecord sent to a daemon that predates it: that daemon drops
// forget_record/forget_only as unknown fields — and an apply bound only by
// forget_only would arrive with only EMPTY, which it reads as an
// UNRESTRICTED plan-and-apply (#8286). Refusing, with a message that names
// the upgrade path, beats believing the record removals were honored.
var ErrPruneForgetUnsupported = errors.New("this daemon predates prune --forget-record — upgrade it and run `af daemon restart`; nothing was deleted or forgotten")

// callPruneSessionsRPC sends a prune under the method name the request's
// flags picked. A var so tests can stand in a pre-flag daemon's "can't find
// method" answer without a real socket.
var callPruneSessionsRPC = func(method string, req PruneSessionsRequest, resp *PruneSessionsResponse) daemonCallAttempt {
	return callDaemonNoEnsureAttemptUntil(method, req, resp, time.Time{})
}

// PruneSessions asks the daemon to evaluate archived sessions against a
// prune request (#5136). Without req.Apply it is a strictly read-only dry-run
// listing; with it, the daemon deletes what that listing names (#5189).
//
// The read must NOT spawn a daemon (#5136 Codex round 6): a launch writes
// sockets, locks, and logs and runs session recovery — far more side effects
// than a listing justifies. The no-ensure attempt dials the existing socket
// only; a dial that never reached the handler reports as ErrDaemonUnavailable
// (raw dial errors would leak socket paths into user-facing output), while a
// handler-side error — validation, readiness — stays verbatim.
//
// A request carrying ForgetRecord goes to PruneSessionsForgetRecord: the
// METHOD NAME is the capability check, atomic with the mutation (#8286) —
// the same argument as RebindProjectGuarded (#4822). A pre-flag daemon
// answers "can't find method" — definitive proof it would have decoded the
// request without forget_only — which maps to ErrPruneForgetUnsupported. No
// Ping probe decides: a probe is never affine with the mutation it predicts
// (#4888 review).
func PruneSessions(req PruneSessionsRequest) (PruneSessionsResponse, error) {
	method := "PruneSessions"
	if req.ForgetRecord {
		method = "PruneSessionsForgetRecord"
	}
	var resp PruneSessionsResponse
	attempt := callPruneSessionsRPC(method, req, &resp)
	if attempt.err != nil {
		if method == "PruneSessionsForgetRecord" && isRPCMethodNotFoundErr(attempt.err) {
			return PruneSessionsResponse{}, ErrPruneForgetUnsupported
		}
		if !attempt.requestStarted {
			// Only a daemon that is absent (no socket, connection refused) is
			// "unavailable". A socket path that cannot be formed or a permission
			// error is not fixed by starting the daemon, so it keeps its own
			// words (#5189).
			if isDaemonAbsentErr(attempt.err) {
				return PruneSessionsResponse{}, ErrDaemonUnavailable
			}
			return PruneSessionsResponse{}, fmt.Errorf("could not reach the daemon's control socket: %w", attempt.err)
		}
		return PruneSessionsResponse{}, attempt.err
	}
	return resp, nil
}

// RestoreSession asks the daemon to restore an archived, Lost, or Dead session.
func RestoreSession(req RestoreSessionRequest) (string, error) {
	var resp RestoreSessionResponse
	err := callDaemon("RestoreSession", req, &resp)
	if err != nil && !isMutationCommitted(err) {
		return "", err
	}
	return resp.WorktreePath, err
}

// DeleteProject asks the daemon to delete a project (#1735): archive its live
// sessions (restorable), and tear down any in-place ones.
// opt-in. Returns how many sessions were archived and how many were torn down.
func DeleteProject(req DeleteProjectRequest) (DeleteProjectResponse, error) {
	var resp DeleteProjectResponse
	err := callDaemon("DeleteProject", req, &resp)
	// Keep the payload on the committed path, as ArchiveSession does: the
	// deletion IS durable, and api/projects.go prints the archived/killed counts
	// and deregistration state from exactly this response.
	if err != nil && !isMutationCommitted(err) {
		return DeleteProjectResponse{}, err
	}
	return resp, err
}

// RegisterProject asks the daemon to register a git checkout as a durable,
// sessionless project (#2456). The daemon resolves req.Path on its OWN
// filesystem (expand ~, git root, validate) and persists to the #2355 registry;
// registering a known checkout is an idempotent success. Returns the resolved
// durable identity.
func RegisterProject(req RegisterProjectRequest) (config.Project, error) {
	var resp RegisterProjectResponse
	if err := callDaemon("RegisterProject", req, &resp); err != nil {
		return config.Project{}, err
	}
	return resp.Project, nil
}

// ErrGuardedRebindUnsupported is returned for a guarded rebind sent to a
// daemon that predates the precondition: that daemon drops expected_root and
// expected_checkout_id as unknown fields and would apply the rebind
// unconditionally — exactly the silent last-writer-wins the caller asked a
// precondition to prevent (#4822 spec). Refusing, with a message that names
// the upgrade path, beats believing the precondition was honored.
var ErrGuardedRebindUnsupported = errors.New("this daemon predates guarded rebinds — upgrade it, or rebind from the daemon host")

// callRebindProjectRPC sends a rebind under the method name the caller's guard
// picked. A var so tests can stand in a pre-guard daemon's "can't find method"
// answer without a real socket.
var callRebindProjectRPC = func(method string, req RebindProjectRequest, resp *RebindProjectResponse) error {
	return callDaemon(method, req, resp)
}

// RebindProject asks the daemon to move a registered project's stable identity
// to the checkout at req.Path (`af projects rebind`) — the same single-writer
// registry path RegisterProject takes, so a running client is told through
// projects.changed rather than discovering the move on a later read.
//
// A request carrying expected_root or expected_checkout_id is guarded (#4822)
// and goes to RebindProjectGuarded: the METHOD NAME is the capability check,
// atomic with the mutation. A daemon that lacks the method answers "can't find
// method" — definitive proof the precondition would be ignored — which this
// maps to ErrGuardedRebindUnsupported. No Ping probe decides: a probe is never
// affine with the mutation it predicts (#4888 review). An unguarded request —
// the explicit CLI form — keeps last-writer-wins on every daemon vintage.
func RebindProject(req RebindProjectRequest) (config.Project, error) {
	method := "RebindProject"
	if req.ExpectedRoot != "" || req.ExpectedCheckoutID != "" {
		method = "RebindProjectGuarded"
	}
	var resp RebindProjectResponse
	if err := callRebindProjectRPC(method, req, &resp); err != nil {
		if method == "RebindProjectGuarded" && isRPCMethodNotFoundErr(err) {
			return config.Project{}, ErrGuardedRebindUnsupported
		}
		return config.Project{}, err
	}
	return resp.Project, nil
}

// SetAttention asks the daemon to set or clear a session's attention request
// (`af sessions attention`).
func SetAttention(req SetAttentionRequest) (SetAttentionResponse, error) {
	var resp SetAttentionResponse
	if err := callDaemon("SetAttention", req, &resp); err != nil {
		return SetAttentionResponse{}, err
	}
	return resp, nil
}

// ReparentSession asks the daemon to move a session in the tree
// (`af sessions reparent`).
func ReparentSession(req ReparentSessionRequest) (ReparentSessionResponse, error) {
	var resp ReparentSessionResponse
	if err := callDaemon("ReparentSession", req, &resp); err != nil {
		return ReparentSessionResponse{}, err
	}
	return resp, nil
}

// SetProjectColor asks the daemon to set or clear a registered project's
// display color (`af projects color`).
func SetProjectColor(req SetProjectColorRequest) (config.Project, error) {
	var resp SetProjectColorResponse
	if err := callDaemon("SetProjectColor", req, &resp); err != nil {
		return config.Project{}, err
	}
	return resp.Project, nil
}

// SendPromptWithStatus asks the daemon to send a prompt and returns the
// delivery observation made by the runtime's existing bounded submit path.
func SendPromptWithStatus(req SendPromptRequest) (session.PromptDeliveryStatus, error) {
	var resp SendPromptResponse
	if err := callDaemon("SendPrompt", req, &resp); err != nil {
		return session.PromptCouldNotConfirm, err
	}
	if !resp.Status.Valid() {
		// A pre-upgrade daemon has no Status field. Its nil RPC result proves
		// only that submission returned, so never manufacture "delivered".
		return session.PromptCouldNotConfirm, nil
	}
	return resp.Status, nil
}

// DeliverPromptWithStatus asks the daemon to deliver a prompt to a target
// session, auto-creating it when missing, and returns both the task lifecycle
// status ("started", "sent", or a task-only park) and the delivery
// observation. Unlike a bare CreateSession-then-SendPrompt, the whole
// create-or-send decision runs under the daemon's per-target lock, so
// concurrent deliveries to the same shared target never drop a prompt (#865).
// Older daemons omit DeliveryStatus, which is honest could-not-confirm rather
// than an inferred success.
func DeliverPromptWithStatus(req DeliverPromptRequest) (string, session.PromptDeliveryStatus, error) {
	result, err := deliverPromptForTaskRPC(req)
	return result.status, result.deliveryStatus, err
}

// The task verbs (ListTasksNoSpawn, AddTask, UpdateTask, RemoveTask,
// RestartTask, TriggerTask) live in control_client_tasks.go — split out under
// the file-length limit, mirroring the server-side split into
// control_server_tasks.go / control_types_tasks.go (#1145).

// ListAccounts reads the registered accounts and their logged-in state from the
// daemon that owns them.
func ListAccounts(req ListAccountsRequest) (ListAccountsResponse, error) {
	var resp ListAccountsResponse
	if err := callDaemon("ListAccounts", req, &resp); err != nil {
		return ListAccountsResponse{}, err
	}
	return resp, nil
}

// QuotaReport reads the daemon host's per-agent usage/quota report (#2983) —
// the same records→quota.Build read `af quota` makes locally, served so a
// remote or UI client cannot paint a different answer.
func QuotaReport(req QuotaReportRequest) (QuotaReportResponse, error) {
	var resp QuotaReportResponse
	if err := callDaemon("QuotaReport", req, &resp); err != nil {
		return QuotaReportResponse{}, err
	}
	return resp, nil
}

// RegisterAccount creates an account's credential directory through the daemon,
// without logging in.
func RegisterAccount(req RegisterAccountRequest) (RegisterAccountResponse, error) {
	var resp RegisterAccountResponse
	if err := callDaemon("RegisterAccount", req, &resp); err != nil {
		return RegisterAccountResponse{}, err
	}
	return resp, nil
}

// AccountLogin asks the daemon to open an agent's own login flow in a bare tmux
// session scoped to one account, registering the account if it does not exist.
//
// callDaemon carries the warm-up retry and EnsureDaemon, so running the verb on
// a box whose daemon is not up yet starts it and waits rather than failing —
// which matters here because a login is often the very first thing a new install
// does.
func AccountLogin(req AccountLoginRequest) (AccountLoginResponse, error) {
	var resp AccountLoginResponse
	if err := callDaemon("AccountLogin", req, &resp); err != nil {
		return AccountLoginResponse{}, err
	}
	return resp, nil
}

// SpawnConfigAgent asks the daemon to start a config agent in a bare tmux session
// and returns the session name AND the absolute socket path to attach to.
// callDaemon carries the warm-up retry, so pressing the hotkey while the daemon
// is still starting waits rather than failing. The socket path may be empty (the
// daemon could not resolve it); the attach then falls back to the default socket.
func SpawnConfigAgent(req SpawnConfigAgentRequest) (string, string, error) {
	var resp SpawnConfigAgentResponse
	if err := callDaemon("SpawnConfigAgent", req, &resp); err != nil {
		return "", "", err
	}
	return resp.SessionName, resp.SocketPath, nil
}

// ReapConfigAgent tears down a config-agent session once the caller is done with
// it. The daemon's own shutdown reap is the backstop if this never arrives.
func ReapConfigAgent(sessionName string) error {
	var resp ReapConfigAgentResponse
	return callDaemon("ReapConfigAgent", ReapConfigAgentRequest{SessionName: sessionName}, &resp)
}
