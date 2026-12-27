package daemon

// ReparentSession (#8899): move a session, with everything below it, under
// another session of its project or to the top layer. The link is the
// durable parent_id the create stamps; children keep theirs, so the subtree
// moves with its root. report_to is mail routing and is never touched. The
// tree is for display and routing and grants no authority, so the verb's
// scope is the one every session verb has: the operator anywhere, a
// sandbox credential inside its own project.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/session"
)

// Stable refusal leads, the same wire contract as the create's --parent
// leads: net/rpc flattens handler errors to text, so the CLI maps these
// prefixes to `sessions reparent`'s exit 2.
const (
	// ReparentTargetLead prefixes the refusal of a request that names no
	// target, or more than one.
	ReparentTargetLead = "reparent needs exactly one of"
	// ReparentMissLead prefixes the refusal of a target that names nothing
	// in the moved session's project.
	ReparentMissLead = "reparent target names no session in this project"
	// ReparentForeignLead prefixes the refusal of a target that lives in
	// another project.
	ReparentForeignLead = "reparent target is in another project"
	// ReparentCycleLead prefixes the refusal of a move under the session
	// itself or one of its descendants.
	ReparentCycleLead = "reparent would create a cycle"
	// ReparentNoIDLead prefixes the refusal of a session, moved or target,
	// recorded before stable ids: parent_id cannot name it.
	ReparentNoIDLead = "reparent target predates stable session ids"
)

// ReparentSessionRequest moves one session. ID wins over {Title, RepoID}.
// Exactly one of ParentID (the web's stable id), Parent (the CLI's title,
// resolved in the moved session's project) or Top is set.
type ReparentSessionRequest struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	RepoID   string `json:"repo_id"`
	ParentID string `json:"parent_id,omitempty"`
	Parent   string `json:"parent,omitempty"`
	Top      bool   `json:"top,omitempty"`
}

// ReparentSessionResponse is the moved row with its tree projections.
type ReparentSessionResponse struct {
	Instance session.InstanceData `json:"instance"`
}

// ReparentSession is the operator's form of the verb.
func (s *controlServer) ReparentSession(req ReparentSessionRequest, resp *ReparentSessionResponse) error {
	return s.reparentSessionScoped(context.Background(), req, resp)
}

// reparentSessionScoped binds a sandbox credential to its project: the moved
// session must be one of the project's, and the target resolves inside the
// same project — a miss there is all a foreign target can be.
func (s *controlServer) reparentSessionScoped(ctx context.Context, req ReparentSessionRequest, resp *ReparentSessionResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	owner, isSandbox := sandboxOwner(ctx)
	if isSandbox {
		proj, inst, err := s.manager.authorizeSandboxSession(owner, req.ID, req.Title)
		if err != nil {
			return err
		}
		req.ID, req.Title, req.RepoID = inst.ID, inst.Title, proj.repoID
	}
	if err := validateRPCRepoID(req.RepoID); err != nil {
		return err
	}
	data, err := s.manager.ReparentSession(req, isSandbox)
	if err != nil {
		var refusal *reparentRefusalError
		if errors.As(err, &refusal) {
			// The sandbox agent sees why its move was refused, as an unknown
			// mail recipient does (#8862): these texts hold only its own input,
			// bounded, its own project's titles and constant words.
			noteSandboxEcho(ctx, err, err.Error())
		}
		return err
	}
	if isSandbox {
		data = sandboxSafeInstanceData(data)
	}
	resp.Instance = data
	return nil
}

// testHookReparentAfterResolve runs between a move's target check and its
// write, so a test can kill the target in that window. Nil in production.
var testHookReparentAfterResolve func()

