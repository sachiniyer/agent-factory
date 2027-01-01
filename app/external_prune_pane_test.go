package app

import (
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

// deliverSnapshot sends the daemon snapshot for the given rows, delivered through the
// real poll handler (handleSnapshot, then the background selectionChanged).
func deliverSnapshot(h *home, insts ...*session.Instance) {
	data := make([]session.InstanceData, 0, len(insts))
	for _, inst := range insts {
		data = append(data, inst.ToInstanceData())
	}
	_, _ = h.Update(snapshotFetchedMsg{repoID: h.repoID, data: data})
}

// requireWorkspaceShowsSelection asserts the #8981 contract: the selection sits
// on a session and the workspace shows it, not the "No panes" empty state.
func requireWorkspaceShowsSelection(t *testing.T, h *home) {
	t.Helper()
	sel := h.sidebar.GetSelectedInstance()
	require.NotNil(t, sel, "the cursor lands on a surviving session")
	require.Equal(t, 1, h.store.NumOpenPanes(), "the workspace has a pane for the new selection")
	assert.Same(t, sel, h.effectivePaneBinding(h.store.OpenPanes()[0]).instance,
		"the pane shows the row the cursor landed on")
	assert.NotContains(t, ansi.Strip(h.View()), "No panes")
}

// TestExternalKillOfSelectedPaneShowsNextSelection (#8981): `af sessions kill`
// on the selected session, whose pane is the only one open. The cursor moves
// to a neighbour; the workspace must show it instead of "No panes".
func TestExternalKillOfSelectedPaneShowsNextSelection(t *testing.T) {
	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")
	gamma := h.store.GetInstanceByTitle("gamma")
	h.sidebar.SelectInstance(beta)
	_ = h.selectionChanged()
	openTestPane(t, h, beta, 0)
	h.focusRegion(layout.RegionTree)
	require.Equal(t, 1, h.store.NumOpenPanes())

	deliverSnapshot(h, alpha, gamma) // beta killed from outside

	require.False(t, h.store.ContainsInstance(beta))
	requireWorkspaceShowsSelection(t, h)

	// j/k keeps previewing from there, as it does without the kill.
	other := alpha
	if h.sidebar.GetSelectedInstance() == alpha {
		other = gamma
	}
	h.sidebar.SelectInstance(other)
	_ = h.selectionChanged()
	assert.Same(t, other, h.effectivePaneBinding(h.store.OpenPanes()[0]).instance,
		"j/k previews the next row in the pane")
}

// TestRestoreAfterArchiveShowsRestoredSession (#8981): archiving the session
// whose pane was the only one closes that pane; restoring it auto-selects the
// row, which must then show in the workspace.
func TestRestoreAfterArchiveShowsRestoredSession(t *testing.T) {
	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")
	gamma := h.store.GetInstanceByTitle("gamma")
	h.sidebar.SelectInstance(beta)
	_ = h.selectionChanged()
	openTestPane(t, h, beta, 0)
	h.focusRegion(layout.RegionTree)

	archived := beta.ToInstanceData()
	archived.Liveness = session.LiveArchived
	_, _ = h.Update(snapshotFetchedMsg{repoID: h.repoID, data: []session.InstanceData{
		alpha.ToInstanceData(), archived, gamma.ToInstanceData(),
	}})
	h.sidebar.SelectInstance(beta)
	_ = h.selectionChanged()
	require.Zero(t, h.store.NumOpenPanes(), "an archived row gets no pane")

	restored := instanceWithFakeBackend(t, "beta")
	restored.ID = beta.ID
	restored.CreatedAt = beta.CreatedAt
	restored.AddTabForTest("agent", session.TabKindAgent)
	t.Cleanup(SetInstanceBuilderForTest(func(session.InstanceData) (*session.Instance, error) {
		return restored, nil
	}))
	deliverSnapshot(h, alpha, restored, gamma)

	require.Same(t, restored, h.sidebar.GetSelectedInstance(), "restore keeps the restored row selected")
	requireWorkspaceShowsSelection(t, h)
}

// TestExternalKillOfUnselectedSessionLeavesPreview (#8981): a kill of a
// session that is neither selected nor in a pane changes nothing on screen —
// the current preview stays where it is.
func TestExternalKillOfUnselectedSessionLeavesPreview(t *testing.T) {
	h := paneTestHome(t)
	alpha := h.store.GetInstanceByTitle("alpha")
	beta := h.store.GetInstanceByTitle("beta")
	openTestPane(t, h, alpha, 0)
	h.focusRegion(layout.RegionTree)
	h.sidebar.SelectInstance(beta)
	_ = h.selectionChanged()
	require.NotNil(t, h.panePreviewTxn, "precondition: beta previews in alpha's pane")
	pane := h.store.OpenPanes()[0]

	deliverSnapshot(h, alpha, beta) // gamma killed from outside

	require.Equal(t, 1, h.store.NumOpenPanes())
	assert.Same(t, pane, h.store.OpenPanes()[0], "the same pane stays open")
	assert.Same(t, alpha, pane.Instance(), "its committed binding is untouched")
	require.NotNil(t, h.panePreviewTxn, "the preview survives")
	assert.Same(t, beta, h.panePreviewTxn.target.instance, "and still shows beta")
}
