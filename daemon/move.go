package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// moveBackendTargets maps a --backend value to the row's backend type.
var moveBackendTargets = map[string]string{"hook": "remote", "local": "local"}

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

// MoveSessionBackend moves a session to another backend, keeping its row
// (#8656): local → provision_cmd hook, or back. The move itself is move.Run
// over the steps that face that way.
func (m *Manager) MoveSessionBackend(req HandoffSessionRequest) (HandoffSessionResponse, error) {
	target, err := moveRequestTarget(req)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	return m.runBackendMove(req, target, req.discardsIgnored())
}

// moveRequestTarget is the --backend a move request names, or why the request
// is refused before anything is looked up.
func moveRequestTarget(req HandoffSessionRequest) (string, error) {
	target := strings.TrimSpace(req.Backend)
	switch {
	case moveBackendTargets[target] == "":
		return "", fmt.Errorf("unknown backend %q: --backend must be hook or local", req.Backend)
	case strings.TrimSpace(req.To) != "" || strings.TrimSpace(req.Account) != "":
		return "", fmt.Errorf("--backend cannot be combined with --to or --account: a handoff changes one thing at a time")
	case req.discardsIgnored() && target != "local":
		return "", fmt.Errorf("--discard-ignored applies only to --backend local: a move to a hook sandbox keeps ignored files in the local worktree")
	}
	return target, nil
}

