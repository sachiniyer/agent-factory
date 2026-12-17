package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
)

type recoveryNotice struct{ condition, detail, action string }

func (m *home) showRecovery(condition, detail, action string, err error) tea.Cmd {
	return m.showSessionRecovery("", m.repoID, m.repoRoot, condition, detail, action, err)
}

// showSessionRecovery is showRecovery for a failed action on the session titled
// title, which ran in the project repoID (rooted at repoRoot when it began). A
// failure for a project the user is leaving (#7379) or has left (#7381) raises
// no modal: it would hold the screen while keys are held for a switch, or sit
// over a project it is not about. The bar says it instead, naming the session
// and the project the action ran in — never the one on screen, which may be a
// later project still loading or already committed.
func (m *home) showSessionRecovery(title, repoID, repoRoot, condition, detail, action string, err error) tea.Cmd {
	if m.actionElsewhere(repoID) {
		return m.handleError(elsewhereFailure(condition, title, m.actionProject(repoID, repoRoot), detail))
	}
	m.recovery = &recoveryNotice{condition, detail, action}
	// The recovery overlay is a stateless modal — it never changes m.state — so
	// the state-keyed clearStaleClickTrackerAfter gate in Update cannot see this
	// excursion. Clear the tracker at the raise boundary instead, so a
	// pre-recovery press cannot pair with a post-recovery press into a false
	// double click (#1731, regressed by the recovery overlay added in 4af1c606).
	// Neither dismissal path re-seeds (both early-return before trackClick), so a
	// single clear here is sufficient.
	m.lastClickZone = ""
	m.lastClickAt = time.Time{}
	return m.handleError(err)
}

// actionElsewhere reports whether an action that ran in project repoID is about
// a project other than the one on screen: one the user is leaving (#7379) or has
// left (#7381). Its reports then name that project, and none opens a modal.
func (m *home) actionElsewhere(repoID string) bool {
	return m.leavingProject() || repoID != m.repoID
}

// actionProject names the project an action ran in: the one on screen when it
// is that project, else the root the action captured when it began.
func (m *home) actionProject(repoID, repoRoot string) string {
	root := repoRoot
	if repoID == m.repoID {
		root = m.repoRoot
	}
	if root == "" {
		return "another project"
	}
	return filepath.Base(root)
}

// outcomeScope words an outcome-unknown report (mutationOutcomeError) about an
// action that ran in project repoID: the action, and where to check before
// trying again. For an action elsewhere that is the project's session list,
// never "the sidebar" — the sidebar on screen is another project's (#7386).
func (m *home) outcomeScope(action, repoID, repoRoot string) (string, string) {
	if !m.actionElsewhere(repoID) {
		return action, "the sidebar"
	}
	project := m.actionProject(repoID, repoRoot)
	return action + " in " + project, project + "'s session list"
}

// elsewhereFailure is the bar's report of an action that failed in a project the
// user is not looking at: the recovery screen's condition and detail, plus the
// session and project the screen would have been showing over.
func elsewhereFailure(condition, title, project, detail string) error {
	if title == "" {
		return fmt.Errorf("%s in %s — %s", condition, project, detail)
	}
	return fmt.Errorf("%s %q in %s — %s", condition, title, project, detail)
}

// keepFailedCreate keeps a failed create's draft for the next create in the
// project it was made in, replacing only that project's earlier one (#7386).
func (m *home) keepFailedCreate(msg *instanceStartedMsg) {
	if m.failedCreates == nil {
		m.failedCreates = map[string]*instanceStartedMsg{}
	}
	m.failedCreates[msg.repoID] = msg
}

