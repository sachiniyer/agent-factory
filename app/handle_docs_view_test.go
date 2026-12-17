package app

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
)

// docsTabInstance is a live row carrying a Terminal tab and the Docs tab of
// slug, both added explicitly. It returns the two tabs' indexes as the roster
// reports them, so no test assumes how many tabs a fresh instance starts with.
func docsTabInstance(t *testing.T, title, slug string) (inst *session.Instance, docsIdx, shellIdx int) {
	t.Helper()
	inst = proposalRowInstance(t, title)
	inst.AddTabForTest("Terminal", session.TabKindShell)
	inst.AddTabForTest("Proposal", session.TabKindDocs)
	docsIdx, shellIdx = -1, -1
	for i, tab := range inst.GetTabs() {
		switch {
		case tab != nil && tab.Kind == session.TabKindDocs && tab.Name == "Proposal":
			docsIdx = i
		case tab != nil && tab.Kind == session.TabKindShell && tab.Name == "Terminal":
			shellIdx = i
		}
	}
	require.GreaterOrEqual(t, docsIdx, 0, "the Docs tab was added")
	require.GreaterOrEqual(t, shellIdx, 0, "the Terminal tab was added")
	inst.GetTabs()[docsIdx].Proposal = slug
	return inst, docsIdx, shellIdx
}

type docsSeams struct {
	gets  []daemon.GetProposalRequest
	reads []daemon.ReadProposalDocRequest
}

func stubDocsSeams(t *testing.T, docs map[string]string) *docsSeams {
	t.Helper()
	s := &docsSeams{}
	pg, pr := getProposalThroughDaemon, readProposalDocThroughDaemon
	getProposalThroughDaemon = func(req daemon.GetProposalRequest) (daemon.GetProposalResponse, error) {
		s.gets = append(s.gets, req)
		var refs []proposal.DocRef
		for name := range docs {
			refs = append(refs, proposal.DocRef{Name: strings.TrimSuffix(name, ".md"), File: name})
		}
		return daemon.GetProposalResponse{Slug: req.Slug, Docs: refs, OpenQuestions: 1}, nil
	}
	readProposalDocThroughDaemon = func(req daemon.ReadProposalDocRequest) (daemon.ReadProposalDocResponse, error) {
		s.reads = append(s.reads, req)
		text, ok := docs[req.Doc]
		if !ok {
			return daemon.ReadProposalDocResponse{}, errors.New("no such doc")
		}
		return daemon.ReadProposalDocResponse{Slug: req.Slug, Doc: req.Doc, Text: text}, nil
	}
	t.Cleanup(func() { getProposalThroughDaemon, readProposalDocThroughDaemon = pg, pr })
	return s
}

// runDocsCmd runs a load and feeds its reply back, returning the follow-up.
func runDocsCmd(t *testing.T, h *home, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	require.NotNil(t, cmd)
	_, next := h.Update(cmd())
	return next
}

func TestEnterOnADocsTabOpensTheReadOnlyView(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	inst, docsIdx, _ := docsTabInstance(t, "worker", "auth")
	h.store.AddInstance(inst)
	h.sidebar.SetSelectedInstance(0)
	h.store.SetActiveTab(docsIdx)
	seams := stubDocsSeams(t, map[string]string{
		"goals.md": "# Goals\n\n> [!question] Which database?\n\nShip **it**.",
		"api.md":   "# API\n\n- one route",
	})

	cmd, ok := h.openDocsViewIfDocsTab(inst, docsIdx)
	require.True(t, ok)
	require.Equal(t, stateDocsView, h.state)
	next := runDocsCmd(t, h, cmd)
	require.Equal(t, []daemon.GetProposalRequest{{SessionID: inst.ID, Slug: "auth"}}, seams.gets,
		"the proposal is read by the tab's session, as the web reads it")
	require.Nil(t, runDocsCmd(t, h, next))
	require.Equal(t, []daemon.ReadProposalDocRequest{{SessionID: inst.ID, Slug: "auth", Doc: "goals.md"}}, seams.reads,
		"the first doc in template order is read first")

	view := xansi.Strip(h.View())
	for _, want := range []string{"Proposal · auth · 1 open question · read-only", "goals · api", "Question · Which database?", "Ship it."} {
		require.Contains(t, view, want)
	}

	_, cmd = h.Update(tea.KeyMsg{Type: tea.KeyRight})
	require.Nil(t, runDocsCmd(t, h, cmd))
	require.Contains(t, xansi.Strip(h.View()), "• one route")

	_, cmd = h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	require.Nil(t, cmd)
	require.Equal(t, stateDefault, h.state)
	require.Nil(t, h.docsView)
}

func TestDocsViewDropsRepliesForAClosedView(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	inst, docsIdx, _ := docsTabInstance(t, "worker", "auth")
	h.store.AddInstance(inst)
	stubDocsSeams(t, map[string]string{"goals.md": "x"})

	cmd, ok := h.openDocsViewIfDocsTab(inst, docsIdx)
	require.True(t, ok)
	reply := cmd()
	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyEsc})
	_, next := h.Update(reply)
	require.Nil(t, next, "a reply for a closed view loads nothing")
	require.Equal(t, stateDefault, h.state)
}

func TestDocsViewReportsAProposalItCannotRead(t *testing.T) {
	h := newTestHome(t)
	resizeHome(h, 160, 48)
	inst, docsIdx, _ := docsTabInstance(t, "worker", "auth")
	h.store.AddInstance(inst)
	stubDocsSeams(t, nil)
	getProposalThroughDaemon = func(daemon.GetProposalRequest) (daemon.GetProposalResponse, error) {
		return daemon.GetProposalResponse{}, errors.New("proposal \"auth\" not found")
	}

	cmd, _ := h.openDocsViewIfDocsTab(inst, docsIdx)
	require.Nil(t, runDocsCmd(t, h, cmd))
	require.Contains(t, xansi.Strip(h.View()), "Could not read proposal auth: proposal \"auth\" not found")
}

func TestOnlyDocsTabsOpenTheDocsView(t *testing.T) {
	h := newTestHome(t)
	inst, _, shellIdx := docsTabInstance(t, "worker", "auth")
	_, ok := h.openDocsViewIfDocsTab(inst, shellIdx)
	require.False(t, ok, "a Terminal tab attaches as before")
	_, ok = h.openDocsViewIfDocsTab(inst, len(inst.GetTabs()))
	require.False(t, ok, "an index past the roster opens nothing")
	require.Equal(t, stateDefault, h.state)
}
