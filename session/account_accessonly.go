package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
)

// Access-token-only off-box copies of rotating logins (#8340).
//
// claude and codex rotate their refresh token on every refresh and revoke the
// whole login when a spent one is presented again, so every copy holding the
// refresh token is a refresher that can log every other copy out. An off-box
// scope — a listed host, an opted-in hook sandbox — therefore never receives
// one: every send (sync-in, swap staging, the reconcile's push) carries the
// registry's file with every refresh token removed (credbroker.AccessOnly), and
// the daemon's credential broker is the account's only refresher while any
// off-box scope carries it. What a scope does to its copy is never taken back:
// the reconcile converges the scope to the registry's access-only copy, and
// teardown and handoff write nothing back. Every other agent's sync is
// unchanged.
//
// A file that cannot be reduced refuses the send outright; af never falls back
// to sending a refresh token off-box.

// offBoxRotating reports whether agent's login rotates, so that its off-box
// copies are access-only and nothing comes back from them: credbroker.Rotating
// (claude and codex). It is a variable for one reason. The generic sync path —
// whole-file sends, write-back through the versioned CAS and the content gate,
// the bounded read-back, the no-clobber push — is what gemini and devin take,
// and its long-standing tests drive it with claude-shaped fixtures, whose
// identity rules are the richest; they opt into that path with wholeCopySync.
// Nothing outside tests assigns it.
var offBoxRotating = credbroker.Rotating

// offBoxCredential is what a send puts on the wire for one credential file of
// agent: the file itself for an agent that does not rotate, its access-only
// derivation for one that does. The error names the file and never its bytes.
func offBoxCredential(agent, rel string, data []byte) ([]byte, error) {
	if !offBoxRotating(agent) {
		return data, nil
	}
	out, err := credbroker.AccessOnly(agent, data)
	if err != nil {
		return nil, fmt.Errorf("account credential %s cannot be reduced to an access-token-only copy (%v); af never sends a %s refresh token off-box, so nothing was sent — log the account in again with af accounts login", rel, err, agent)
	}
	return out, nil
}

// rotatingCredentialRel reports whether rel names a rotating agent's credential
// file: the files af never takes back from an off-box scope.
func rotatingCredentialRel(rel string) bool {
	for _, agent := range []string{credbroker.Claude, credbroker.Codex} {
		if file, ok := credbroker.CredentialFile(agent); ok && rel == file && offBoxRotating(agent) {
			return true
		}
	}
	return false
}

// errRotatingWriteBack is commitPulledCredential's refusal for a rotating
// agent's file: the backstop behind the callers' own skip, so no path that
// reaches the commit can bring a scope's copy into the registry.
var errRotatingWriteBack = errors.New("af never takes a rotating login back from an off-box scope; the daemon refreshes it in the registry (#8340)")

// refreshBeforeOffBoxSend brings a rotating account's registry login up to date
// before a send derives the scope's copy from it: a sync-in or swap staging
// whose token expires within the broker's lead time would otherwise hand the
// scope a token that lapses before the daemon's next pass, and a scope holding
// no refresh token cannot renew it itself. The refresh is the broker's own, so
// it serializes with the daemon's loop and with any other send on the same
// account; a login with time left is read once and left alone.
//
// A failed refresh does not block the send: the registry keeps its copy, the
// broker records why (af accounts list), and the scope gets the access token
// there is.
//
// A variable so a test can stand in for the refresh and prove the order — a
// test binary's broker never reaches a real endpoint either way.
var refreshBeforeOffBoxSend = brokerRefreshBeforeSend

func brokerRefreshBeforeSend(acct sessionenv.Account) {
	if acct.Dir == "" || !offBoxRotating(acct.Agent) {
		return
	}
	home, err := config.GetConfigDir()
	if err != nil {
		log.WarningLog.Printf("account %q: not refreshing before the off-box send: cannot resolve the agent-factory home: %v", acct.Name, err)
		return
	}
	credbroker.Shared(home).Tick(context.Background(), credbroker.Account{Agent: acct.Agent, Name: acct.Name, Dir: acct.Dir})
}

// registryWireVersion is the version a send of rel would put on the wire now:
// the digest of the registry's file for an agent that does not rotate, of its
// access-only derivation for one that does. present is false when the registry
// holds no regular file there; err reports a file that could not be read or
// reduced.
func (w *sandboxWorkspace) registryWireVersion(rel string) (version string, present bool, err error) {
	data, err := os.ReadFile(filepath.Join(w.spec.Account.Dir, filepath.FromSlash(rel)))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	wire, err := offBoxCredential(w.spec.Account.Agent, rel, data)
	if err != nil {
		return "", true, err
	}
	return accountVersion(wire), true, nil
}

// pushSyncedAccountOnWake converges a resumed scope of a rotating account to
// the registry's current access-only copy before the operation that woke it
// proceeds (#8340). A paused host takes no reconcile, and its copy carries no
// refresh token, so the access token it slept with may have lapsed; the
// operation that woke it — a prompt, a task, a mail delivery — must not reach
// the agent first. The registry is refreshed first if it is near expiry.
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
	refreshBeforeOffBoxSend(w.spec.Account)
	res, err := w.reconcileAccount(sshShortStepTimeout, nil)
	switch {
	case err != nil:
		log.WarningLog.Printf("session %q: resumed, but converging synced account %q failed: %v — the reconcile loop retries", i.Title, w.spec.Account.Name, err)
	case res.PushErr != nil || len(res.PushSkipped) > 0:
		log.WarningLog.Printf("session %q: resumed, but synced account %q did not fully converge: push-skipped %v, push error %v — the reconcile loop retries", i.Title, w.spec.Account.Name, res.PushSkipped, res.PushErr)
	case len(res.Pushed) > 0:
		log.InfoLog.Printf("session %q: resumed; pushed the current access-only copy of %q (%v) before delivery", i.Title, w.spec.Account.Name, res.Pushed)
	}
}
