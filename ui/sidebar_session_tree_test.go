package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// newSessionTreeSidebar builds a sidebar over sessions named by title, each
// drawn under the session its entry names ("" for the top layer), in order.
func newSessionTreeSidebar(t *testing.T, shape [][2]string) (*Sidebar, map[string]*session.Instance) {
	t.Helper()
	s := NewSidebar(store.NewProjection())
	dir := t.TempDir()
	byTitle := map[string]*session.Instance{}
	for _, e := range shape {
		inst, err := session.NewInstance(session.InstanceOptions{ID: "id-" + e[0], Title: e[0], Path: dir, Program: "test"})
		require.NoError(t, err)
		if e[1] != "" {
			inst.ReconcileShownUnder("id-" + e[1])
		}
		byTitle[e[0]] = inst
		addTestInstance(s, inst)
	}
	return s, byTitle
}

// sessionRows lists the drawn session rows (no headers, no tab rows) as
// "title@depth".
func sessionRows(s *Sidebar) []string {
	s.syncFromStore()
	var out []string
	for _, item := range s.visibleItems {
		if item.Kind != SectionInstances || item.IsHeader || item.IsTab {
			continue
		}
		inst := s.proj.GetInstances()[item.ItemIndex]
		out = append(out, inst.Title+"@"+string(rune('0'+item.Tree.Depth)))
	}
	return out
}

func indexOf(s *Sidebar, inst *session.Instance) int {
	for i, x := range s.proj.GetInstances() {
		if x == inst {
			return i
		}
	}
	return -1
}

var demoTree = [][2]string{
	{"lead", ""}, {"worker-a", "lead"}, {"worker-b", "lead"}, {"helper", "worker-a"}, {"solo", ""},
}

// A list without any parent draws exactly as before: every row at the top
// layer, no count, no indent.
func TestSessionTreeFlatListIsUnchanged(t *testing.T) {
	s, _ := newSessionTreeSidebar(t, [][2]string{{"one", ""}, {"two", ""}, {"three", ""}})
	s.SetSize(40, 24)
	assert.Equal(t, []string{"one@0", "two@0", "three@0"}, sessionRows(s))
	out := s.String()
	assert.NotContains(t, out, "+")
	for _, item := range s.visibleItems {
		assert.Equal(t, tree.TreeMark{}, item.Tree)
	}
}

// Parents start folded and say how many sessions are below; z unfolds and
// folds the selected row, and j/k walks only the drawn rows.
func TestSessionTreeFoldsByDefaultAndToggles(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	assert.Equal(t, []string{"lead@0", "solo@0"}, sessionRows(s), "folded by default")
	assert.Contains(t, s.String(), "+3", "the folded row counts every session below it")

	s.SetSelectedInstance(indexOf(s, by["lead"]))
	require.True(t, s.ToggleTreeFold())
	assert.Equal(t, []string{"lead@0", "worker-a@1", "worker-b@1", "solo@0"}, sessionRows(s))
	assert.Same(t, by["lead"], s.GetSelectedInstance(), "the cursor stays on the toggled row")

	// j/k order follows the drawn rows: from worker-a the next session row is
	// worker-b, not the folded helper.
	s.SetSelectedInstance(indexOf(s, by["worker-a"]))
	for s.GetSelectedInstance() == by["worker-a"] {
		s.Down()
	}
	assert.Same(t, by["worker-b"], s.GetSelectedInstance())

	s.SetSelectedInstance(indexOf(s, by["lead"]))
	require.True(t, s.ToggleTreeFold())
	assert.Equal(t, []string{"lead@0", "solo@0"}, sessionRows(s), "z folds it again")

	s.SetSelectedInstance(indexOf(s, by["solo"]))
	assert.False(t, s.ToggleTreeFold(), "a row with nothing below has nothing to fold")
}

// The selected session is always drawn: selecting a session deep in a fold —
// a search pick, a deep link — unfolds the rows above it.
func TestSessionTreeSelectionOpensItsAncestors(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	s.SetSelectedInstance(indexOf(s, by["helper"]))
	assert.Equal(t, []string{"lead@0", "worker-a@1", "helper@2", "worker-b@1", "solo@0"}, sessionRows(s))
	assert.Same(t, by["helper"], s.GetSelectedInstance())
	assert.Equal(t, []string{"id-lead", "id-worker-a"}, s.treeOpenIDs())
}

// While the status filter hides a state, every row is unfolded so no match
// hides in a fold.
func TestSessionTreeFilterUnfoldsEverything(t *testing.T) {
	s, _ := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	s.SetRailStatesShown(map[tree.RailState]bool{
		tree.RailStateAttention: true, tree.RailStateIdle: true, tree.RailStateWorking: true,
		tree.RailStateWaitingLimit: true, tree.RailStateBroken: false, tree.RailStateArchived: true,
	})
	require.True(t, s.RailFilterActive())
	assert.Equal(t, []string{"lead@0", "worker-a@1", "helper@2", "worker-b@1", "solo@0"}, sessionRows(s))
}

