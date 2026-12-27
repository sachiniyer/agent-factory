package session

// The read-time tree projections (#8235 PR 3): InstanceData.ParentID is the
// durable fact — the parent's stable id — and `parent` is the title that id
// resolves to on each read, empty when the parent is gone (killed, or its
// row skipped by the read). `report_to` is the durable fact too, but only on
// rows written after it existed — the projection therefore also stamps the
// EFFECTIVE report_to a pre-field record carried: the resolved parent's
// title when the row has a live parent, else "human", which is exactly the
// default create stamps on a new row (#8253 play-test F4).
// These helpers are the one implementation the daemon snapshot, the CLI's
// disk-fallback list, and the create projection share, so no read can drift
// from the others on what a dead parent or an unstored default shows.

// TreeNode is what a tree read needs to know about one row: its title (what
// `parent` shows), its own durable parent link, and whether it is archived —
// an archived row is skipped by `shown_under` (#8899).
type TreeNode struct {
	Title    string
	ParentID string
	Archived bool
}

// TreeIndex maps a stable id to its TreeNode: the row set a read resolves
// `parent` and `shown_under` against.
type TreeIndex map[string]TreeNode

// Lookup is the TreeLookup over a built index.
func (idx TreeIndex) Lookup(id string) (TreeNode, bool) {
	n, ok := idx[id]
	return n, ok
}

// TreeLookup resolves one stable id to its node. FillTreeRow walks through
// it, so a reader that keeps rows in its own structure (the daemon's
// manager) need not build a whole index for one row.
type TreeLookup func(id string) (TreeNode, bool)

// treeWalkLimit bounds the ancestor walk `shown_under` performs, so a
// corrupted row set — a hand-edited file whose parent links already loop —
// cannot hang a read. Same bound as the create's cycle walk.
const treeWalkLimit = 64

// ShownUnder is the stable id of the row a session with this parentID is
// displayed under (#8899): the nearest ancestor that is not archived, ""
// for the top layer. A link the lookup cannot resolve — the parent was
// killed, or the read skipped its row — ends the walk at the top, as does
// a loop or a chain past treeWalkLimit: a broken tree reads flat rather
// than hiding a session under nothing.
func ShownUnder(selfID, parentID string, lookup TreeLookup) string {
	seen := map[string]bool{selfID: true}
	for id, steps := parentID, 0; id != "" && steps < treeWalkLimit; steps++ {
		if seen[id] {
			return ""
		}
		seen[id] = true
		node, ok := lookup(id)
		if !ok {
			return ""
		}
		if !node.Archived {
			return id
		}
		id = node.ParentID
	}
	return ""
}

// FillTreeRow stamps one row's read-time tree projections from lookup:
// Parent, ShownUnder, and the effective ReportTo. A Parent miss keeps the
// row's existing value — "" on every ordinary projection — because callers'
// row sets differ: the daemon's covers materialized and pending rows, so a
// create's own pending row keeps the resolution its dispatch stamped (which
// can name a parent only persisted records know, like an archived row
// refresh skipped), while the disk fallback spans the whole file it read. A
// stored ReportTo always wins — the fill only writes what create never did,
// so a --report-to override is never shadowed — and the row's storage copy
// is untouched: this runs on the read's projection.
func FillTreeRow(row *InstanceData, lookup TreeLookup) {
	if node, ok := lookup(row.ParentID); ok && row.ParentID != "" {
		row.Parent = node.Title
	}
	row.ShownUnder = ShownUnder(row.ID, row.ParentID, lookup)
	if row.ReportTo == "" {
		if row.Parent != "" {
			row.ReportTo = row.Parent
		} else {
			row.ReportTo = "human"
		}
	}
}

// FillTreeFields is FillTreeRow over every row in rows, against idx.
func FillTreeFields(rows []InstanceData, idx TreeIndex) {
	for i := range rows {
		FillTreeRow(&rows[i], idx.Lookup)
	}
}

// ParentTitleIndex builds the index FillTreeFields resolves against: every
// row set the read saw — in-memory, pending, and persisted alike — so a
// parent on any of them names its title and an archived ancestor is walked
// through. Rows with no stable id index nothing: parent_id can only point at
// a session that carries one.
func ParentTitleIndex(rowSets ...[]InstanceData) TreeIndex {
	idx := make(TreeIndex)
	for _, rows := range rowSets {
		for i := range rows {
			if rows[i].ID != "" {
				idx[rows[i].ID] = TreeNode{Title: rows[i].Title, ParentID: rows[i].ParentID, Archived: IsArchivedData(rows[i])}
			}
		}
	}
	return idx
}
