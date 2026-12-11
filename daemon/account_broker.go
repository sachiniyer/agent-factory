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

// brokeredAccounts is the broker's account set: every rotating account carried
// by a live off-box synced scope, paused scopes included, once each.
func (m *Manager) brokeredAccounts() []credbroker.Account {
	m.mu.Lock()
	var remote []*session.Instance
	for _, inst := range m.instances {
		if inst.Capabilities().Workspace == session.WorkspaceRemote {
			remote = append(remote, inst)
		}
	}
	m.mu.Unlock()
	byDir := map[string]credbroker.Account{}
	for _, inst := range remote {
		if acct, ok := inst.BrokeredAccount(); ok {
			byDir[acct.Dir] = acct
		}
	}
	out := make([]credbroker.Account, 0, len(byDir))
	for _, acct := range byDir {
		out = append(out, acct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	return out
}

// brokerSyncedAccounts runs one broker pass per brokered account, each on its
// own admitted background writer: a refresh commits durable state (the
// account's credential file), so shutdown joins it rather than abandon a
// refresh whose new token the provider has already issued. A pass never starts
// after shutdown fired, and one in flight is never cancelled mid-request — a
// cancelled exchange the provider completed would strand the new refresh token
// with the old one already spent. The exchange is bounded by the agent's own
// timeout (15s claude, 45s codex).
func (m *Manager) brokerSyncedAccounts(b *credbroker.Broker) {
	for _, acct := range m.brokeredAccounts() {
		if _, busy := accountBrokersActive.LoadOrStore(acct.Dir, struct{}{}); busy {
			continue
		}
		acct := acct
		launched := m.launchBackgroundMutation(func(stop <-chan struct{}) {
			defer accountBrokersActive.Delete(acct.Dir)
			select {
			case <-stop:
				return
			default:
			}
			res := b.Tick(context.Background(), acct)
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
