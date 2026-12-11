package daemon

// account_broker.go runs the credential broker (#8340): the daemon is the single
// refresher for every claude or codex account that backs a live off-box synced
// scope. Each off-box copy of a rotating login is another refresher holding the
// same refresh token, and two of them spending it is what revokes the login, so
// the daemon refreshes ahead of expiry — under the agent's own lock — and the
// reconcile pushes the new token to every scope on the account.
//
// The set is recomputed every tick from the live sessions. An account whose
// last off-box scope goes away simply drops out of it, with no final refresh:
// from then on its local sessions own their refresh again, exactly as before
// the broker existed. Local-only accounts are never brokered.

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// accountBrokerInterval is how often the broker looks at each brokered account.
// A look with nothing due reads one file; the refresh itself fires credbroker.Lead
// (30 minutes) before expiry, so a minute's cadence is far inside the margin.
var accountBrokerInterval = 60 * time.Second

// accountBrokersActive holds the account directories whose broker pass is still
// running, so a slow token endpoint never stacks a second pass behind the first.
var accountBrokersActive sync.Map

func startAccountBrokerLoop(m *Manager, stopCh <-chan struct{}, wg *sync.WaitGroup) {
	home, err := config.GetConfigDir()
	if err != nil {
		log.WarningLog.Printf("credential broker disabled: cannot resolve the agent-factory home: %v", err)
		return
	}
	broker := credbroker.Shared(home)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(accountBrokerInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				m.brokerSyncedAccounts(broker)
			}
		}
	}()
}

// brokerRow is one live off-box session row and its key, for the verdict.
type brokerRow struct {
	key  string
	inst *session.Instance
}

// brokerPass is one tick's view of the broker's set: every rotating account
// carried by a live off-box synced scope, paused scopes included, once each;
// the rows that carry each; and the off-box rows that carry none, whose
// verdict is cleared. A row whose provisioner was busy this tick is in
// neither, so its verdict stands until a tick can look.
type brokerPass struct {
	accounts []credbroker.Account
	rows     map[string][]brokerRow
	none     []brokerRow
}

func (m *Manager) brokerPassNow() brokerPass {
	m.mu.Lock()
	var remote []brokerRow
	for key, inst := range m.instances {
		if inst.Capabilities().Workspace == session.WorkspaceRemote {
			remote = append(remote, brokerRow{key: key, inst: inst})
		}
	}
	m.mu.Unlock()
	pass := brokerPass{rows: map[string][]brokerRow{}}
	byDir := map[string]credbroker.Account{}
	for _, row := range remote {
		acct, ok, busy := row.inst.BrokeredAccountProbe()
		switch {
		case ok:
			byDir[acct.Dir] = acct
			pass.rows[acct.Dir] = append(pass.rows[acct.Dir], row)
		case !busy:
			pass.none = append(pass.none, row)
		}
	}
	for _, acct := range byDir {
		pass.accounts = append(pass.accounts, acct)
	}
	sort.Slice(pass.accounts, func(i, j int) bool { return pass.accounts[i].Dir < pass.accounts[j].Dir })
	return pass
}

// brokerVerdictNote is what a row shows for a broker status: the summary when
// it needs attention, else nothing.
func brokerVerdictNote(st credbroker.Status) string {
	if st.State == "" || st.State == credbroker.StateOK {
		return ""
	}
	return st.Summary()
}

// noteBrokerVerdict puts the broker's verdict on each row that carries the
// account and publishes the rows it changed. Never persisted: the field is
// projection-only, re-derived every tick. A row that left the manager since
// the pass looked is not published — session.updated replaces a client's
// projection, and a stale one would bring a killed row back.
func (m *Manager) noteBrokerVerdict(rows []brokerRow, note string) {
	for _, row := range rows {
		if !row.inst.ReconcileAccountRefresh(note) {
			continue
		}
		m.mu.Lock()
		tracked := m.instances[row.key] == row.inst
		m.mu.Unlock()
		if tracked {
			repoID, _ := splitDaemonInstanceKey(row.key)
			m.publishSessionSnapshot(repoID, row.inst)
		}
	}
}

// brokerSyncedAccounts runs one broker pass per brokered account, each on its
// own admitted background writer: a refresh commits durable state (the
// account's credential file), so shutdown joins it rather than abandon a
// refresh whose new token the provider has already issued. A pass never starts
// after shutdown fired, and one in flight is never cancelled mid-request — a
// cancelled exchange the provider completed would strand the new refresh token
// with the old one already spent. The exchange is bounded by the agent's own
// timeout (15s claude, 45s codex). Each pass leaves its verdict on the rows
// that carry the account, so a failing refresh shows on the session before its
// access token runs out.
func (m *Manager) brokerSyncedAccounts(b *credbroker.Broker) {
	pass := m.brokerPassNow()
	m.noteBrokerVerdict(pass.none, "")
	for _, acct := range pass.accounts {
		if _, busy := accountBrokersActive.LoadOrStore(acct.Dir, struct{}{}); busy {
			continue
		}
		acct, rows := acct, pass.rows[acct.Dir]
		launched := m.launchBackgroundMutation(func(stop <-chan struct{}) {
			defer accountBrokersActive.Delete(acct.Dir)
			select {
			case <-stop:
				return
			default:
			}
			res := b.Tick(context.Background(), acct)
			m.noteBrokerVerdict(rows, brokerVerdictNote(res.Status))
			if res.Outcome != credbroker.OutcomeRefreshed {
				return
			}
			log.InfoLog.Printf("credential broker refreshed account %s/%s (access token now expires %s); pushing it to the account's off-box scopes",
				acct.Agent, acct.Name, res.Status.AccessExpiresAt.UTC().Format(time.RFC3339))
			m.reconcileSyncedAccountsWhere(func(inst *session.Instance) bool {
				got, ok := inst.BrokeredAccount()
				return ok && got.Dir == acct.Dir
			})
		})
		if !launched {
			accountBrokersActive.Delete(acct.Dir)
		}
	}
}
