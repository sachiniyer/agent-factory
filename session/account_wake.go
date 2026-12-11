package session

import (
	"github.com/sachiniyer/agent-factory/log"
)

// pushSyncedAccountOnWake converges a resumed scope of a rotating account
// (claude, codex) to the registry's current copy before the operation that
// woke it proceeds (#8340). A paused host takes no reconcile, but the daemon's
// credential broker keeps refreshing the account while it sleeps — a paused
// scope still counts — so the access token it slept with may have lapsed, and
// its copy holds no refresh token to renew it (offBoxCredential). The
// operation that woke it (a prompt, a task, a mail delivery) must not reach the
// agent before the current copy does.
//
// A failed push is logged and does not fail the resume: the host is awake,
// and the reconcile loop retries on its next tick.
func (i *Instance) pushSyncedAccountOnWake() {
	p := i.sandboxProvisioner()
	if p == nil {
		return
	}
	p.reapMu.Lock()
	defer p.reapMu.Unlock()
	if p.reaped || i.InFlightOffBoxSwap() != nil {
		return
	}
	w := p.account
	if w == nil || w.spec.Account.Dir == "" || !offBoxRotating(w.spec.Account.Agent) {
		return
	}
	// The scope holds an access-only copy and cannot renew it: a login near
	// expiry is refreshed first, then pushed.
	refreshBeforeOffBoxSend(w.spec.Account)
	res, err := w.reconcileAccount(sshShortStepTimeout, nil)
	switch {
	case err != nil:
		log.WarningLog.Printf("session %q: resumed, but converging synced account %q failed: %v — the reconcile loop retries", i.Title, w.spec.Account.Name, err)
	case res.PushErr != nil || len(res.PushSkipped) > 0:
		log.WarningLog.Printf("session %q: resumed, but synced account %q did not fully converge: push-skipped %v, push error %v — the reconcile loop retries", i.Title, w.spec.Account.Name, res.PushSkipped, res.PushErr)
	case len(res.Pushed) > 0 || res.Written > 0:
		log.InfoLog.Printf("session %q: resumed; synced account %q converged before delivery (wrote back %d, pushed %v)", i.Title, w.spec.Account.Name, res.Written, res.Pushed)
	}
}
