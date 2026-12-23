package daemon

import (
	"sync"

	"github.com/sachiniyer/agent-factory/agentproto"

	"github.com/sachiniyer/agent-factory/internal/webpush"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// newManagerWebNotifier wires the notifier to this Manager's sessions.
func newManagerWebNotifier(m *Manager) *webNotifier {
	n := newWebNotifier(&webNotifyStore{})
	n.lookup = m.webNotifyLookup
	n.badge = m.webNotifyBadge
	n.sender = func() (webNotifySender, error) {
		keys, err := n.keys()
		if err != nil {
			return nil, err
		}
		return webpush.NewClient(keys), nil
	}
	return n
}

// observeWebNotify hands a published row to the notifier. A killed or
// archived row has no open request, so it clears the session's record.
func (m *Manager) observeWebNotify(t agentproto.EventType, d *session.InstanceData) {
	switch t {
	case agentproto.EventSessionCreated, agentproto.EventSessionUpdated, agentproto.EventSessionRestored:
		m.webNotify.observe(d.ID, d.Attention)
	case agentproto.EventSessionKilled, agentproto.EventSessionArchived:
		m.webNotify.observe(d.ID, nil)
	}
}

func (m *Manager) webNotifyInstances() []*session.Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*session.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		out = append(out, inst)
	}
	return out
}

// webNotifyLookup reads one session's title and open request. Instance state
// is read after the Manager lock is released.
func (m *Manager) webNotifyLookup(id string) (webNotifyRow, bool) {
	for _, inst := range m.webNotifyInstances() {
		if inst.ID == id {
			return webNotifyRow{title: inst.Title, att: inst.Attention()}, true
		}
	}
	return webNotifyRow{}, false
}

// webNotifyBadge counts the sessions that need the user, over all projects.
// A request exists only on a live row: it is refused on, and dropped from,
// one that is lost, dead, archived or at a limit.
func (m *Manager) webNotifyBadge() int {
	n := 0
	for _, inst := range m.webNotifyInstances() {
		if inst.Attention() != nil {
			n++
		}
	}
	return n
}

// startWebNotifyLoop loads the record, then sweeps every restored row once,
// so a request raised just before a restart is still announced and a record
// entry for a session that is gone or no longer waiting is pruned. The
// worker then runs until stop closes. Nothing is contacted until a device has
// opted in.
func startWebNotifyLoop(m *Manager, stop <-chan struct{}, wg *sync.WaitGroup) {
	n := m.webNotify
	if n == nil {
		return
	}
	n.mu.Lock()
	n.stop = stop
	n.mu.Unlock()
	// Started whatever load says: a subscribe after the file is repaired loads
	// it again and turns this on, with no restart.
	if devices, err := n.load(); err != nil {
		log.WarningLog.Printf("%v", err)
	} else if devices > 0 {
		n.sweep(m.webNotifyInstances())
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		n.run(stop)
	}()
}

// load reads the record and the device count into memory once. Until it has
// succeeded the notifier stays off; subscribe retries it.
func (n *webNotifier) load() (int, error) {
	var devices int
	err := n.store.lockedThen(func(st *webNotifyState) (bool, error) {
		devices = len(st.Devices)
		n.mu.Lock()
		for id, rec := range st.Notified {
			if _, newer := n.notified[id]; !newer {
				n.notified[id] = rec // what this run already decided wins
			}
		}
		n.loaded = true
		n.mu.Unlock()
		return false, nil
	}, func(st *webNotifyState) { n.setActive(len(st.Devices)) })
	if err != nil {
		return 0, err
	}
	return devices, nil
}

// keys is the store's key pair; a replaced key turns the notifier off with
// the devices it dropped.
func (n *webNotifier) keys() (*webpush.Keys, error) {
	// The device count is mirrored under the store's lock, like every writer
	// of it, so a concurrent subscribe cannot be overtaken.
	keys, dropped, err := n.store.keys(func(st *webNotifyState) { n.setActive(len(st.Devices)) })
	if err != nil {
		return nil, err
	}
	if dropped {
		log.WarningLog.Printf("web notifications: the stored key could not be read; made a new one and turned notifications off for every device, which must turn them on again")
	}
	return keys, nil
}

// sweep observes every row and prunes record entries for sessions that no
// longer exist.
func (n *webNotifier) sweep(instances []*session.Instance) {
	seen := make(map[string]bool, len(instances))
	for _, inst := range instances {
		seen[inst.ID] = true
		n.observe(inst.ID, inst.Attention())
	}
	n.mu.Lock()
	for id := range n.notified {
		if !seen[id] {
			delete(n.notified, id)
			n.pruned[id] = true
		}
	}
	n.mu.Unlock()
	n.signal()
}
