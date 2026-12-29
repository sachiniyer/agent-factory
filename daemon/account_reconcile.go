package daemon

// account_reconcile.go is the periodic middle of W7.3's refresh loop. The
// merged mechanism writes a refreshed credential back only when its session
// tears down or swaps accounts; every other live session on the account keeps
// the copy it synced in, so one rotation still logged the rest out (#3103).
// The loop reconciles every live remote session's synced scope on a ticker —
// pull a refresh to the registry, push a registry-newer file into the scope —
// so a refresh propagates on the order of a tick rather than a session
// lifetime. Each session's pass runs under its provisioner's reapMu, so a
// slow host delays only its own reconcile and never a teardown or a swap.

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// accountReconcileInterval is the refresh-propagation cadence: how long a
// committed refresh can take to reach the account's other live sessions in the
// steady state (plus the losing session's own tick). AF_ACCOUNT_RECONCILE_INTERVAL
// overrides it — a duration like "15s" — for tests that cannot wait a minute;
// anything else warns and falls back.
var accountReconcileInterval = 90 * time.Second

const accountReconcileIntervalEnv = "AF_ACCOUNT_RECONCILE_INTERVAL"

// remoteReconcileConcurrency bounds the per-tick ssh fan-out; remoteSweepWait
// bounds how long one tick waits on its in-flight reconciles — an outlier keeps
// running and lands its own result, the tick just stops being held hostage.
var (
	remoteReconcileConcurrency = 8
	remoteReconcileSweepWait   = 15 * time.Second
)

// remoteReconcilesActive holds the instances whose account reconcile is still
// running. A later tick skips them instead of stacking a second pass behind a
// wedged host's.
var remoteReconcilesActive sync.Map

// startAccountReconcileLoop runs the reconcile on its own ticker, off the 1 Hz
// poll goroutine for the same reason as the other scans: each pass is a remote
// round-trip that must never suspend RefreshStatuses.
func startAccountReconcileLoop(m *Manager, stopCh <-chan struct{}, wg *sync.WaitGroup) {
	interval := accountReconcileInterval
	if raw := strings.TrimSpace(os.Getenv(accountReconcileIntervalEnv)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= time.Second {
			interval = d
		} else {
			log.WarningLog.Printf("ignoring %s=%q: want a duration of at least 1s", accountReconcileIntervalEnv, raw)
		}
	}
	wg.Add(1)
	routineDone := m.lifecycle.routines().begin("the account reconcile loop")
	go func() {
		defer wg.Done()
		defer routineDone()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				m.reconcileSyncedAccounts()
			}
		}
	}()
}

// reconcileSyncedAccounts reconciles every live session's synced account scope
// on a bounded fan-out — the same shape as the remote status probes, with its
// own active-set so a reconcile in flight neither stacks nor blocks a probe.
// Sessions without a synced account return instantly inside the pass.
func (m *Manager) reconcileSyncedAccounts() {
	m.reconcileSyncedAccountsWhere(nil)
}

// reconcileSyncedAccountsWhere is reconcileSyncedAccounts over the live remote
// sessions keep admits (all of them when keep is nil): the credential broker
// runs it for one account right after a refresh, so the new token reaches that
// account's off-box scopes in seconds rather than on the next tick (#8340).
func (m *Manager) reconcileSyncedAccountsWhere(keep func(*session.Instance) bool) {
	m.mu.Lock()
	var remote []*session.Instance
	for _, inst := range m.instances {
		if inst.Capabilities().Workspace == session.WorkspaceRemote {
			remote = append(remote, inst)
		}
	}
	m.mu.Unlock()
	if keep != nil {
		kept := remote[:0]
		for _, inst := range remote {
			if keep(inst) {
				kept = append(kept, inst)
			}
		}
		remote = kept
	}
	if len(remote) == 0 {
		return
	}
	sem := make(chan struct{}, max(remoteReconcileConcurrency, 1))
	var wg sync.WaitGroup
	timer := time.NewTimer(remoteReconcileSweepWait)
	defer timer.Stop()
dispatch:
	for _, inst := range remote {
		select {
		case sem <- struct{}{}:
		case <-timer.C:
			timer.Reset(0)
			break dispatch
		}
		if _, busy := remoteReconcilesActive.LoadOrStore(inst, struct{}{}); busy {
			<-sem
			continue
		}
		stop, ok := m.beginBackgroundMutation()
		if !ok {
			remoteReconcilesActive.Delete(inst)
			<-sem
			continue
		}
		wg.Add(1)
		go func(inst *session.Instance) {
			defer m.backgroundMutationWG.Done()
			defer wg.Done()
			defer remoteReconcilesActive.Delete(inst)
			defer func() { <-sem }()
			_ = inst.ReconcileSyncedAccount(stop)
		}(inst)
	}
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-timer.C:
	}
}
