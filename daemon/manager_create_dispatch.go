package daemon

// The dispatch record every create stamps (#8235 PR 3): parent_id — the
// session's place in the tree — and report_to — where its completion mail
// reports. Both are written once, inside the create projection, and nothing
// here re-points them afterward: reparenting a dead parent's children and
// re-pointing an orphaned report_to are later PRs (hierarchy.md "When a
// parent ends"), as are cascade kills, the tree verbs, and fan-out limits.
//
// The resolver mirrors the resolution resolveMailCaller applies to a sender
// (PR 2): a session claim resolves against the daemon's own tracked rows —
// never the client's bytes — and a claim that does not resolve refuses the
// whole request rather than silently stamping nothing.

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/task"
)

// Stable refusal leads, same contract as the Mail*Lead constants above mail's
// verbs: net/rpc flattens handler errors to text, so the CLI maps these
// prefixes to `sessions create`'s documented exit code (api.md "Errors":
// a --parent cycle or cross-project name is a request refusal, 2 / 409).
const (
	// CreateParentCycleLead prefixes the --parent refusal whose link would
	// loop the tree: the new session's own title, or a session whose
	// ancestor chain already contains it.
	CreateParentCycleLead = "--parent would create a cycle"
	// CreateParentForeignLead prefixes the cross-project refusal: --parent
	// names a session that lives in another project.
	CreateParentForeignLead = "--parent names a session in another project"
	// CreateParentMissLead prefixes the no-such-session refusal: --parent
	// names nothing in the new session's project at all.
	CreateParentMissLead = "--parent names no session in this project"
	// CreateCallerMissLead prefixes the refusal of a session claim that no
	// longer resolves — the pane's session died mid-create. Shares mail's
	// wording so a pane-side caller sees the same explanation either verb
	// gives.
	CreateCallerMissLead = "the calling session"
	// CreateReportToLead prefixes every --report-to refusal: address grammar
	// (mail.ValidateRecipient) and the recipient check a send's `to` applies.
	CreateReportToLead = "--report-to"
)

// createParentWalkLimit bounds the ancestor-chain walk a --parent cycle check
// performs. The design's depth cap lands in a later PR, so the bound exists
// only to keep a corrupted row set (a hand-edited instances.json that already
// loops) from hanging the create, not to enforce a policy.
const createParentWalkLimit = 64

// createDispatch is resolveCreateDispatch's answer: the new session's place
// in the tree (parentID, with parentTitle for the read-time projection) and
// the address its completion mail reports to.
type createDispatch struct {
	parentID    string
	parentTitle string
	reportTo    string
}

// resolveCreateDispatch computes the dispatch record for one admitted create.
// It runs BEFORE reserveCreateForSession — a --parent/--report-to/claim
// refusal must not leave behind the archived-name-reuse rename the
// reservation can apply while freeing a colliding title — and its stamp is
// published on the pending row, part of the same create projection a crash
// cannot leave half-written.
//
// Parent precedence: an explicit --parent (a title, or "none" to force
// top-level) beats the stamped creator; a task spawn's parent is the task's
// added_by; a sandbox create's is its owning session; a session-pane
// create's is the claimed session; anything else is top-level. report_to is
// the --report-to override, else the parent's title when it is addressable,
// else "human" — never empty on a new row.
func (m *Manager) resolveCreateDispatch(req CreateSessionRequest, repo *config.RepoContext, title, newID string) (createDispatch, error) {
	// The CLI trims its flags before sending; a raw HTTP caller may not, and
	// " maker " must name maker — or refuse — the same way either wire sends.
	req.Parent = strings.TrimSpace(req.Parent)
	req.ReportTo = strings.TrimSpace(req.ReportTo)
	// --report-to validates ahead of the parent resolution: an unusable
	// address is refused no matter which parent path runs.
	if req.ReportTo != "" {
		if err := m.validateCreateReportTo(req.ReportTo, repo.ID); err != nil {
			return createDispatch{}, err
		}
	}

	var parentID, parentTitle string
	switch {
	case req.Parent == "none":
		// Explicit top-level: the override asks for no parent even when a
		// claim or task record would stamp one.
	case req.Parent != "":
		id, ptitle, err := m.resolveCreateParent(req, repo, title, newID)
		if err != nil {
			return createDispatch{}, err
		}
		parentID, parentTitle = id, ptitle
	case req.TaskID != "":
		// A task-spawned session's parent is the session that added the task
		// (hierarchy.md: the tree records who asked). An operator-added task,
		// a deleted one, or an adder outside this project yields no parent.
		parentID, parentTitle = m.taskAddedByParent(req.TaskID, repo.ID)
	case req.CreatedBySandbox != "":
		// A sandbox create's parent is the session its credential is bound
		// to — the credential IS the claim, so it needs no resolution.
		parentID, parentTitle = m.parentBySessionID(req.CreatedBySandbox, repo.ID)
	case req.SessionID != "":
		id, ptitle, err := m.claimedCreateParent(req.SessionID, repo.ID)
		if err != nil {
			return createDispatch{}, err
		}
		parentID, parentTitle = id, ptitle
	}

	reportTo := req.ReportTo
	if reportTo == "" {
		// The default reports to the parent — the session that asked for
		// this one — when its title can own a mailbox identity, and to the
		// operator otherwise: a top-level session, or a parent titled
		// "human"/a sender-only form, reports human (mailAddressableTitle
		// forbids the impersonation).
		if mailAddressableTitle(parentTitle) {
			reportTo = parentTitle
		} else {
			reportTo = "human"
		}
	}
	return createDispatch{parentID: parentID, parentTitle: parentTitle, reportTo: reportTo}, nil
}

