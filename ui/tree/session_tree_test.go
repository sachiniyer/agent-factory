package tree

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shape renders drawn rows as "id@depth[+below][!][open]" for compact asserts.
func shape(nodes []Node, rows []SessionRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		s := fmt.Sprintf("%s@%d", nodes[r.Index].ID, r.Depth)
		if r.Below > 0 {
			s += fmt.Sprintf("+%d", r.Below)
		}
		if r.BelowNeedsYou {
			s += "!"
		}
		if r.Open {
			s += "o"
		}
		out[i] = s
	}
	return out
}

func openSet(ids ...string) func(string) bool {
	set := map[string]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return func(id string) bool { return set[id] }
}

// A list without any parent draws exactly as before: same rows, same order,
// all at the top layer.
func TestLayoutFlatListIsUnchanged(t *testing.T) {
	nodes := []Node{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	assert.Equal(t, []string{"a@0", "b@0", "c@0"}, shape(nodes, Layout(nodes, openSet())))
}

// Children nest under the row shown_under names, siblings keep list order, and
// a parent starts folded with a count of everything below it.
func TestLayoutNestsAndFoldsByDefault(t *testing.T) {
	nodes := []Node{
		{ID: "c2", ShownUnder: "p"},
		{ID: "p"},
		{ID: "c1", ShownUnder: "p"},
		{ID: "g", ShownUnder: "c1"},
		{ID: "x"},
	}
	assert.Equal(t, []string{"p@0+3", "x@0"}, shape(nodes, Layout(nodes, openSet())), "folded by default")
	assert.Equal(t, []string{"p@0+3o", "c2@1", "c1@1+1", "x@0"}, shape(nodes, Layout(nodes, openSet("p"))))
	assert.Equal(t, []string{"p@0+3o", "c2@1", "c1@1+1o", "g@2", "x@0"}, shape(nodes, Layout(nodes, openSet("p", "c1"))))
}

// A folded row says when a session anywhere below it needs the person.
func TestLayoutRollsUpNeedsYouAtDepth(t *testing.T) {
	nodes := []Node{{ID: "p"}, {ID: "c", ShownUnder: "p"}, {ID: "g", ShownUnder: "c", NeedsYou: true}, {ID: "q"}}
	assert.Equal(t, []string{"p@0+2!", "q@0"}, shape(nodes, Layout(nodes, openSet())))
	assert.Equal(t, []string{"p@0+2!o", "c@1+1!", "q@0"}, shape(nodes, Layout(nodes, openSet("p"))))
}

// A shown_under naming no row in the list, the row itself, or a loop puts the
// row at the top layer, so every row is drawn exactly once.
func TestLayoutMissingParentSelfAndLoopGoToTop(t *testing.T) {
	nodes := []Node{
		{ID: "orphan", ShownUnder: "gone"},
		{ID: "self", ShownUnder: "self"},
		{ID: "l1", ShownUnder: "l2"},
		{ID: "l2", ShownUnder: "l1"},
		{ID: "hang", ShownUnder: "l1"},
	}
	all := shape(nodes, Layout(nodes, func(string) bool { return true }))
	assert.Equal(t, []string{"orphan@0", "self@0", "l1@0+1o", "hang@1", "l2@0"}, all)
}

func TestAncestorsAndMoveTargets(t *testing.T) {
	nodes := []Node{{ID: "p"}, {ID: "c", ShownUnder: "p"}, {ID: "g", ShownUnder: "c"}, {ID: "q"}}
	assert.Equal(t, []string{"c", "p"}, Ancestors(Parents(nodes), "g"))
	assert.Empty(t, Ancestors(Parents(nodes), "q"))
	// Moving c: not itself, not g below it; p and q are fine.
	assert.Equal(t, []int{0, 3}, MoveTargets(nodes, "c"))
	assert.Equal(t, []int{3}, MoveTargets(nodes, "p"))
}

// The zero mark renders no affix and no indent; a folded mark shows its count
// and, when needed, the held-still needs-you mark.
func TestTreeMarkAffix(t *testing.T) {
	assert.Empty(t, TreeMark{}.foldedAffix())
	assert.Equal(t, 0, TreeMark{}.foldedWidth())
	assert.Empty(t, TreeMark{Below: 3, Open: true}.foldedAffix())
	assert.Contains(t, TreeMark{Below: 3}.foldedAffix(), "+3")
	assert.Equal(t, 3, TreeMark{Below: 3}.foldedWidth())
	assert.Contains(t, TreeMark{Below: 12, BelowNeedsYou: true}.foldedAffix(), "!")
	assert.Equal(t, 6, TreeMark{Below: 12, BelowNeedsYou: true}.foldedWidth())
	assert.Equal(t, "", treeIndent(0, 40))
	assert.Equal(t, "    ", treeIndent(2, 40))
}

// The indent stops at maxTreeIndentSteps, and at fewer steps on a narrow
// sidebar, so a deep row keeps its title; ArrowCell puts the click zone on
// the arrow the row actually draws (#8909 review).
func TestIndentIsCappedAndArrowCellAgrees(t *testing.T) {
	assert.Equal(t, 3, indentSteps(3, 60))
	assert.Equal(t, 4, indentSteps(13, 60), "deep rows draw at the cap")
	assert.Equal(t, 4, indentSteps(13, 28))
	assert.Equal(t, 2, indentSteps(13, 24), "a narrow sidebar indents less")
	assert.Equal(t, 0, indentSteps(13, 18))
	for _, w := range []int{60, 28, 24, 18} {
		r := NewInstanceRenderer()
		r.SetWidth(w)
		x, _, ok := ArrowCell(w, false, 13)
		require.True(t, ok)
		assert.Equal(t, 2+treeIndentStep*indentSteps(13, w), x, "width %d", w)
	}
}