// ReparentSession applies req and publishes every row whose place changed.
func (m *Manager) ReparentSession(req ReparentSessionRequest, sandbox bool) (session.InstanceData, error) {
	req.Parent = strings.TrimSpace(req.Parent)
	req.ParentID = strings.TrimSpace(req.ParentID)
	targets := 0
	for _, set := range []bool{req.Parent != "", req.ParentID != "", req.Top} {
		if set {
			targets++
		}
	}
	if targets != 1 {
		return session.InstanceData{}, reparentRefusal(http.StatusBadRequest, ReparentTargetLead+" parent_id, parent or top")
	}
	// One move at a time: two moves checked concurrently could each pass
	// the cycle walk against the other's old link and close a loop.
	m.treeMu.Lock()
	defer m.treeMu.Unlock()
	inst, repoID, title, id, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return session.InstanceData{}, err
	}
	if inst == nil {
		return session.InstanceData{}, fmt.Errorf("session %q is not loaded by the daemon", title)
	}
	if id == "" {
		return session.InstanceData{}, reparentRefusal(http.StatusConflict, fmt.Sprintf(
			"%s: %q cannot be placed in the tree; recreate or archive it first", ReparentNoIDLead, title))
	}
	parentID, err := m.resolveReparentTarget(req, repoID, id, title, sandbox)
	if err != nil {
		return session.InstanceData{}, err
	}
	if testHookReparentAfterResolve != nil {
		testHookReparentAfterResolve()
	}

	// The lock order SetAttention keeps for a whole-row write: the op lock
	// keeps it from checkpointing a handoff's provisional state, the row
	// write lock orders it with the pause/resume checkpoints.
	opLock := m.opLockFor(daemonInstanceKey(repoID, title))
	opLock.Lock()
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()

	// The instance resolved above may have been replaced while this move
	// waited for the op lock: a backend move holds it and swaps in a new
	// *Instance with the same title and id (hookMoveSteps.swap). Act on the
	// tracked one, the shape of #8910's trackedUnderOpLock: the same session
	// (id, or pointer for a legacy row) is the current pointer, a session
	// that is gone or now another id is refused.
	m.mu.Lock()
	cur := m.instances[daemonInstanceKey(repoID, title)]
	m.mu.Unlock()
	switch {
	case cur == nil:
		return session.InstanceData{}, fmt.Errorf("session %q is no longer tracked: it was killed or moved while this request waited for it", title)
	case cur != inst && (inst.ID == "" || cur.ID != inst.ID):
		return session.InstanceData{}, fmt.Errorf("session %q was replaced by another session while this request waited for it; retry against the current one", title)
	}
	inst = cur

	// Whether the target is a create still registering, judged under m.mu
	// before the row lock (the documented order puts m.mu first): such a
	// parent has no stored row yet, and its failure is announced by its own
	// create rather than by a kill, so the re-check below skips it.
	// A pending target whose create then fails leaves the move dangling (top layer), like a crash.
	parentPending := m.isPendingCreateID(parentID)

	// The re-check and the write share the repo row-write lock with every
	// kill's delete and re-point (deleteRecordAndRepoint): a target killed
	// since the check above has lost its stored row by the time the move
	// gets the lock, and is refused, while one killed after the move moves
	// the session up with its other children. The link is set inside the
	// lock and rolled back inside it to the link SetParentID replaced — read
	// there, not before the lock, so a kill's re-point that landed while
	// this move waited is what a failed save restores — and no other row
	// writer can persist a link this move then retracts.
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	if parentID != "" && !parentPending && !storedRowExists(repoID, parentID) {
		rowLock.Unlock()
		return session.InstanceData{}, reparentRefusal(http.StatusNotFound, fmt.Sprintf(
			"%s: the new parent of %q was removed while the move was in progress; pick another parent or --top", ReparentMissLead, title))
	}
	previous := inst.SetParentID(parentID)
	moved := previous != parentID
	if moved {
		err = persistInstanceData(repoID, inst.ToInstanceData())
		if err != nil {
			inst.SetParentID(previous)
		}
	}
	rowLock.Unlock()
	if err != nil {
		// An event published while the link was set may have shown the
		// move; announce the row where it still sits.
		m.publishTreeUpdate(repoID, inst)
		return session.InstanceData{}, fmt.Errorf("save the new parent of session %q: %w", title, err)
	}
	// The fresh fill also refreshes the row cache the publishes below
	// resolve against.
	out := inst.ToInstanceData().ForClients()
	m.fillTreeProjectionFresh(&out)
	if moved {
		m.publishTreeUpdate(repoID, inst)
		// Rows under an archived moved session show under whatever it sits
		// below, so they move too.
		m.publishShownThrough(id)
	}
	return out, nil
}

