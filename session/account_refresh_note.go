package session

// The credential broker's verdict on a session's synced account: ONE field on
// the Instance, projected onto InstanceData and rendered on every surface that
// shows the session's warnings (#8340) — the transport setupHookFailed and
// callbackUnavailable travel. Unlike them it is projection-only: the daemon's
// broker loop re-derives it every minute and storage never holds it.
//
// An off-box scope of a claude or codex account holds no refresh token, so it
// lives on the daemon's refreshes of the account in the registry. When those
// stop working the session's access token runs out within the hour, and the
// row must say so before the agent does: "af account refresh failed: …",
// "af account login required: … log in again with af accounts login …".

// AccountRefreshPrefix is the exact prefix every surface renders before the
// verdict — the cross-surface contract, grep-able everywhere. The verdict
// itself starts with its label ("refresh failed: …"), so the rendered line
// reads "af account refresh failed: …".
const AccountRefreshPrefix = "af account "

// AccountRefresh returns the broker's verdict on this session's synced account,
// or "" when it refreshes cleanly (or the session has none the broker
// refreshes). Surfaces render it prefixed by AccountRefreshPrefix.
func (i *Instance) AccountRefresh() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.accountRefresh
}

// ReconcileAccountRefresh installs note whatever account the row carries: a
// client mirrors the daemon's projection onto an already-open row with it, and
// the daemon clears a row that carries no brokered account. Reports whether it
// changed.
func (i *Instance) ReconcileAccountRefresh(note string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.setAccountRefreshLocked(note)
}

// NoteAccountRefresh installs the broker's verdict on the account name of
// agent, but only while that is still the account this row records. A refresh
// can wait on a token endpoint for most of a minute, and an account handoff
// can commit meanwhile: the verdict is then about a login the session has left,
// and would send the operator to log in to the wrong account. The identity is
// read under the lock a handoff writes it under, and every write that moves an
// off-box row off its account clears the note with it, so neither order leaves
// the old account's verdict on the row. Reports whether the note changed.
func (i *Instance) NoteAccountRefresh(agent, name, note string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.Account != name || i.accountNamespaceLocked() != agent {
		return false
	}
	return i.setAccountRefreshLocked(note)
}

// setAccountRefreshLocked is the one writer. Caller holds i.mu.
func (i *Instance) setAccountRefreshLocked(note string) bool {
	if i.accountRefresh == note {
		return false
	}
	i.accountRefresh = note
	return true
}
