package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// BackendMoveHandoffMethod is the one method that honours
// HandoffSessionRequest.Backend (#8656). A daemon that predates backend moves
// does not serve it, so a client's --backend is refused there instead of being
// dropped and run as an ordinary handoff; every other handoff method refuses a
// request that names a backend. It is not sandbox-allowed: a session inside a
// sandbox cannot move a session between backends.
const BackendMoveHandoffMethod = "HandoffSessionBackend"

// moveConversationReason is the stated conversation outcome of a move to a hook
// sandbox until the carry lands (#8656 PR 3).
const moveConversationReason = "carrying the conversation to a sandbox is not implemented yet, so the agent starts a fresh conversation with the usual brief"

// moveBackendTargets maps a --backend value to the row's backend type.
var moveBackendTargets = map[string]string{"hook": "remote"}

// The backend move's HTTP route, for a remote CLI: internal (the transport of
// HandoffSession with backend, like HandoffSessionV2's) and not sandbox-allowed.
// Registered from here, as a package variable that initializes after
// internalHTTPRoutes and before httproutes.go's init derives every route's
// fields, so the route lives beside its handler.
var _ = func() bool {
	internalHTTPRoutes = append(internalHTTPRoutes, HTTPRoute{
		Method:      http.MethodPost,
		Path:        "/v1/" + BackendMoveHandoffMethod,
		Description: "Version-bound transport for a backend move (HandoffSession with backend). Not served to sandbox callers.",
		requestType: reflect.TypeOf(HandoffSessionRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.HandoffSessionBackend) },
	})
	return true
}()

// HandoffSessionBackend serves BackendMoveHandoffMethod.
func (s *controlServer) HandoffSessionBackend(req HandoffSessionRequest, resp *HandoffSessionResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	result, err := s.manager.MoveSessionBackend(req)
	*resp = result
	if !resp.record(err) {
		return err
	}
	resp.OK = true
	return nil
}

// errBackendNeedsMoveMethod is the refusal every other handoff method gives a
// request that names a backend.
var errBackendNeedsMoveMethod = errors.New("a backend move is served only by the " + BackendMoveHandoffMethod + " method; this request was not run")

// MoveCallBudget is how long a client waits for a backend move: provision_cmd's
// own bound, the stop, the transfer and the launch all run inside the request.
const MoveCallBudget = 20 * time.Minute

// moveAdmissionTimeout bounds the dry snapshot probe at admission.
const moveAdmissionTimeout = 2 * time.Minute

// MoveSessionBackend moves a session to another backend, keeping its row (#8656).
// Only local → provision_cmd hook exists yet; the move itself is move.Run over
// hookMoveSteps.
func (m *Manager) MoveSessionBackend(req HandoffSessionRequest) (HandoffSessionResponse, error) {
	target := strings.TrimSpace(req.Backend)
	switch {
	case target == "local":
		return HandoffSessionResponse{}, fmt.Errorf("moving a hook session back to local is not available yet (#8656); only --backend hook is")
	case moveBackendTargets[target] == "":
		return HandoffSessionResponse{}, fmt.Errorf("unknown backend %q: --backend must be hook", req.Backend)
	case strings.TrimSpace(req.To) != "" || strings.TrimSpace(req.Account) != "":
		return HandoffSessionResponse{}, fmt.Errorf("--backend cannot be combined with --to or --account: a handoff changes one thing at a time")
	}
	instance, repoID, title, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	if instance == nil {
		return HandoffSessionResponse{}, fmt.Errorf("session %q not found", req.Title)
	}
	req.Title = title
	key := daemonInstanceKey(repoID, title)

	// The locks first, then admission once under them: nothing a refusal reads —
	// a tab, a mission, a limit, a kill — can change between the check and the
	// fence the move raises.
	unlock := m.lockTarget(repoID, title)
	defer unlock()
	opLock := m.opLockFor(key)
	if !opLock.TryLock() {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is busy with another operation", title)
	}
	defer opLock.Unlock()
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is no longer available to move", title)
	}
	if err := m.moveAdmission(instance, key, moveBackendTargets[target]); err != nil {
		return HandoffSessionResponse{}, err
	}
	if !m.moves.begin(key) {
		return HandoffSessionResponse{}, fmt.Errorf("session %q is already moving", title)
	}
	defer m.moves.end(key)

	st := &hookMoveSteps{m: m, repoID: repoID, key: key, source: instance, brief: req.Brief}
	ms := move.Session{ID: instance.ID, Title: title, Branch: instance.GetBranch(), Worktree: instance.GetWorktreePath(), Account: instance.Account}
	tmp, err := moveTempDir(instance.ID)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	outcome, runErr := move.Run(context.Background(), st, ms, move.Host{Name: "hook sandbox"}, move.Options{TempDir: tmp})
	_ = os.RemoveAll(tmp) // the bundle is the snapshot's; recovery needs only the record
	agent := instance.CurrentAgentName()
	resp := HandoffSessionResponse{
		From: agent, To: agent, FromBackend: "local", ToBackend: target,
		Conversation: session.HandoffConversation{CarryFailure: moveConversationReason},
	}
	switch outcome {
	case move.Moved:
		resp.Workspace, resp.LeftBehind, resp.HeadSHA = st.workspace, st.leftBehind, st.headSHA
		if derr := m.deliverMoveBrief(st); derr != nil {
			runErr = errors.Join(runErr, derr)
		}
		m.info().Printf("move: session %q moved local → %s (local worktree left at %s)", title, target, st.leftBehind)
		if runErr != nil {
			return resp, &mutationCommittedError{err: runErr}
		}
		return resp, nil
	case move.Held:
		m.warn().Printf("move: session %q held: %v", title, runErr)
		if cur := st.current(); cur.Move() != nil {
			rec := cur.Move()
			rec.Held = true
			cur.SetMove(rec)
			if err := st.persist(cur); err != nil {
				m.warn().Printf("move: session %q: recording the hold failed: %v", title, err)
			}
		}
		return HandoffSessionResponse{}, &mutationCommittedError{err: fmt.Errorf("move rollback pending: no agent runs for %q until the sandbox is confirmed gone; `af sessions kill` still works: %w", title, runErr)}
	default:
		return HandoffSessionResponse{}, fmt.Errorf("session %q was not moved and runs where it was: %w", title, runErr)
	}
}

