package app

import (
	"context"
	"os"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/layout"
)

func TestNewHomeRegistryModeSkipsRepoScopedTUIViewState(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	warnings := captureWarningLog(t)
	// Unlike newTestHome, this drives the REAL newHome — which is the point, since
	// the regression is in its launch sequence. That also means it reaches
	// refreshSidebarProjects and the real cross-repo fetcher, so without a stub it
	// spends the daemon HTTP timeout dialing a daemon no unit test has. Stub
	// BEFORE newHome: the fetch happens during construction.
	t.Cleanup(SetAllReposSnapshotFetcherForTest(func(context.Context) ([]session.InstanceData, error) {
		return nil, nil
	}))

	h := newHome(context.Background(), "bash", "", nil)

	require.Empty(t, h.repoID, "a nil repo must exercise registry mode")
	require.NotContains(t, warnings.String(), "invalid repo id: empty",
		"registry mode has no repo-scoped TUI state to restore")
}

func TestTUIViewStateRestorePanesSelectionAndFocus(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	beta := tuiStateTestInstance(t, "beta")
	h.store.AddInstance(alpha)
	h.store.AddInstance(beta)

	state := config.TUIRepoViewState{
		Selected: &config.TUIStateTarget{
			InstanceID: beta.ID,
			Title:      beta.Title,
			TabName:    "shell",
		},
		ActiveTab: &config.TUIStateTarget{
			InstanceID: beta.ID,
			Title:      beta.Title,
			TabName:    "shell",
		},
		Focus: &config.TUIStateFocus{
			Region:  tuiFocusRegionPane,
			PaneKey: tuiPaneKeyForInstance(beta, "shell"),
		},
		OpenPanes: []config.TUIStateOpenPane{
			{
				Key:        tuiPaneKeyForInstance(alpha, "agent"),
				InstanceID: alpha.ID,
				Title:      alpha.Title,
				TabName:    "agent",
				FocusRank:  1,
			},
			{
				Key:        tuiPaneKeyForInstance(beta, "shell"),
				InstanceID: beta.ID,
				Title:      beta.Title,
				TabName:    "shell",
				FocusRank:  2,
			},
		},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	require.Equal(t, 2, h.restoreTUIViewStateOnLaunch())
	resizeHome(h, 200, 40)

	require.Equal(t, 2, h.store.NumOpenPanes())
	assert.Equal(t, []string{"alpha", "beta"}, visibleTitles(h))
	assert.Equal(t, 2, h.lastLayout.PaneCount(), "restored panes are laid out side by side")
	assert.True(t, h.initialPaneOpened, "restored panes suppress startup auto-open")

	require.Same(t, beta, h.store.GetSelectedInstance())
	assert.Equal(t, 1, h.store.ActiveTab(), "active tab restores by tab name")

	focused := h.focusedOpenPane()
	require.NotNil(t, focused)
	assert.Same(t, beta, focused.Instance())
	assert.Equal(t, 1, focused.Tab())
}

// TestTUIViewStateRestoredPanesAutoHideShowsStatus is the #1535 repro: panes
// restored from persisted TUI state are laid out for the first time on the
// first real WindowSizeMsg (the restore-time relayout runs at (0,0) and falls
// through to fallback with no visible panes). When that first size is too
// narrow to fit every restored pane, the "N hidden: terminal too narrow" status
// must still surface — pre-fix newlyAutoHiddenPane saw an empty previousVisible
// and returned nil, so the user got a silently missing pane with no explanation.
func TestTUIViewStateRestoredPanesAutoHideShowsStatus(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	beta := tuiStateTestInstance(t, "beta")
	h.store.AddInstance(alpha)
	h.store.AddInstance(beta)

	state := config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{
			{
				Key:        tuiPaneKeyForInstance(alpha, "agent"),
				InstanceID: alpha.ID,
				Title:      alpha.Title,
				TabName:    "agent",
				FocusRank:  1,
			},
			{
				Key:        tuiPaneKeyForInstance(beta, "agent"),
				InstanceID: beta.ID,
				Title:      beta.Title,
				TabName:    "agent",
				FocusRank:  2,
			},
		},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	// Restore opens both panes; the restore-time relayout runs at (0,0) →
	// fallback → visiblePanes stays nil.
	require.Equal(t, 2, h.restoreTUIViewStateOnLaunch())
	require.Empty(t, h.visiblePanes, "the restore-time relayout falls through at (0,0)")
	require.Len(t, h.restoredPaneBaseline, 2, "restore seeds the auto-hide baseline")

	// A snapshot-driven relayout can land between restore and the first
	// WindowSizeMsg (sync.go relays out on reconcile). It must NOT consume the
	// baseline out from under the pending resize (#1551): the baseline survives
	// until the first sized relayout actually uses it.
	h.relayout()
	require.Len(t, h.restoredPaneBaseline, 2,
		"an intermediate no-dims relayout must not clear the restore baseline")

	// First real relayout at a width that fits only one pane: the other restored
	// pane auto-hides and the status must surface.
	resizeHome(h, layout.MultiPaneMinWidth-1, 40)

	require.Equal(t, 1, h.lastLayout.PaneCount())
	require.Equal(t, 2, h.store.NumOpenPanes(), "auto-hide retains both bindings")
	assert.Empty(t, h.restoredPaneBaseline, "the sized relayout consumes the baseline")
	assert.Contains(t, h.errBox.FullError(), "hidden — too narrow",
		"a pane hidden on the first post-restore relayout must still surface the status (#1535)")
}

// TestTUIViewStateRestoreHealsDuplicatePaneEntries pins the relaunch half of
// #3267: a TUI that ran the buggy pane-focused jump persisted TWO open-pane
// entries bound to the same (instance, tab). Restore must collapse them to one
// pane — the seen-key dedupe plus openPaneWindow's unconditional #1557 gate —
// so a relaunch heals an already-persisted duplicate instead of resurrecting
// it. The stale-name variant covers an entry whose persisted key/name predates
// a rename: it resolves to the same tab by stable ID and must fold into the
// existing pane rather than open a second one.
func TestTUIViewStateRestoreHealsDuplicatePaneEntries(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	for i, tab := range alpha.GetTabs() {
		tab.ID = []string{"id-agent", "id-shell"}[i]
	}
	h.store.AddInstance(alpha)

	shellEntry := config.TUIStateOpenPane{
		Key:        tuiPaneKeyForInstance(alpha, "shell"),
		InstanceID: alpha.ID,
		Title:      alpha.Title,
		TabID:      "id-shell",
		TabName:    "shell",
		FocusRank:  2,
	}
	dup := shellEntry
	dup.FocusRank = 3
	staleName := shellEntry
	staleName.Key = "title:alpha:tab:old-shell"
	staleName.TabName = "old-shell" // resolves to the same tab by TabID
	staleName.FocusRank = 4
	state := config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{shellEntry, dup, staleName},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	require.NotZero(t, h.restoreTUIViewStateOnLaunch())
	resizeHome(h, 200, 40)

	require.Equal(t, 1, h.store.NumOpenPanes(),
		"restore must heal persisted duplicates to one pane per (instance, tab) (#3267/#1557)")
	pane := h.store.OpenPanes()[0]
	assert.Same(t, alpha, pane.Instance())
	assert.Equal(t, 1, pane.Tab())
	assert.Equal(t, 1, h.lastLayout.PaneCount(), "the workspace lays out exactly one pane")
}

func TestTUIViewStateNoValidPanesKeepsAutoOpenFallback(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	h.store.AddInstance(alpha)

	state := config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{{
			Key:        "title:missing:tab:agent",
			InstanceID: "missing-id",
			Title:      "missing",
			TabName:    "agent",
			FocusRank:  1,
		}},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	require.Zero(t, h.restoreTUIViewStateOnLaunch())
	require.False(t, h.initialPaneOpened)

	_ = h.selectionChanged()
	require.Equal(t, 1, h.store.NumOpenPanes(), "ordinary cold-start auto-open still runs")
	assert.Same(t, alpha, h.store.OpenPanes()[0].Instance())
}

func TestTUIViewStatePreviewTickDoesNotWriteUnchangedState(t *testing.T) {
	h := newTestHome(t)
	alpha := tuiStateTestInstance(t, "alpha")
	h.store.AddInstance(alpha)
	h.sidebar.SetSelectedInstance(0)
	_ = h.selectionChanged()
	resizeHome(h, 200, 40)
	h.rememberTUIViewState()

	path, err := config.TUIStatePath()
	require.NoError(t, err)
	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "baseline snapshot must not write by itself")

	_, _ = h.Update(previewTickMsg{})
	_, statErr = os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "unchanged preview tick must not write TUI state")

	_, _ = h.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "a structural pane-open action must save TUI state")
	assert.Contains(t, string(raw), `"schema_version"`)
	assert.Contains(t, string(raw), `"open_panes"`)
}