// Children are indented under their parent in the drawn list, and a folded
// row shows the needs-you mark when a session below it needs the person.
func TestSessionTreeDrawsIndentAndFoldedMark(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	s.SetSelectedInstance(indexOf(s, by["worker-a"]))
	out := s.String()
	lead, worker := treeLineWith(out, "lead"), treeLineWith(out, "worker-b")
	require.NotEmpty(t, lead)
	require.NotEmpty(t, worker)
	assert.Greater(t, leadingSpaces(worker), leadingSpaces(lead), "a child is indented under its parent:\n%s", out)

	r := tree.NewInstanceRenderer()
	r.SetWidth(36)
	r.SetTreeMark(tree.TreeMark{Below: 2, BelowNeedsYou: true})
	drawn := r.Render(by["lead"], 1, false, false, false)
	assert.Contains(t, drawn, "+2")
	assert.Contains(t, drawn, "!")
}

// "Move under…" offers the live sessions other than the moved one
// and the sessions below it.
func TestSessionTreeMoveUnderTargets(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	var titles []string
	for _, inst := range s.MoveUnderTargets(by["worker-a"]) {
		titles = append(titles, inst.Title)
	}
	assert.Equal(t, []string{"lead", "worker-b", "solo"}, titles)
	assert.Empty(t, s.MoveUnderTargets(nil))
}

func treeLineWith(out, title string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, title) {
			return l
		}
	}
	return ""
}

func leadingSpaces(line string) int {
	plain := stripANSI(line)
	return len(plain) - len(strings.TrimLeft(plain, " │"))
}

// A folded parent's needs-you mark follows its child's attention with the
// cursor resting on the Sessions header, where no snapshot re-pin bumps the
// selection: setting it lights the mark, clearing it puts it out (#8909
// review P2).
func TestSessionTreeFoldedMarkFollowsAttentionWithCursorOnHeader(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	by["helper"].SetStatusForTest(session.Ready)
	s.syncFromStore()
	s.selectedIdx = 0
	require.True(t, s.rawSelection().IsHeader, "the cursor rests on the Sessions header")
	require.False(t, leadMark(s).BelowNeedsYou)

	_, err := by["helper"].SetAttention("pick one", time.Unix(1_000, 0))
	require.NoError(t, err)
	require.True(t, tree.AttentionShown(by["helper"]))
	assert.True(t, leadMark(s).BelowNeedsYou, "the mark appears without a selection change")

	_, cleared := by["helper"].ClearAttention(time.Time{})
	require.True(t, cleared)
	assert.False(t, leadMark(s).BelowNeedsYou, "and goes out again")
	assert.True(t, s.rawSelection().IsHeader, "the cursor stayed on the header")
}

// leadMark is the drawn tree mark of the lead row, after the same lazy sync
// every read performs.
func leadMark(s *Sidebar) tree.TreeMark {
	s.syncFromStore()
	for _, item := range s.visibleItems {
		if item.Kind == SectionInstances && !item.IsHeader && !item.IsTab && s.proj.GetInstances()[item.ItemIndex].Title == "lead" {
			return item.Tree
		}
	}
	return tree.TreeMark{}
}

// A tab row follows its session's indent (#8909 review nit).
func TestSessionTreeTabRowsFollowTheIndent(t *testing.T) {
	s, by := newSessionTreeSidebar(t, demoTree)
	s.SetSize(40, 24)
	addAgentShellTabs(by["worker-a"])
	s.SetSelectedInstance(indexOf(s, by["worker-a"]))
	out := s.String()
	session, tab := treeLineWith(out, "worker-a"), treeLineWith(out, "1 Agent")
	require.NotEmpty(t, tab, out)
	assert.Greater(t, leadingSpaces(tab), leadingSpaces(session), "the tab row sits under its session:\n%s", out)
}

// j/k walk the drawn tree, not the list order (#8909 Codex): from a folded
// parent the next stop is the next drawn session, never its hidden child,
// and an unfolded tree is walked as drawn.
func TestSessionTreeNavigationFollowsTheDrawnOrder(t *testing.T) {
	s, by := newSessionTreeSidebar(t, [][2]string{{"parent", ""}, {"child", "parent"}, {"other", ""}, {"late", "parent"}})
	s.SetSize(40, 24)
	s.SetSelectedInstance(indexOf(s, by["parent"]))
	for s.GetSelectedInstance() == by["parent"] {
		s.Down()
	}
	assert.Same(t, by["other"], s.GetSelectedInstance(), "the folded child is skipped")
	assert.Equal(t, []string{"parent@0", "other@0"}, sessionRows(s), "and its fold stays shut")

	s.SetSelectedInstance(indexOf(s, by["parent"]))
	require.True(t, s.ToggleTreeFold())
	var walked []string
	for i := 0; i < 20 && len(walked) < 4; i++ {
		if cur := s.GetSelectedInstance(); cur != nil && (len(walked) == 0 || walked[len(walked)-1] != cur.Title) {
			walked = append(walked, cur.Title)
		}
		s.Down()
	}
	assert.Equal(t, []string{"parent", "child", "late", "other"}, walked, "an open tree is walked as drawn")
}

