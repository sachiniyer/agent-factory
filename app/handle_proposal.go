package app

import (
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// Proposals from the TUI (#8449 TP-8): the proposal key lists the project's
// proposals for the selected session and starts, attaches or detaches one —
// the web's Proposal modal over the same daemon routes, addressed by
// session_id the way the web addresses them. Start and attach ask the daemon
// to brief the agent itself (deliver_rules), because nothing runs
// `af proposal attach` inside the agent's pane here either. The TUI does not
// edit docs: agents edit them, and the human edits through the web.

// listProposalsThroughDaemon lists the proposals of the session's project. A
// read, so it rides the retrying transport. A package var so the app test
// suite can stub it without dialing a real daemon.
var listProposalsThroughDaemon = func(req daemon.ListProposalsRequest) (daemon.ListProposalsResponse, error) {
	var resp daemon.ListProposalsResponse
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		r, e := c.ListProposals(req)
		resp = r
		return e
	})
	return resp, err
}

// startProposalThroughDaemon creates a proposal and attaches the session. A
// mutation: a second send would find the slug taken, so it is never re-sent
// once the daemon may have received it.
var startProposalThroughDaemon = func(req daemon.StartProposalRequest) (daemon.StartProposalResponse, error) {
	var resp daemon.StartProposalResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		r, e := c.StartProposal(req)
		resp = r
		return e
	})
	return resp, err
}

// attachProposalThroughDaemon attaches the session to an existing proposal.
var attachProposalThroughDaemon = func(req daemon.AttachProposalRequest) (daemon.AttachProposalResponse, error) {
	var resp daemon.AttachProposalResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		r, e := c.AttachProposal(req)
		resp = r
		return e
	})
	return resp, err
}

// detachProposalThroughDaemon drops the session's attachment.
var detachProposalThroughDaemon = func(req daemon.DetachProposalRequest) (daemon.DetachProposalResponse, error) {
	var resp daemon.DetachProposalResponse
	err := withDaemonHTTPMutation(func(c *apiclient.Client) error {
		r, e := c.DetachProposal(req)
		resp = r
		return e
	})
	return resp, err
}

// proposalsLoadedMsg carries the project's proposals for the picker.
type proposalsLoadedMsg struct {
	target sessionActionTarget
	rows   []proposal.Summary
	err    error
}

// proposalActedMsg reports a start, attach or detach. summary is set for start
// and attach, detach for detach.
type proposalActedMsg struct {
	target  sessionActionTarget
	pick    ui.ProposalPick
	summary proposal.Summary
	detach  proposal.DetachResult
	err     error
}

// handleProposal is the proposal key: it loads the project's proposals, then
// opens the picker over them. Like `t`, it acts only while the session rail or
// a pane has focus — a rail that owns the keyboard keeps it (#1417).
func (m *home) handleProposal() (tea.Model, tea.Cmd) {
	if active := m.ring.Active(); active != layout.RegionTree && !layout.IsPaneRegion(active) {
		return m, nil
	}
	selected := m.sidebar.RowVerbTarget()
	if selected == nil {
		return m, m.noRowTargetNotice()
	}
	if selected.IsTearingDown() {
		return m, m.handleNotice(fmt.Errorf("session '%s' is being deleted", selected.Title))
	}
	if selected.IsArchived() {
		return m, m.handleNotice(fmt.Errorf("cannot change the proposal of archived session '%s'; restore it first (af sessions restore)", selected.Title))
	}
	target := captureSessionActionTarget(selected, m.repoID)
	list := listProposalsThroughDaemon
	return m, func() tea.Msg {
		resp, err := list(daemon.ListProposalsRequest{SessionID: target.id})
		return proposalsLoadedMsg{target: target, rows: resp.Proposals, err: err}
	}
}

// handleProposalsLoaded opens the picker, unless the user moved on — another
// overlay, another project, another row — while the list was in flight.
func (m *home) handleProposalsLoaded(msg proposalsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		return m, m.handleError(fmt.Errorf("could not load the proposals of session '%s': %w", msg.target.title, msg.err))
	}
	if m.state != stateDefault || !m.questionLoadStillCurrent(msg.target) {
		return m, nil
	}
	items, picks := ui.ProposalPickerRows(msg.rows, msg.target.title, msg.target.id)
	attached := len(ui.ProposalAttached(msg.rows, msg.target.title, msg.target.id)) > 0
	m.selectionOverlay = overlay.NewSelectionOverlay(ui.ProposalPickerTitle(msg.target.title, attached), items)
	m.layoutSelectionOverlay()
	m.proposalTarget = msg.target
	m.proposalPicks = picks
	m.state = stateSelectProposal
	return m, nil
}

func (m *home) closeProposalOverlays() {
	m.selectionOverlay = nil
	m.promptOverlay = nil
	m.proposalPicks = nil
	m.state = stateDefault
}