// moveAdmission reports every refusal that applies, together, before anything
// changes — so nobody fixes them one at a time.
func (m *Manager) moveAdmission(instance *session.Instance, key, toType string) error {
	var refusals []string
	add := func(err error) {
		if err != nil {
			refusals = append(refusals, err.Error())
		}
	}
	from := instance.ToInstanceData().BackendType
	if from == toType {
		add(fmt.Errorf("it already runs on a hook sandbox"))
	} else if from != "local" && from != "" {
		add(fmt.Errorf("it runs on the %s backend, and only a local session can move to a hook sandbox", from))
	}
	add(instance.ValidateRuntimeAction(session.RuntimeActionHandoff))
	if instance.GetLiveness() == session.LiveRunning {
		// The design stops an idle agent; stopping a working one would cut its
		// turn off mid-edit, so the move waits for the operator instead.
		add(fmt.Errorf("its agent is working; move it once it is idle"))
	}
	add(session.MoveProgramRefusal(instance.Path, instance.Program))
	if instance.GetInFlightOp() != session.OpNone {
		add(fmt.Errorf("another operation is in flight on it"))
	}
	if instance.PendingHandoffMission() != "" {
		add(fmt.Errorf("a handoff mission is still pending delivery"))
	}
	if instance.LimitReached() {
		add(fmt.Errorf("it is parked at a usage limit"))
	}
	m.mu.Lock()
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		add(fmt.Errorf("it is being killed"))
	}
	add(session.HookMoveRefusal(instance.Path))
	if account := strings.TrimSpace(instance.Account); account != "" {
		add(session.MoveAccountRefusal(instance.Path, account))
	}
	if tabs := moveBlockingTabs(instance); len(tabs) > 0 {
		add(fmt.Errorf("tab(s) %s run in or point at this machine — close them first", strings.Join(tabs, ", ")))
	}
	if from == "local" || from == "" {
		ctx, cancel := context.WithTimeout(context.Background(), moveAdmissionTimeout)
		add(move.CheckMovable(ctx, instance.GetWorktreePath(), instance.GetBranch()))
		cancel()
	}
	if len(refusals) == 0 {
		return nil
	}
	return fmt.Errorf("session %q cannot move to a hook sandbox: %s", instance.Title, strings.Join(refusals, "; "))
}

// moveBlockingTabs names the tabs a move cannot carry: anything with a process
// on this machine (shell, process, VS Code) or a web tab pointing at its
// loopback. The agent tab moves; external web and docs tabs carry unchanged.
func moveBlockingTabs(instance *session.Instance) []string {
	var names []string
	for idx, tab := range instance.GetTabs() {
		if idx == 0 {
			continue
		}
		if tab.Kind.HasTmux() || tab.Kind == session.TabKindVSCode ||
			(tab.Kind == session.TabKindWeb && session.IsLoopbackWebTarget(tab.URL)) {
			names = append(names, tab.Name)
		}
	}
	return names
}

// deliverMoveBrief delivers the brief the committed move recorded as the
// session's pending mission, through the handoff's own delivery: the fence it
// settles, and ResumePendingHandoffs if the daemon dies before it lands.
func (m *Manager) deliverMoveBrief(st *hookMoveSteps) error {
	dst := st.current()
	if dst.PendingHandoffMission() == "" {
		return nil
	}
	if err := dst.Transition(session.BeginHandoff()); err != nil {
		return fmt.Errorf("moved, but the brief could not be delivered (it stays pending): %w", err)
	}
	delivery := prepareHandoffDelivery(handoffDelivery{
		repoID: st.repoID, key: st.key, title: dst.Title, target: dst.CurrentAgentName(),
		mission: dst.PendingHandoffMission(), instance: dst,
	})
	if err := m.deliverHandoffMission(delivery); err != nil {
		return fmt.Errorf("moved, but the brief was not confirmed delivered: %w", err)
	}
	return nil
}