// TestTUIViewStateRestoreArchivedSelectionFollowsLivePane is the #1559 repro:
// on relaunch the persisted selection pointed at a session that was archived
// before quit, while a LIVE session's pane was left open. restoreTUISelection
// refuses to bind the archived row, so pre-fix the store was left with no live
// selection while the workspace still rendered the live pane — an incoherent
// mix (sidebar highlights nothing/an archived row over a live workspace) whose
// archived-tail cursor stalled keyboard nav. The launch selection must instead
// follow the live pane that is actually shown, and stay keyboard-navigable.
func TestTUIViewStateRestoreArchivedSelectionFollowsLivePane(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	feature := tuiStateTestInstance(t, "feature")
	qa := tuiStateTestInstance(t, "qa")
	docs := tuiStateTestInstance(t, "docs")
	docs.SetArchived() // archived before quit; persisted as the selection
	h.store.AddInstance(feature)
	h.store.AddInstance(qa)
	h.store.AddInstance(docs)

	state := config.TUIRepoViewState{
		Selected: &config.TUIStateTarget{
			InstanceID: docs.ID,
			Title:      docs.Title,
			TabName:    "agent",
		},
		ActiveTab: &config.TUIStateTarget{
			InstanceID: docs.ID,
			Title:      docs.Title,
			TabName:    "agent",
		},
		OpenPanes: []config.TUIStateOpenPane{{
			Key:        tuiPaneKeyForInstance(qa, "shell"),
			InstanceID: qa.ID,
			Title:      qa.Title,
			TabName:    "shell",
			FocusRank:  1,
		}},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	require.Equal(t, 1, h.restoreTUIViewStateOnLaunch())
	resizeHome(h, 200, 40)

	// The live pane is shown, so the live session it belongs to is selected —
	// never the stale archived docs row.
	require.Same(t, qa, h.store.GetSelectedInstance(),
		"launch selects the live session whose pane is shown, not the archived one")
	require.Same(t, qa, h.sidebar.GetSelectedInstance(),
		"the sidebar cursor and the workspace pane refer to the same live session")
	assert.Equal(t, 1, h.store.ActiveTab(), "the active tab follows the restored pane's tab")

	// The restored selection rests on a live tab row (not an archived row), so
	// keyboard nav moves through the live tree instead of stalling on the
	// archived tail. qa sits below feature, so walking Up eventually reaches
	// feature and never gets stuck on the same row.
	sel := h.sidebar.GetSelection()
	assert.Equal(t, ui.SectionInstances, sel.Kind)
	assert.False(t, sel.IsHeader)
	require.True(t, sel.IsTab, "the restored live selection rests on a tab row")

	reachedFeature := false
	for i := 0; i < 4 && !reachedFeature; i++ {
		before := h.sidebar.GetSelection()
		h.sidebar.Up()
		after := h.sidebar.GetSelection()
		require.NotEqual(t, before, after, "Up must move the cursor — keyboard nav is not stuck")
		if h.sidebar.GetSelectedInstance() == feature {
			reachedFeature = true
		}
	}
	assert.True(t, reachedFeature, "Up walks up through the live tree to feature")

	h.sidebar.Down()
	assert.NotSame(t, feature, h.sidebar.GetSelectedInstance(),
		"Down moves back down through the live tree")
}

// TestTUIViewStateRestoreSelectionFollowsRestoredFocusPane pins the preferred
// half of the #1559 reconcile: when the archived/absent persisted selection
// forces the fallback AND multiple live panes are restored, the launch selection
// must follow the pane the persisted FOCUS points at — not merely the
// most-recently-focused pane. Here focus is pinned on feature's pane while qa's
// pane carries the higher focus-recency stamp (restored last), so the
// most-recently-focused fallback would pick qa; asserting feature proves the
// restoredFocusPane path wins.
func TestTUIViewStateRestoreSelectionFollowsRestoredFocusPane(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	feature := tuiStateTestInstance(t, "feature")
	qa := tuiStateTestInstance(t, "qa")
	docs := tuiStateTestInstance(t, "docs")
	docs.SetArchived() // archived before quit; persisted as the selection
	h.store.AddInstance(feature)
	h.store.AddInstance(qa)
	h.store.AddInstance(docs)

	state := config.TUIRepoViewState{
		Selected: &config.TUIStateTarget{
			InstanceID: docs.ID,
			Title:      docs.Title,
			TabName:    "agent",
		},
		// Focus rests on feature's pane, even though qa's pane restores last and
		// therefore carries the higher focus-recency stamp (the fallback's pick).
		Focus: &config.TUIStateFocus{
			Region:  tuiFocusRegionPane,
			PaneKey: tuiPaneKeyForInstance(feature, "agent"),
		},
		OpenPanes: []config.TUIStateOpenPane{
			{
				Key:        tuiPaneKeyForInstance(feature, "agent"),
				InstanceID: feature.ID,
				Title:      feature.Title,
				TabName:    "agent",
				FocusRank:  1,
			},
			{
				Key:        tuiPaneKeyForInstance(qa, "shell"),
				InstanceID: qa.ID,
				Title:      qa.Title,
				TabName:    "shell",
				FocusRank:  2, // restored last → highest LastFocus → the fallback pick
			},
		},
	}
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, state))

	require.Equal(t, 2, h.restoreTUIViewStateOnLaunch())

	// Assert the fallback premise BEFORE the first sized relayout: the launch
	// focus is only applied to feature's pane once the terminal has real dims, so
	// until then qa's pane (restored last) still carries the higher focus-recency
	// stamp — i.e. the most-recently-focused fallback would pick qa. The reconcile
	// runs inside restoreTUIViewStateOnLaunch above and must have picked feature.
	require.Same(t, qa, h.mostRecentlyFocusedOpenPane().Instance(),
		"premise: qa's pane carries the higher focus-recency stamp (the fallback pick)")
	require.Same(t, feature, h.store.GetSelectedInstance(),
		"launch selects the FOCUSED pane's session, not the most-recently-focused fallback")
	require.Same(t, feature, h.sidebar.GetSelectedInstance(),
		"the sidebar cursor follows the focused pane's session")
	assert.Equal(t, 0, h.store.ActiveTab(),
		"the active tab follows the focused pane's tab (feature/agent)")

	// The coherence survives the first real relayout (which applies the restored
	// pane focus): the selection stays on the focused session.
	resizeHome(h, 200, 40)
	require.Same(t, feature, h.store.GetSelectedInstance(),
		"the focused-pane selection remains coherent after layout")
}