// Down and Up from a session's title row (where z leaves the cursor) follow
// the drawn tree, not the list order (#8909 Codex): the list here is parent,
// other, child — child drawn under parent, so the drawn order is parent,
// child, other once parent is unfolded. Down from a title lands on its own
// first tab; Up lands on the previous drawn session.
func TestSessionTreeTitleRowNavigationFollowsTheDrawnOrder(t *testing.T) {
	for _, unfolded := range []bool{false, true} {
		t.Run(fmt.Sprintf("unfolded=%v", unfolded), func(t *testing.T) {
			s, by := newSessionTreeSidebar(t, [][2]string{{"parent", ""}, {"other", ""}, {"child", "parent"}})
			s.SetSize(40, 40)
			drawn := []string{"parent", "other"}
			if unfolded {
				s.SetSelectedInstance(indexOf(s, by["parent"]))
				require.True(t, s.ToggleTreeFold())
				drawn = []string{"parent", "child", "other"}
			}
			require.Equal(t, drawn, titlesOf(sessionRows(s)))
			for k, title := range drawn {
				s.SetSelectedInstance(indexOf(s, by[title]))
				require.False(t, s.rawSelection().IsTab, "the cursor starts on %s's title row", title)
				s.Down()
				assert.Equal(t, title, s.GetSelectedInstance().Title, "Down from %s's title lands on its own first tab", title)

				s.SetSelectedInstance(indexOf(s, by[title]))
				s.Up()
				want := title
				if k > 0 {
					want = drawn[k-1]
				}
				assert.Equal(t, want, s.GetSelectedInstance().Title, "Up from %s's title", title)
			}
		})
	}
}

// A title row whose session has no stops of its own (an operation in
// flight) moves to the next or previous drawn session, and at the end of the
// drawn list Down goes into the Archived section.
func TestSessionTreeTitleRowWithoutStopsAndIntoArchived(t *testing.T) {
	s, by := newSessionTreeSidebar(t, [][2]string{{"parent", ""}, {"other", ""}, {"child", "parent"}})
	addTestInstance(s, archTestInstance(t, "put-away", session.Archived))
	s.SetSize(40, 40)
	s.SetSelectedInstance(indexOf(s, by["parent"]))
	require.True(t, s.ToggleTreeFold())
	require.Equal(t, []string{"parent", "child", "other"}, titlesOf(sessionRows(s)))

	by["child"].SetInFlightOpForTest(session.OpCreating)
	s.SetSelectedInstance(indexOf(s, by["child"]))
	s.Down()
	assert.Equal(t, "other", s.GetSelectedInstance().Title, "Down from a stopless title goes to the next drawn session")
	s.SetSelectedInstance(indexOf(s, by["child"]))
	s.Up()
	assert.Equal(t, "parent", s.GetSelectedInstance().Title, "Up goes to the previous drawn session")

	by["child"].SetInFlightOpForTest(session.OpNone)
	by["other"].SetInFlightOpForTest(session.OpCreating)
	s.SetSelectedInstance(indexOf(s, by["other"]))
	s.Down()
	sel := s.rawSelection()
	assert.Equal(t, SectionArchived, sel.Kind, "Down from the last drawn title goes into Archived")
}

func titlesOf(rows []string) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strings.SplitN(r, "@", 2)[0]
	}
	return out
}

// "Move under…" offers every live session the store holds — it is one
// project's — whatever identity or path they record: a row written before
// sessions recorded their repository identity keeps only its checkout path,
// and the daemon still accepts it as a parent (#8919).
func TestSessionTreeMoveUnderTargetsIgnoreRecordedPaths(t *testing.T) {
	s := NewSidebar(store.NewProjection())
	repo, checkoutA, checkoutB := t.TempDir(), t.TempDir(), t.TempDir()
	mk := func(title, path, identity string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: path, RepoIdentityPath: identity, Program: "test"})
		require.NoError(t, err)
		addTestInstance(s, inst)
		return inst
	}
	moved := mk("from-a", checkoutA, repo)
	mk("from-b", checkoutB, repo)
	mk("no-identity", checkoutB, "")

	var titles []string
	for _, inst := range s.MoveUnderTargets(moved) {
		titles = append(titles, inst.Title)
	}
	assert.Equal(t, []string{"from-b", "no-identity"}, titles)
}