// handleStateSelectProposal submits or cancels the picker. "New proposal…"
// opens the name field; any other row acts at once.
func (m *home) handleStateSelectProposal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selectionOverlay == nil {
		m.closeProposalOverlays()
		return m, nil
	}
	if !m.selectionOverlay.HandleKeyPress(msg) {
		return m, nil
	}
	submitted := m.selectionOverlay.IsSubmitted()
	idx := m.selectionOverlay.GetSelectedIndex()
	picks, target := m.proposalPicks, m.proposalTarget
	m.closeProposalOverlays()
	if !submitted || idx < 0 || idx >= len(picks) {
		return m, nil
	}
	pick := picks[idx]
	switch pick.Kind {
	case ui.ProposalPickStart:
		m.proposalTarget = target
		m.promptOverlay = overlay.NewPromptOverlay("New proposal · "+target.title, "")
		m.promptOverlay.SetPlaceholder("auth-rework")
		m.promptOverlay.SetHints("enter start · esc cancel", "enter start · esc cancel")
		m.promptOverlay.SetStatus("Creates the proposal from the doc templates and attaches the session.")
		m.promptOverlay.SetCompact()
		m.layoutPromptOverlay()
		m.state = stateNameProposal
		return m, nil
	case ui.ProposalPickCurrent:
		return m, m.handleNotice(fmt.Errorf("session '%s' is already attached to proposal %s", target.title, pick.Slug))
	}
	return m, m.proposalActCmd(target, pick)
}

// handleStateNameProposal drives the name field. Enter starts the proposal
// once the name is one the daemon would take; a name it would refuse keeps
// the field open and says why. Esc abandons it.
func (m *home) handleStateNameProposal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.promptOverlay == nil {
		m.closeProposalOverlays()
		return m, nil
	}
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.closeProposalOverlays()
		return m, nil
	case tea.KeyEnter:
	default:
		m.promptOverlay.HandleKeyPress(msg)
		return m, nil
	}
	slug := strings.TrimSpace(m.promptOverlay.Value())
	if slug == "" {
		// The placeholder is an example, not a value, as on the web: an empty
		// submit is refused there with an error line, so it is here (#8570).
		m.promptOverlay.SetError("Name the proposal.")
		return m, nil
	}
	if err := proposal.ValidateSlug(slug); err != nil {
		m.promptOverlay.SetError("Use lowercase letters, digits and dashes, starting with a letter or digit.")
		return m, nil
	}
	target := m.proposalTarget
	m.closeProposalOverlays()
	return m, m.proposalActCmd(target, ui.ProposalPick{Kind: ui.ProposalPickStart, Slug: slug})
}

// proposalActCmd sends one verb off the event loop.
func (m *home) proposalActCmd(target sessionActionTarget, pick ui.ProposalPick) tea.Cmd {
	start, attach, detach := startProposalThroughDaemon, attachProposalThroughDaemon, detachProposalThroughDaemon
	return func() tea.Msg {
		out := proposalActedMsg{target: target, pick: pick}
		switch pick.Kind {
		case ui.ProposalPickStart:
			out.summary, out.err = start(daemon.StartProposalRequest{SessionID: target.id, Slug: pick.Slug, DeliverRules: true})
		case ui.ProposalPickAttach:
			out.summary, out.err = attach(daemon.AttachProposalRequest{SessionID: target.id, Slug: pick.Slug, DeliverRules: true})
		case ui.ProposalPickDetach:
			out.detach, out.err = detach(daemon.DetachProposalRequest{SessionID: target.id})
		default:
			out.err = errors.New("nothing to do")
		}
		return out
	}
}

// proposalVerb is the verb phrase for one pick, for the outcome and its
// failures.
func proposalVerb(pick ui.ProposalPick) (done, doing string) {
	switch pick.Kind {
	case ui.ProposalPickStart:
		return "Proposal started", "starting proposal " + pick.Slug
	case ui.ProposalPickDetach:
		return "Detached", "detaching from its proposal"
	default:
		return "Attached", "attaching to proposal " + pick.Slug
	}
}

// handleProposalActed reports the outcome. The daemon opens or closes the
// session's Docs tab itself, and the next snapshot brings it to the tab bar.
func (m *home) handleProposalActed(msg proposalActedMsg) (tea.Model, tea.Cmd) {
	done, doing := proposalVerb(msg.pick)
	if msg.err != nil && !apiclient.IsMutationCommitted(msg.err) {
		if mutationOutcomeUnknown(msg.err) {
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("%s for '%s'", doing, msg.target.title), "`af proposal list`", msg.err))
		}
		return m, m.handleError(fmt.Errorf("failed %s for '%s': %w", doing, msg.target.title, msg.err))
	}
	var text string
	warn := false
	if msg.pick.Kind == ui.ProposalPickDetach {
		text = ui.ProposalDetachOutcome(msg.target.title, msg.detach)
	} else {
		text, warn = ui.ProposalOutcome(done, msg.target.title, msg.summary)
	}
	if msg.err != nil {
		return m, m.handleNotice(fmt.Errorf("%s, with warning: %w", text, msg.err))
	}
	if warn {
		return m, m.handleNotice(errors.New(text))
	}
	return m, m.showTransientMessage(text)
}
