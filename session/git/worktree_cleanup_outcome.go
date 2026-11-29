package git

// noteCleanupOutcome records the verdict of one bounded cleanup run on the
// worktree. Kill's best-effort contract flattens a settled run that still
// reported errors into a logged line — indistinguishable at that boundary from
// a run that removed everything — so the create path that must prove a failed
// attempt left no worktree, registration or branch debris (#7969) asks here
// instead. Clear means CleanupSettled AND a nil error: every command in the run
// answered and none recorded a failure or a deliberate leave.
func (g *GitWorktree) noteCleanupOutcome(state CleanupState, err error) {
	g.lastCleanupProvedClear.Store(state == CleanupSettled && err == nil)
}

// CleanupProvedClear reports whether the most recent bounded cleanup of this
// worktree removed it without residue: every bounded command answered (the run
// settled) and nothing recorded a failure or a deliberate leave. It answers
// false before any cleanup has run and after any run that could not fully
// answer — the conservative default a retry gate needs.
func (g *GitWorktree) CleanupProvedClear() bool {
	return g.lastCleanupProvedClear.Load()
}