// resolveReparentTarget resolves the new parent inside repoID and applies
// the create's --parent refusals: a target outside the project, a miss, a
// row without a stable id, and a cycle.
func (m *Manager) resolveReparentTarget(req ReparentSessionRequest, repoID, movedID, movedTitle string, sandbox bool) (string, error) {
	if req.Top {
		return "", nil
	}
	name := req.Parent
	var parentID string
	if req.ParentID != "" {
		name = req.ParentID
		if _, _, ok := m.sessionRowByID(repoID, req.ParentID); ok {
			parentID = req.ParentID
		} else if !sandbox {
			m.mu.Lock()
			other, rid := m.trackedSessionByIDLocked(req.ParentID)
			m.mu.Unlock()
			if other != nil && rid != repoID {
				return "", &mailError{http.StatusConflict, fmt.Sprintf(
					"%s: %q lives in %s — the new parent must be a session in %q's project", ReparentForeignLead, other.Title, other.Path, movedTitle)}
			}
		}
	} else {
		id, _, found, err := m.sessionRowByTitle(repoID, req.Parent)
		if err != nil {
			return "", err
		}
		if found && id == "" {
			return "", reparentRefusal(http.StatusConflict, fmt.Sprintf(
				"%s: %q cannot be a parent; recreate or archive it first", ReparentNoIDLead, boundedEcho(req.Parent)))
		}
		if found {
			parentID = id
		} else if !sandbox {
			if path := m.foreignTitlePath(req.Parent, repoID); path != "" {
				return "", &mailError{http.StatusConflict, fmt.Sprintf(
					"%s: %q lives in %s — the new parent must be a session in %q's project", ReparentForeignLead, req.Parent, path, movedTitle)}
			}
		}
	}
	if parentID == "" {
		return "", reparentRefusal(http.StatusNotFound, reparentMissMessage(name, m.sessionTitlesForRepo(repoID)))
	}
	if parentID == movedID {
		return "", reparentRefusal(http.StatusConflict, fmt.Sprintf(
			"%s: %s → %s — a session cannot be its own parent", ReparentCycleLead, movedTitle, movedTitle))
	}
	chain, exhausted := m.parentChainToID(repoID, parentID, movedID)
	if chain != nil {
		return "", reparentRefusal(http.StatusConflict, fmt.Sprintf(
			"%s: %s → %s — a session cannot move under one of its own descendants",
			ReparentCycleLead, strings.Join(chain, " → "), movedTitle))
	}
	if exhausted {
		// A walk that hit its bound or a loop proves no cycle is absent, so
		// the move is refused rather than risk closing one.
		return "", reparentRefusal(http.StatusConflict, fmt.Sprintf(
			"%s: the sessions above %q are more than %d deep or already loop, so af cannot prove %q is not among them; move a session nearer the top instead",
			ReparentCycleLead, boundedEcho(name), createParentWalkLimit, movedTitle))
	}
	return parentID, nil
}

// isPendingCreateID reports whether id names a create still registering.
func (m *Manager) isPendingCreateID(id string) bool {
	if id == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, p := range m.pendingCreates {
		if _, settled := m.instances[key]; !settled && p.ID == id {
			return true
		}
	}
	return false
}

// storedRowExists reports whether repoID's instances file holds a row with
// stable id id. Read under the repo row-write lock by the move's re-check.
// A read failure answers true: the persist that follows fails on the same
// file, and the re-check must not invent a refusal.
func storedRowExists(repoID, id string) bool {
	rows, err := loadRepoInstanceData(repoID)
	if err != nil {
		return true
	}
	for i := range rows {
		if rows[i].ID == id {
			return true
		}
	}
	return false
}

// reparentRefusalError is a reparent refusal a sandbox caller may read back
// (reparentSessionScoped records it as a sandboxEcho): the miss with this
// project's titles, the cycle, the target count, a row without a stable id.
// The foreign-project refusals stay plain mailErrors and are never composed
// for a sandbox, so a foreign target reads as a miss. It unwraps to
// *mailError, so the status and the mail_refusal code (exit 2) are unchanged.
type reparentRefusalError struct{ *mailError }

func (e *reparentRefusalError) Unwrap() error { return e.mailError }

func reparentRefusal(status int, msg string) error {
	return &reparentRefusalError{&mailError{status, msg}}
}

// maxEchoedReparentNameBytes bounds a caller-supplied name a refusal echoes.
const maxEchoedReparentNameBytes = 256

// boundedEcho cuts s to maxEchoedReparentNameBytes on a rune boundary.
func boundedEcho(s string) string {
	if len(s) <= maxEchoedReparentNameBytes {
		return s
	}
	cut := maxEchoedReparentNameBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// reparentMissMessage is the miss refusal: the name the caller sent,
// bounded, and the titles of this project's sessions.
func reparentMissMessage(name string, titles []string) string {
	return fmt.Sprintf("%s: %q — no session answers to it here. Sessions in this project: %s. Run `af sessions list` to see the fleet.",
		ReparentMissLead, boundedEcho(name), strings.Join(titles, ", "))
}