func tuiStateTestInstance(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst := instanceWithFakeBackend(t, title)
	inst.AddTabForTest("agent", session.TabKindAgent)
	inst.AddTabForTest("shell", session.TabKindShell)
	return inst
}

// TestTUIViewStateRestoredPaneSaysReconnecting is #8596: a restored pane's
// window is new, and it painted blank for seconds until its first capture
// landed. It now shows a static "Reconnecting…" hint until then.
func TestTUIViewStateRestoredPaneSaysReconnecting(t *testing.T) {
	h := newTestHome(t)
	h.initialPaneOpened = false
	alpha := tuiStateTestInstance(t, "alpha")
	h.store.AddInstance(alpha)
	require.NoError(t, config.SaveTUIRepoViewState(h.repoID, config.TUIRepoViewState{
		OpenPanes: []config.TUIStateOpenPane{{
			Key:        tuiPaneKeyForInstance(alpha, "agent"),
			InstanceID: alpha.ID,
			Title:      alpha.Title,
			TabName:    "agent",
			FocusRank:  1,
		}},
	}))

	require.Equal(t, 1, h.restoreTUIViewStateOnLaunch())
	resizeHome(h, 200, 40)
	assert.Contains(t, h.View(), "Reconnecting…",
		"a restored pane says it is reconnecting until its first capture lands")
}