// runBackendMove moves the session to target ("hook" or "local") under its
// locks, through move.Run over the steps that face that way; discardIgnored is
// a move back's --discard-ignored.
func (m *Manager) runBackendMove(req HandoffSessionRequest, target string, discardIgnored bool) (HandoffSessionResponse, error) {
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
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != instance {
		opLock.Unlock()
		return HandoffSessionResponse{}, fmt.Errorf("session %q is no longer available to move", title)
	}
	admitted, err := m.moveAdmission(instance, key, moveBackendTargets[target], discardIgnored, req.DiscardIgnoredPaths)
	if err != nil {
		opLock.Unlock()
		return HandoffSessionResponse{}, err
	}
	if !m.moves.begin(key) {
		opLock.Unlock()
		return HandoffSessionResponse{}, fmt.Errorf("session %q is already moving", title)
	}
	// Deferred in this order so the op lock is released first: a recovery
	// that looks in between still sees the move running and skips the row,
	// rather than failing the lock and backing off a held move.
	defer m.moves.end(key)
	defer opLock.Unlock()

	from := instance.ToInstanceData().BackendType
	var steps move.Steps
	st := &hookMoveSteps{m: m, repoID: repoID, key: key, source: instance, brief: req.Brief}
	steps = st
	if target == "local" {
		back := newToLocalSteps(m, repoID, key, instance, req.Brief, admitted, discardIgnored)
		steps, st = back, back.hookMoveSteps
	}
	ms := move.Session{ID: instance.ID, Title: title, Branch: instance.GetBranch(), Worktree: instance.GetWorktreePath(), Account: instance.Account}
	tmp, err := moveTempDir(instance.ID)
	if err != nil {
		return HandoffSessionResponse{}, err
	}
	st.tmp = tmp
	host := "hook sandbox" // v1.0.388's wording in "start agent on …"
	if target == "local" {
		host = "local"
	}
	outcome, runErr := move.Run(context.Background(), steps, ms, move.Host{Name: host}, move.Options{TempDir: tmp})
	_ = os.RemoveAll(tmp) // the bundle is the snapshot's; recovery needs only the record
	if outcome != move.Held {
		// A move back fetched into private refs; a held move keeps them for its
		// recovery, which removes them when it settles.
		_ = move.RemoveLeftovers(instance.Path, instance.ID, "")
	}
	agent := instance.CurrentAgentName()
	resp := HandoffSessionResponse{
		From: agent, To: agent, FromBackend: backendName(from), ToBackend: target,
		Conversation: st.conversation(),
	}
	switch outcome {
	case move.Moved:
		resp.Workspace, resp.LeftBehind, resp.HeadSHA = st.workspace, st.leftBehind, st.headSHA
		resp.IgnoredDeleted = st.ignoredDeleted
		if derr := deliverMoveBrief(m, st); derr != nil {
			runErr = errors.Join(runErr, derr)
		}
		m.info().Printf("move: session %q moved %s → %s (left behind: %s; ignored files deleted: %s)", title, backendName(from), target, st.leftBehind, session.MoveSafeList(st.ignoredDeleted))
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
func (m *Manager) moveAdmission(instance *session.Instance, key, toType string, discardIgnored bool, confirmed []string) (session.WorkspaceFacts, error) {
	facts, refusals := m.moveRefusals(instance, key, toType, discardIgnored, confirmed)
	where := moveWhere(toType)
	switch len(refusals) {
	case 0:
		return facts, nil
	case 1:
		return facts, fmt.Errorf("session %q cannot move to %s: %s", instance.Title, where, refusals[0])
	}
	// Every reason at once, one per line, so all can be fixed before a retry.
	return facts, fmt.Errorf("session %q cannot move to %s, for %d reasons:\n- %s", instance.Title, where, len(refusals), strings.Join(refusals, "\n- "))
}

// moveRefusals is every reason instance cannot move to toType now, read
// without a lock or a write: the move's admission, and CheckSessionMove's
// answer. It asks a sandbox, which bounds each of its calls.
func (m *Manager) moveRefusals(instance *session.Instance, key, toType string, discardIgnored bool, confirmed []string) (session.WorkspaceFacts, []string) {
	var facts session.WorkspaceFacts
	var refusals []string
	add := func(err error) {
		if err != nil {
			refusals = append(refusals, err.Error())
		}
	}
	from := instance.ToInstanceData().BackendType
	toLocal := toType == "local"
	where := moveWhere(toType)
	switch {
	case backendName(from) == backendName(toType):
		add(fmt.Errorf("it already runs on %s", where))
	case toLocal && from != "remote":
		add(fmt.Errorf("it runs on the %s backend, and only a hook sandbox session can move back to local", backendName(from)))
	case !toLocal && from != "local" && from != "":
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
	// A mission still owed from the last handoff is ValidateRuntimeAction's
	// above, which names the verbs that resolve it: one reason, not two.
	if instance.LimitReached() {
		add(fmt.Errorf("it is parked at a usage limit"))
	}
	m.mu.Lock()
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		add(fmt.Errorf("it is being killed"))
	}
	if toLocal {
		// A move back needs only what deletes the sandbox, which the row itself
		// records — so a project that dropped remote_hooks can still move back.
		add(instance.MoveBackTeardownRefusal())
	} else {
		add(session.HookMoveRefusal(instance.Path))
	}
	if account := strings.TrimSpace(instance.Account); account != "" && !toLocal {
		add(session.MoveAccountRefusal(instance.Path, account))
	}
	if tabs := moveBlockingTabs(instance); len(tabs) > 0 {
		add(fmt.Errorf("tab(s) %s run in or point at this machine — close them first", strings.Join(tabs, ", ")))
	}
	if toLocal && from == "remote" {
		var err error
		if facts, err = instance.RemoteMoveFacts(); err != nil {
			add(err)
		} else {
			var seen *session.WorkspaceFacts // the list a dialog confirmed, if it sent one
			if len(confirmed) > 0 {
				seen = &session.WorkspaceFacts{Ignored: confirmed}
			}
			add(session.MoveBackRefusal(facts, discardIgnored, seen))
		}
		// The conversation must be able to come back (#8656 PR 6): its agent one
		// af carries, and the sandbox's agent on the conversation recorded for
		// this row — asked now, before anything is stopped.
		if err := session.MoveBackConversationRefusal(instance); err != nil {
			add(err)
		} else if _, _, err := instance.RemoteMoveConversation(instance.AgentConversation().ID, "", true); err != nil {
			// With no conversation recorded, the sandbox must confirm it holds none.
			add(fmt.Errorf("its conversation cannot be carried back: %w", err))
		}
	} else if from == "local" || from == "" {
		ctx, cancel := context.WithTimeout(context.Background(), moveAdmissionTimeout)
		add(move.CheckMovable(ctx, instance.GetWorktreePath(), instance.GetBranch()))
		cancel()
	}
	if len(refusals) == 0 {
		return facts, nil
	}
	return facts, refusals
}

// backendName is the --backend spelling of a row's backend type.
func backendName(backendType string) string {
	if backendType == "remote" {
		return "hook"
	}
	if backendType == "" {
		return "local"
	}
	return backendType
}

// moveWhere is where a move to toType goes, as its refusals word it
// (v1.0.388's wording): "local", or "a hook sandbox".
func moveWhere(toType string) string {
	if toType == "local" {
		return "local"
	}
	return "a hook sandbox"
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

// deliverMoveBrief (a var for tests) delivers the brief the committed move recorded as the
// session's pending mission, through the handoff's own delivery: the fence it
// settles, and ResumePendingHandoffs if the daemon dies before it lands.
var deliverMoveBrief = (*Manager).deliverMoveBriefNow

func (m *Manager) deliverMoveBriefNow(st *hookMoveSteps) error {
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