// restoreFailedCreate reopens the captured draft, never a newer form. A user
// who navigated away can recover it with the next create action in its project.
// The returned cmd re-fetches the account the daemon would apply to an implicit
// submit — the draft carries only the WIRE account, which is "" for an unchosen
// preselect (#4889 review) — so a restored form must not claim "no account" for
// a retry that will run as the configured default.
func (m *home) restoreFailedCreate() (bool, tea.Cmd) {
	failed := m.failedCreates[m.repoID]
	// Never while a project switch is pending: the draft is for the project the
	// user is leaving, and stays kept for its next create (#7379).
	if failed == nil || failed.draft == nil || failed.draft.RepoPath != m.repoRoot || m.namingInstance != nil || m.leavingProject() {
		return false, nil
	}
	req := failed.draft
	instance := failed.instance
	_ = instance.Transition(session.ClearOp())
	_ = instance.Transition(session.BeginCreate())
	m.store.AddInstance(instance)
	// Named before it is selected: the draft can carry the very title the
	// daemon refused, and the select must not read it as that session (#7060).
	m.setNamingInstance(instance)
	m.sidebar.SelectInstance(instance)
	// The field re-seeds from the placeholder's Program — the value the user was
	// shown — not req.Program, which is the WIRE value and is "" for a submit
	// whose program was implicit (#4889 review). What a resubmit SENDS depends
	// on what the original request sent, though: an explicit program stays
	// explicit (it is a choice the user already committed), while an implicit
	// one stays implicit so a retry resolves the live default_program again —
	// the failure that produced this draft may well be the old default going
	// away, and replaying it as a pick would retry the same dead program.
	m.pendingProgram, m.pendingPrompt = instance.Program, failed.rawPrompt
	m.pendingBackend, m.pendingHost, m.pendingAccount = req.Backend, req.Host, req.Account
	// The checkout toggle comes back as it was sent (#8449): a refusal such as
	// a branch another session holds is fixed outside the form, then retried.
	m.setPendingInPlace(req.InPlace)
	// The wire values can't tell a user choice from a derived one: a program
	// the account-pairing pinned is indistinguishable from a pick, and a
	// deliberate "Ambient identity" is indistinguishable from an untouched
	// field. The draft carries the original chosen flags for exactly this
	// (#4889 review): restore the flags so an account-pinned program goes back
	// to config-following.
	//
	// Only a NAMED account survives as chosen: a chosen-ambient draft has
	// AccountChosen but Account "", which sendProgramForCreate does not pin
	// and the retry sends as ""+"" — daemon-side resolution. Keeping the flag
	// would skip the refreshes below and leave the display describing defaults
	// that may already have moved, so the flag records the pinning decision —
	// "a named account was chosen" — which is the only decision the wire can
	// still see (#4889 review).
	m.pendingAccountChosen = req.AccountChosen && req.Account != ""
	m.pendingProgramChosen = req.ProgramChosen
	if !m.pendingProgramChosen && !m.pendingAccountChosen {
		if isRemoteTarget() {
			// pendingProgram already holds the placeholder's remote-resolved
			// seed; the local config read cannot see the daemon host's
			// default_program, so re-ask ListPrograms and gate submit on the
			// answer — the same contract a fresh remote form gets (#4889
			// review).
			m.remoteDefaultPending = true
			m.menu.SetNamingHasPrompt(strings.TrimSpace(m.pendingPrompt) != "")
			m.menu.SetNamingBackend(m.backendPicked())
			m.menu.SetNamingAccount(m.pendingAccount != "")
			m.state = stateNew
			m.menu.SetState(ui.StateNewInstance)
			delete(m.failedCreates, m.repoID)
			return true, tea.Batch(
				m.fetchAccountDefault(instance, sessionenv.AgentForCommand(m.pendingProgram)),
				m.fetchRemoteDefaultProgram(instance))
		}
		// Re-resolve the live default for the restored field's seed: the
		// displayed program is what a retry's implicit "" will resolve to, so
		// it should be the CURRENT default, not the stale one the failed form
		// happened to show (#4889 review).
		//
		// A CHOSEN named account forbids the re-resolve: the wire program was
		// the displayed one pinned to keep the pair, so instance.Program is
		// the agent that account's registry belongs to. Refreshing it onto a
		// moved default would re-pair (for example) claude's "work" account
		// with codex on the retry — silently wrong or a registry mismatch
		// (#4889 review).
		m.refreshDefaultProgram()
		m.pendingProgram = m.defaultProgram()
	}
	m.menu.SetNamingHasPrompt(strings.TrimSpace(m.pendingPrompt) != "")
	m.menu.SetNamingBackend(m.backendPicked())
	m.menu.SetNamingAccount(m.pendingAccount != "")
	m.state = stateNew
	m.menu.SetState(ui.StateNewInstance)
	delete(m.failedCreates, m.repoID)
	if m.pendingAccountChosen {
		return true, nil
	}
	// The draft proves only that no account was SENT — an unchosen preselect
	// and a chosen ambient identity both leave req.Account empty, so the
	// restored field would read "no account" while the retry applies the
	// configured default. Re-fetch it exactly as a fresh form does (#4889
	// review).
	return true, m.fetchAccountDefault(instance, sessionenv.AgentForCommand(m.pendingProgram))
}