// claimedCreateParent resolves the create's session claim to the parent it
// stamps: the same id resolution a mail sender gets (resolveActionSession).
// A claim that does not resolve refuses the create — an af pane must never
// silently become the operator (PR 2's rule); a claim that resolves in a
// DIFFERENT project stamps nothing, because the tree cannot span projects
// and creating into another project is the legitimate shape of top-level.
func (m *Manager) claimedCreateParent(sessionID, repoID string) (parentID, parentTitle string, err error) {
	_, sessRepoID, title, id, _, resolveErr := m.resolveActionSession(sessionID, "", "")
	if resolveErr != nil {
		return "", "", &mailError{http.StatusNotFound, fmt.Sprintf(
			"%s %q is not tracked by the daemon — it may have been killed or archived; run outside a session to create top-level (%v)",
			CreateCallerMissLead, sessionID, resolveErr)}
	}
	if sessRepoID != repoID {
		return "", "", nil
	}
	return id, title, nil
}

// taskAddedByParent resolves a task's added_by record to the spawn's parent:
// the stored session id resolved inside the spawn's own project. An
// operator-added task (no record), a task deleted between fire and create, or
// an adder that is gone or lives in another project yields no parent — the
// stamp must name a session in the project, so what cannot be proven there
// stamps nothing.
func (m *Manager) taskAddedByParent(taskID, repoID string) (parentID, parentTitle string) {
	t, err := task.GetTask(taskID)
	if err != nil || t.AddedBy == "" {
		return "", ""
	}
	return m.parentBySessionID(t.AddedBy, repoID)
}

// parentBySessionID resolves a session STABLE ID inside the create's project
// to (id, title) for stamping: the materialized map first, then the project's
// persisted rows for a record refresh has not materialized (an archived
// parent is still a parent). An id tracked in a different project, or nowhere
// at all, yields nothing — a cross-project parent cannot exist, and a dead
// adder's claim on the tree ends with its record.
func (m *Manager) parentBySessionID(id, repoID string) (parentID, parentTitle string) {
	m.mu.Lock()
	inst, rid := m.trackedSessionByIDLocked(id)
	m.mu.Unlock()
	if inst != nil {
		if rid != repoID {
			return "", ""
		}
		return inst.ID, inst.Title
	}
	if rows, err := loadRepoInstanceData(repoID); err == nil {
		for i := range rows {
			if rows[i].ID == id {
				return rows[i].ID, rows[i].Title
			}
		}
	}
	return "", ""
}

