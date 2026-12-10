package session

// The read-time `parent` projection (#8235 PR 3): InstanceData.ParentID is
// the durable fact — the parent's stable id — and `parent` is the title that
// id resolves to on each read, empty when the parent is gone (killed, or its
// row skipped by the read). These helpers are the one implementation the
// daemon snapshot, the CLI's disk-fallback list, and the create projection
// share, so no read can drift from the others on what a dead parent shows.

// FillParentTitles stamps Parent on each row in rows from idToTitle, the
// read's own id→title index. A hit writes the resolved title; a miss keeps
// the row's existing value — "" on every ordinary projection — because the
// callers' indexes span different sets: the daemon snapshot's index covers
// materialized and pending rows, so a create's own pending row keeps the
// resolution its dispatch stamped (which can name a parent only persisted
// records know, like an archived row refresh skipped), while the disk
// fallback's index spans the whole file it read and resolves everything the
// file held.
func FillParentTitles(rows []InstanceData, idToTitle map[string]string) {
	for i := range rows {
		if title, ok := idToTitle[rows[i].ParentID]; ok {
			rows[i].Parent = title
		}
	}
}

// ParentTitleIndex builds the id→title map FillParentTitles resolves against:
// every row set the read saw — in-memory, pending, and persisted alike — so a
// parent on any of them names its title. Rows with no stable id index
// nothing: parent_id can only point at a session that carries one.
func ParentTitleIndex(rowSets ...[]InstanceData) map[string]string {
	idx := make(map[string]string)
	for _, rows := range rowSets {
		for i := range rows {
			if rows[i].ID != "" {
				idx[rows[i].ID] = rows[i].Title
			}
		}
	}
	return idx
}
