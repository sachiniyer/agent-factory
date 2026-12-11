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

// ReconcileAccountRefresh installs the broker's verdict: the daemon's broker
// loop sets it on each row it refreshes for, and a client mirrors the daemon's
// projection onto an already-open row with it. Reports whether it changed.
func (i *Instance) ReconcileAccountRefresh(note string) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.accountRefresh == note {
		return false
	}
	i.accountRefresh = note
	return true
}
