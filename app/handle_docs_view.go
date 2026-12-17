package app

import (
	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
)

// The read-only Docs tab (#8449 TP-9). Enter or the attach key on a proposal's
// Docs tab — which has no PTY, and used to only refuse — opens ui.DocsView over
// the workspace: the proposal's docs rendered as markdown, one at a time, with
// the web Docs tab's doc strip and open-question count. It reads over the
// routes the web Docs tab reads, addressed by the tab's session; it writes
// nothing. The docs are edited by agents and in the web UI.

// getProposalThroughDaemon reads a proposal's docs. A read, so it rides the
// retrying transport. A package var so the app test suite can stub it.
var getProposalThroughDaemon = func(req daemon.GetProposalRequest) (daemon.GetProposalResponse, error) {
	var resp daemon.GetProposalResponse
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		r, e := c.GetProposal(req)
		resp = r
		return e
	})
	return resp, err
}

// readProposalDocThroughDaemon reads one doc's text. A read: the daemon at
// most commits an uncommitted on-disk edit it finds (a snapshot), which a
// replayed read finds already committed and leaves alone.
var readProposalDocThroughDaemon = func(req daemon.ReadProposalDocRequest) (daemon.ReadProposalDocResponse, error) {
	var resp daemon.ReadProposalDocResponse
	err := withDaemonHTTP(func(c *apiclient.Client) error {
		r, e := c.ReadProposalDoc(req)
		resp = r
		return e
	})
	return resp, err
}

// docsDetailMsg carries a proposal's doc list for the open view; gen fences
// it to the view it was asked for.
type docsDetailMsg struct {
	gen    int
	detail daemon.GetProposalResponse
	err    error
}

// docsTextMsg carries one doc's text for the open view.
type docsTextMsg struct {
	gen  int
	file string
	text string
	err  error
}

// docsTabSlug returns the proposal a Docs tab shows, and false for any other
// tab.
func docsTabSlug(inst *session.Instance, tabIdx int) (string, bool) {
	if inst == nil {
		return "", false
	}
	tabs := inst.GetTabs()
	if tabIdx < 0 || tabIdx >= len(tabs) || tabs[tabIdx] == nil || tabs[tabIdx].Kind != session.TabKindDocs {
		return "", false
	}
	return tabs[tabIdx].Proposal, tabs[tabIdx].Proposal != ""
}

// openDocsViewIfDocsTab opens the Docs view when (inst, tabIdx) is a Docs tab.
// handled is false for every other tab, so the caller's attach path goes on.
func (m *home) openDocsViewIfDocsTab(inst *session.Instance, tabIdx int) (cmd tea.Cmd, handled bool) {
	slug, ok := docsTabSlug(inst, tabIdx)
	if !ok {
		return nil, false
	}
	m.docsGen++
	m.docsView = ui.NewDocsView(slug)
	m.docsTarget = captureSessionActionTarget(inst, m.repoID)
	m.state = stateDocsView
	return m.loadDocsDetailCmd(), true
}

func (m *home) loadDocsDetailCmd() tea.Cmd {
	gen, sessionID, slug := m.docsGen, m.docsTarget.id, m.docsView.Slug()
	get := getProposalThroughDaemon
	return func() tea.Msg {
		d, err := get(daemon.GetProposalRequest{SessionID: sessionID, Slug: slug})
		return docsDetailMsg{gen: gen, detail: d, err: err}
	}
}

func (m *home) loadDocTextCmd(file string) tea.Cmd {
	gen, sessionID, slug := m.docsGen, m.docsTarget.id, m.docsView.Slug()
	read := readProposalDocThroughDaemon
	return func() tea.Msg {
		r, err := read(daemon.ReadProposalDocRequest{SessionID: sessionID, Slug: slug, Doc: file})
		return docsTextMsg{gen: gen, file: file, text: r.Text, err: err}
	}
}

// docsReplyCurrent reports whether a reply belongs to the view still open.
func (m *home) docsReplyCurrent(gen int) bool {
	return m.state == stateDocsView && m.docsView != nil && gen == m.docsGen
}

func (m *home) handleDocsDetail(msg docsDetailMsg) (tea.Model, tea.Cmd) {
	if !m.docsReplyCurrent(msg.gen) {
		return m, nil
	}
	if msg.err != nil {
		m.docsView.SetError(msg.err)
		return m, nil
	}
	m.docsView.SetProposal(msg.detail)
	if m.docsView.NeedsCurrent() {
		return m, m.loadDocTextCmd(m.docsView.Current())
	}
	return m, nil
}

func (m *home) handleDocsText(msg docsTextMsg) (tea.Model, tea.Cmd) {
	if !m.docsReplyCurrent(msg.gen) {
		return m, nil
	}
	if msg.err != nil {
		m.docsView.SetDocError(msg.file, msg.err)
		return m, nil
	}
	m.docsView.SetDoc(msg.file, msg.text)
	return m, nil
}

// handleStateDocsView routes keys while the view is open: it scrolls, moves
// between docs, reloads, and closes. No key edits anything.
func (m *home) handleStateDocsView(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.docsView == nil {
		m.closeDocsView()
		return m, nil
	}
	k := m.docsView.HandleKey(msg)
	switch {
	case k.Close:
		m.closeDocsView()
		return m, nil
	case k.Reload:
		// A new generation drops any reply still in flight for the old state.
		m.docsGen++
		return m, m.loadDocsDetailCmd()
	case k.Load != "":
		return m, m.loadDocTextCmd(k.Load)
	}
	return m, nil
}

func (m *home) closeDocsView() {
	m.docsView = nil
	m.docsTarget = sessionActionTarget{}
	m.docsGen++
	m.state = stateDefault
}

// renderDocsOverlay frames the view as a pane-hosted modal, sized larger than
// the editors that share the framing: it is a reading surface.
func (m *home) renderDocsOverlay() string {
	r := m.modalContentRect(hooksOverlayStyle, m.preferredDocsWidth(), int(float32(m.termHeight)*0.85))
	return m.renderFittedPaneOverlay(r, m.docsView.SetSize, m.docsView.String)
}

func (m *home) preferredDocsWidth() int {
	return max(int(float32(m.termWidth)*0.8), 60)
}
