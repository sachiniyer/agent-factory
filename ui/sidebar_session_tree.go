package ui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// The session list as a tree (#8899): each live row nests under the session
// its shown_under names, folded by default. The fold state lives for this run
// of the TUI only. A list without any parent draws exactly as before.

// treeNodes is the live rows as the tree sees them, in list order.
func treeNodes(instances []*session.Instance, live []int) []tree.Node {
	nodes := make([]tree.Node, len(live))
	for k, idx := range live {
		inst := instances[idx]
		nodes[k] = tree.Node{ID: inst.ID, ShownUnder: inst.ShownUnder(), NeedsYou: tree.AttentionShown(inst)}
	}
	return nodes
}

// openTreeAncestors unfolds the rows above target, so its row is drawn.
func (s *Sidebar) openTreeAncestors(target *session.Instance) {
	if target == nil || target.ID == "" {
		return
	}
	instances := s.proj.GetInstances()
	live, _ := partitionByArchived(instances)
	for _, id := range tree.Ancestors(tree.Parents(treeNodes(instances, live)), target.ID) {
		if !s.treeOpen[id] {
			if s.treeOpen == nil {
				s.treeOpen = make(map[string]bool)
			}
			s.treeOpen[id] = true
			s.treeVer++
		}
	}
}

// sessionTreeRows lays out the live rows. The selected session's ancestors
// are unfolded first, so the selection — a search pick, a deep link, a row the
// cursor reached — is always drawn; while the status filter hides a state,
// every row is unfolded so no match hides in a fold.
func (s *Sidebar) sessionTreeRows(instances []*session.Instance, live []int) []tree.SessionRow {
	s.openTreeAncestors(s.proj.GetSelectedInstance())
	nodes := treeNodes(instances, live)
	revealAll := s.filter.active()
	return tree.Layout(nodes, func(id string) bool { return revealAll || s.treeOpen[id] })
}

// treeSig is the session tree's part of structureSig: every row's
// shown_under and needs-you mark (both mutated in place by the snapshot
// reconcile) and the fold state.
func (s *Sidebar) treeSig() string {
	var b strings.Builder
	for _, inst := range s.proj.GetInstances() {
		if inst == nil {
			continue
		}
		// A row under a parent carries its needs-you mark too: a folded
		// parent shows it, and it changes in place without a version bump, so
		// without it a rebuild would wait for an unrelated change while the
		// cursor rests off a session row.
		if up := inst.ShownUnder(); up != "" {
			fmt.Fprintf(&b, "%s>%s:%t,", inst.ID, up, tree.AttentionShown(inst))
		}
	}
	fmt.Fprintf(&b, "|%d", s.treeVer)
	return b.String()
}

// ToggleTreeFold folds or unfolds the selected session's tree row (z). A row
// with no sessions below it has nothing to fold, and reports false.
func (s *Sidebar) ToggleTreeFold() bool {
	s.syncFromStore()
	sel := s.rawSelection()
	instances := s.proj.GetInstances()
	if sel.Kind != SectionInstances || sel.IsHeader || sel.Tree.Below == 0 ||
		sel.ItemIndex < 0 || sel.ItemIndex >= len(instances) || instances[sel.ItemIndex].ID == "" {
		return false
	}
	id := instances[sel.ItemIndex].ID
	if s.treeOpen == nil {
		s.treeOpen = make(map[string]bool)
	}
	if s.treeOpen[id] {
		delete(s.treeOpen, id)
	} else {
		s.treeOpen[id] = true
	}
	s.treeVer++
	s.rebuildVisibleItems()
	s.moveCursorToInstanceRow(sel.ItemIndex)
	s.afterCursorMove()
	return true
}

// MoveUnderTargets is what "Move under…" offers for moved: the live
// sessions of its project other than itself and the sessions below it, in
// list order. The project is the repository identity the sessions record,
// so sessions created from different linked checkouts of one repository are
// offered to each other.
func (s *Sidebar) MoveUnderTargets(moved *session.Instance) []*session.Instance {
	if moved == nil || moved.ID == "" {
		return nil
	}
	instances := s.proj.GetInstances()
	live, _ := partitionByArchived(instances)
	project := sessionProjectKey(moved)
	var same []int
	for _, idx := range live {
		if sessionProjectKey(instances[idx]) == project {
			same = append(same, idx)
		}
	}
	var targets []*session.Instance
	for _, k := range tree.MoveTargets(treeNodes(instances, same), moved.ID) {
		targets = append(targets, instances[same[k]])
	}
	return targets
}

// sessionProjectKey is the project a session belongs to: its repository
// identity root (the same for every linked checkout of one repository), or
// its path when no identity was recorded.
func sessionProjectKey(inst *session.Instance) string {
	if id := inst.GetRepoIdentityPath(); id != "" {
		return id
	}
	return inst.Path
}

// drawnSessionRanks is each drawn live session row's place in the session
// tree's drawn order, by projection index (#8899). The tab stops are in that
// order, so a title row finds its neighbours by rank, never by projection
// index: the two orders differ once a child is drawn under its parent.
func (s *Sidebar) drawnSessionRanks() map[int]int {
	instances := s.proj.GetInstances()
	live, _, _ := s.shownPartition()
	ranks := make(map[int]int, len(live))
	for k, d := range s.sessionTreeRows(instances, live) {
		ranks[live[d.Index]] = k
	}
	return ranks
}

// firstNavStopAtOrAfterRank is the first stop from the session drawn at rank
// on: its own first tab, else the next drawn session's, else the first
// archived row (the archived stops follow every live one).
func firstNavStopAtOrAfterRank(stops []sidebarNavStop, ranks map[int]int, rank int) int {
	for i, stop := range stops {
		if !stop.isTab || ranks[stop.tab.itemIndex] >= rank {
			return i
		}
	}
	return -1
}

// lastTabStopBeforeRank is the last tab stop of the sessions drawn above rank.
func lastTabStopBeforeRank(stops []sidebarNavStop, ranks map[int]int, rank int) int {
	last := -1
	for i, stop := range stops {
		if !stop.isTab {
			break
		}
		if ranks[stop.tab.itemIndex] < rank {
			last = i
		}
	}
	return last
}

// treeOpenIDs lists the unfolded rows, for tests.
func (s *Sidebar) treeOpenIDs() []string {
	var out []string
	for id := range s.treeOpen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
