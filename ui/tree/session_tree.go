package tree

// The session list as a tree (#8899): a session an agent created sits under
// its creator. The daemon computes shown_under on read — the nearest ancestor
// that is not archived — so this only nests the rows it is given, by the same
// rules as the web's session_tree.ts. Pure, so the rules are unit-tested
// without a sidebar.

// Node is one live session as the tree sees it, in the list's order.
type Node struct {
	ID         string
	ShownUnder string
	// NeedsYou is the row's own attention mark (AttentionShown).
	NeedsYou bool
}

// SessionRow is one drawn session row.
type SessionRow struct {
	// Index is the node's position in the input.
	Index int
	// Depth is 0 at the top layer.
	Depth int
	// Below counts the sessions under this row at any depth, folded or not.
	Below int
	// Open reports whether the rows below are drawn; false with nothing below.
	Open bool
	// BelowNeedsYou reports whether a session under this row needs the person.
	BelowNeedsYou bool
}

// Parents maps each node's id to its parent's id among nodes, "" for the top
// layer. A node nests under the node its ShownUnder names; a name that is not
// among nodes, itself, or a loop puts it at the top layer, so every node is
// drawn exactly once.
func Parents(nodes []Node) map[string]string {
	present := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.ID != "" {
			present[n.ID] = true
		}
	}
	named := make(map[string]string, len(nodes))
	for _, n := range nodes {
		if n.ID == "" {
			continue
		}
		up := ""
		if present[n.ShownUnder] && n.ShownUnder != n.ID {
			up = n.ShownUnder
		}
		named[n.ID] = up
	}
	// A node whose chain comes back to itself is in a loop: the whole loop
	// goes to the top layer, and nodes hanging off it stay under their parents.
	parents := make(map[string]string, len(named))
	for id, up := range named {
		parents[id] = up
	}
	for id := range named {
		at := named[id]
		for steps := 0; at != "" && steps <= len(named); steps++ {
			if at == id {
				parents[id] = ""
				break
			}
			at = named[at]
		}
	}
	return parents
}

// Ancestors lists the ids above id, nearest first.
func Ancestors(parents map[string]string, id string) []string {
	var out []string
	seen := map[string]bool{}
	for at := parents[id]; at != "" && !seen[at]; at = parents[at] {
		seen[at] = true
		out = append(out, at)
	}
	return out
}

// Layout returns the rows to draw, in order: nodes nested by Parents,
// siblings in input order, rows under a folded row left out. open reports
// whether a row with something below it is unfolded.
func Layout(nodes []Node, open func(id string) bool) []SessionRow {
	parents := Parents(nodes)
	children := make(map[string][]int, len(nodes))
	var top []int
	for i, n := range nodes {
		if up := parents[n.ID]; n.ID != "" && up != "" {
			children[up] = append(children[up], i)
		} else {
			top = append(top, i)
		}
	}
	var rows []SessionRow
	var walk func(i, depth int, drawn bool) (int, bool)
	walk = func(i, depth int, drawn bool) (int, bool) {
		n := nodes[i]
		var kids []int
		if n.ID != "" {
			kids = children[n.ID]
		}
		at := -1
		if drawn {
			rows = append(rows, SessionRow{Index: i, Depth: depth, Open: len(kids) > 0 && open(n.ID)})
			at = len(rows) - 1
		}
		isOpen := drawn && len(kids) > 0 && open(n.ID)
		below, needs := 0, false
		for _, k := range kids {
			b, kn := walk(k, depth+1, isOpen)
			below += 1 + b
			needs = needs || kn || nodes[k].NeedsYou
		}
		if at >= 0 {
			rows[at].Below, rows[at].BelowNeedsYou = below, needs
		}
		return below, needs
	}
	for _, i := range top {
		walk(i, 0, true)
	}
	return rows
}

// MoveTargets lists the nodes "Move under…" offers for id: every node other
// than id itself and the nodes below it. The daemon refuses a loop anyway;
// this keeps the choices honest.
func MoveTargets(nodes []Node, id string) []int {
	parents := Parents(nodes)
	var out []int
	for i, n := range nodes {
		if n.ID == "" || n.ID == id {
			continue
		}
		under := false
		for _, a := range Ancestors(parents, n.ID) {
			if a == id {
				under = true
				break
			}
		}
		if !under {
			out = append(out, i)
		}
	}
	return out
}