// resolveCreateParent resolves an explicit --parent title inside the new
// session's project and applies the override's two refusals (api.md): the
// link must not cycle the tree, and the named session must live in this
// project — a title living elsewhere is refused by name, a title living
// nowhere is a plain miss.
func (m *Manager) resolveCreateParent(req CreateSessionRequest, repo *config.RepoContext, title, newID string) (parentID, parentTitle string, err error) {
	// Naming the session being created is the only self-cycle reachable at
	// create time — the new id is fresh, so no existing row can already be
	// its descendant — but the refusal names the rule rather than reporting
	// a miss for a title this create owns.
	if req.Parent == title {
		return "", "", &mailError{http.StatusConflict, fmt.Sprintf(
			"%s: %s → %s — a session cannot be its own parent", CreateParentCycleLead, title, title)}
	}
	id, ptitle, found, resolveErr := m.sessionRowByTitle(repo.ID, req.Parent)
	if resolveErr != nil {
		return "", "", resolveErr
	}
	if !found {
		return "", "", m.createParentMiss(req, repo)
	}
	if id == "" {
		return "", "", &mailError{http.StatusConflict, fmt.Sprintf(
			"%s %q — that session predates stable session ids and cannot be a parent; recreate or archive it first",
			CreateParentMissLead, req.Parent)}
	}
	// Walk the resolved parent's ancestor chain for the new session's own id.
	// Unreachable with a fresh-minted id today — nothing can already descend
	// from it — but the check is the documented semantics (api.md: refuse a
	// cycle) and stays correct if creates ever reuse an id.
	if chain, _ := m.parentChainToID(repo.ID, id, newID); chain != nil {
		return "", "", &mailError{http.StatusConflict, fmt.Sprintf(
			"%s: %s — a parent must not be the session itself or one of its descendants",
			CreateParentCycleLead, strings.Join(chain, " → "))}
	}
	return id, ptitle, nil
}

// createParentMiss words the --parent refusal for a title this project does
// not hold: the cross-project refusal names the other project when the title
// lives there (the actionable half of api.md's contract), and the plain miss
// lists this project's sessions like an unknown mail recipient does.
func (m *Manager) createParentMiss(req CreateSessionRequest, repo *config.RepoContext) error {
	// A sandbox credential gets the uniform out-of-scope refusal the rest of
	// the sandbox boundary gives (authorizeSandboxSession): distinguishing
	// "the title lives in another project" from "it lives nowhere" — 409
	// versus 404 — would let it probe session titles outside its project,
	// since ScrubbedSandboxResponses sanitizes the message but keeps the
	// status. For its creates the miss is all a foreign title can be.
	foreignPath := ""
	if req.CreatedBySandbox == "" {
		foreignPath = m.foreignTitlePath(req.Parent, repo.ID)
	}
	if foreignPath != "" {
		return &mailError{http.StatusConflict, fmt.Sprintf(
			"%s: %q lives in %s — a parent must be a session in the new session's project (%s); run the create under that project, or use --report-to to direct its completion mail",
			CreateParentForeignLead, req.Parent, foreignPath, repo.IdentityPath())}
	}
	return &mailError{http.StatusNotFound, fmt.Sprintf(
		"%s %q — no session answers to it here. Sessions in this project: %s. Run `af sessions list` to see the fleet.",
		CreateParentMissLead, req.Parent, strings.Join(m.sessionTitlesForRepo(repo.ID), ", "))}
}

// foreignTitlePath is the project path of a session titled title that lives
// in a project other than repoID, "" when there is none: the materialized
// map covers live and restored rows, the disk scan what refresh skipped (a
// record it could not restore). Skipped or failed reads only ever hide a
// match, never invent one.
func (m *Manager) foreignTitlePath(title, repoID string) string {
	m.mu.Lock()
	for key, inst := range m.instances {
		if inst == nil || inst.Title != title {
			continue
		}
		if rid, _ := splitDaemonInstanceKey(key); rid != repoID {
			m.mu.Unlock()
			return inst.Path
		}
	}
	m.mu.Unlock()
	if found, _, err := collectTitleRepoPaths(title); err == nil {
		for rid, path := range found {
			if rid != repoID {
				return path
			}
		}
	}
	return ""
}

