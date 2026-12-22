package session

// tabRuntimeState is Instance's tab-lifecycle bookkeeping, split out of
// instance.go only for the file-length lint: it stays embedded, so every
// field promotes and `i.field` reads/writes are unchanged. All fields are
// guarded by i.mu exactly as their comments state — the embedding changes
// access syntax for nothing and adds no locking of its own.
type tabRuntimeState struct {
	// pendingTabCleanup holds the tmux cleanup handles of tabs already durably
	// removed from Tabs whose teardown was never confirmed (#2669). Guarded by
	// i.mu like Tabs, because a close stages both under one acquisition and a
	// spawn must reserve against both in the same critical section. It is
	// deliberately NOT part of the roster: nothing renders or respawns from it.
	pendingTabCleanup []TabCleanupData

	// pendingRemoteClose is pendingTabCleanup for off-box tabs: closes the
	// sandbox never confirmed (#5957). Persisted with the session; retried by
	// ReconcileOffBoxTabs. Guarded by i.mu.
	pendingRemoteClose []RemoteTabCleanupData
	// tabCreateIntents holds the minted ids of remote creates whose outcome was
	// uncertain, keyed by request shape, so a retry reuses the id (#5958).
	// Guarded by i.mu; in memory — a restart before the retry loses the mapping,
	// and the sandbox's own roster then still holds the tab it started.
	tabCreateIntents map[string]*tabCreateIntent
	// tabTeardown serializes teardown attempts per tab id (lockTeardown).
	tabTeardown map[string]*teardownGate

	// tabSpawnClaims reserves the FULL tmux session names of sibling spawns
	// still in flight — derived under i.mu, released once the append resolves
	// (#5571 W4.3). uniqueTabTmuxNameReserving consults it alongside the roster
	// and pendingTabCleanup so two concurrent creates never derive the same
	// name: without it a loser's new-session collides inside tmux on the
	// winner's name and Start's failed-spawn cleanup kill-sessions that name —
	// the winner's live session. Guarded by i.mu; lazily allocated since an
	// instance that never spawns a sibling never needs it.
	tabSpawnClaims map[string]bool

	// tabTeardownReservations distinguishes the fallback teardown's name
	// reservation (closeTabByID's !exists branch) from a spawn claim in
	// tabSpawnClaims. Both maps carry the same name while a fallback kill is in
	// progress: tabSpawnClaims blocks spawns (uniqueTabTmuxNameReserving
	// consults it), and tabTeardownReservations lets a concurrent retry detect
	// that a teardown — not a replacement tab — owns the name, so it returns a
	// retryable error instead of ErrTabGone and the daemon keeps the durable
	// record until the first kill's result is known. Guarded by i.mu; lazily
	// allocated; set and released in lockstep with tabSpawnClaims.
	tabTeardownReservations map[string]bool

	// tabDisplayClaims is tabSpawnClaims for the roster DISPLAY name: names
	// derived by in-flight creates but not yet on i.Tabs. Guarded by i.mu.
	tabDisplayClaims map[string]bool

	// tabCreateInFlight reserves the stable ids of supplied-id creates still
	// in flight — claimed under i.mu at the early check, released when the
	// owning create returns (#5571 W4.3). The roster dedupes same-id creates
	// only AFTER they spawn, which cannot undo a duplicate command's side
	// effects — a replayed `deploy.sh` that ran twice already deployed twice.
	// The claim serializes same-id creates instead: a second request joins on
	// the owner's done channel and resolves through the roster recheck, so a
	// matching retry adopts without spawning and a mismatched one refuses
	// before spawning. Guarded by i.mu; lazily allocated.
	tabCreateInFlight map[string]*tabCreateClaim
}