// parentChainToID walks startID's ancestor chain inside repoID and returns
// the title path when the chain contains targetID — the evidence a cycle
// refusal prints. exhausted reports a walk that stopped at
// createParentWalkLimit or on a link it already visited without reaching
// either targetID or the top: such a walk proves nothing, so a caller that
// must rule a cycle out refuses on it (a reparent), while one whose target
// cannot be in the chain may ignore it (a create's fresh id).
func (m *Manager) parentChainToID(repoID, startID, targetID string) (chain []string, exhausted bool) {
	seen := map[string]bool{}
	for id := startID; id != ""; {
		if len(chain) >= createParentWalkLimit || seen[id] {
			return nil, true
		}
		seen[id] = true
		title, parentID, ok := m.sessionRowByID(repoID, id)
		if !ok {
			return nil, false
		}
		chain = append(chain, title)
		if parentID == targetID {
			return chain, false
		}
		id = parentID
	}
	return nil, false
}

// sessionRowByTitle resolves a title inside one project to (stable id,
// canonical title): the materialized map (live and archived rows alike), then
// the pending creates — a --parent may name a session still starting — then
// the project's persisted rows for one refresh skipped. A read failure is an
// error, not a miss: reporting "no session" for a file that could not be read
// would point the refusal at the wrong cause.
func (m *Manager) sessionRowByTitle(repoID, title string) (id, canonicalTitle string, found bool, err error) {
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	if inst := m.instances[key]; inst != nil {
		m.mu.Unlock()
		return inst.ID, inst.Title, true, nil
	}
	if pending, ok := m.pendingCreates[key]; ok {
		m.mu.Unlock()
		return pending.ID, pending.Title, true, nil
	}
	m.mu.Unlock()
	data, _, err := findInstanceDataByTitle(title, repoID)
	if err != nil {
		var miss scopedInstanceMissError
		if errors.As(err, &miss) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	return data.ID, data.Title, true, nil
}

// sessionRowByID resolves a stable id inside one project to (title,
// parent_id): the tracked map, then pending creates, then the persisted rows.
// The chain walk needs parent_id, which Instance keeps unexported — so the
// tracked rows answer through their own projection (ToInstanceData) and
// pending/persisted rows carry the field directly.
func (m *Manager) sessionRowByID(repoID, id string) (title, parentID string, ok bool) {
	m.mu.Lock()
	if inst, rid := m.trackedSessionByIDLocked(id); inst != nil {
		m.mu.Unlock()
		if rid != repoID {
			return "", "", false
		}
		data := inst.ToInstanceData()
		return data.Title, data.ParentID, true
	}
	for key, pending := range m.pendingCreates {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID && pending.ID == id {
			m.mu.Unlock()
			return pending.Title, pending.ParentID, true
		}
	}
	m.mu.Unlock()
	if rows, err := loadRepoInstanceData(repoID); err == nil {
		for i := range rows {
			if rows[i].ID == id {
				return rows[i].Title, rows[i].ParentID, true
			}
		}
	}
	return "", "", false
}

// validateCreateReportTo applies the recipient rules a send's `to` already
// enforces (PR 2): grammar first — a concrete deliverable address, no groups
// or sender-only forms — then existence for a session-shaped name, so a typo
// is refused at create rather than stored as an address nothing can reach.
// "human" is always deliverable; "root" resolves like any other title.
func (m *Manager) validateCreateReportTo(addr, repoID string) error {
	if err := mail.ValidateRecipient(addr); err != nil {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: %v", CreateReportToLead, err)}
	}
	if addr == "human" {
		return nil
	}
	_, _, found, err := m.sessionRowByTitle(repoID, addr)
	if err != nil {
		return err
	}
	if !found {
		return &mailError{http.StatusNotFound, fmt.Sprintf(
			"%s %q — no session in this project answers to it. Sessions in this project: %s. Run `af sessions list` to see the fleet.",
			CreateReportToLead, addr, strings.Join(m.sessionTitlesForRepo(repoID), ", "))}
	}
	return nil
}

// sessionTitlesForRepo lists the titles a refusal may name: the
// materialized rows plus the pending creates, sorted for a stable message.
func (m *Manager) sessionTitlesForRepo(repoID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	titles := make([]string, 0, len(m.instances))
	for key, inst := range m.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID && inst != nil {
			titles = append(titles, inst.Title)
		}
	}
	for key, pending := range m.pendingCreates {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID {
			titles = append(titles, pending.Title)
		}
	}
	slices.Sort(titles)
	return titles
}
