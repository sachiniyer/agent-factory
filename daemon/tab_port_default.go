package daemon

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
)

// The default tab-origin pool (#8944).
//
// With network.tab_origin_ports unset a daemon uses a small loopback pool of its
// own (config.DefaultTabOriginPorts, derived from the AF home), so a viewer on
// this machine gets every web tab, and an editor the preview listener cannot
// serve, on a real origin of its own with no setup. "off" (or a key set to "")
// turns it off; an explicit pool is used as it always was.
//
// The default pool is for this machine only. It is offered only to a web UI
// opened at a loopback address (defaultPoolOffered): a viewer reaching af by
// any other name (a tailnet front door, a LAN address) could not reach the
// loopback ports, so it stays on the mirror, as it did before. A viewer at a
// loopback address that still cannot reach them (an SSH tunnel forwarding only
// the web UI's port) is told so by the web UI's framed probe; GET /v1/tab-open
// then sends Open to the mirror, unless the web UI says the probe reached the
// port (tabOpenReachedParam). Nothing is bound until a tab asks for its port.

// tabOpenReachedParam is the query parameter the web UI adds to a web tab's Open
// link once its framed probe has reached the tab's port. It only chooses the
// destination; the mint behind it is proven as before.
const tabOpenReachedParam = "reached"

// tabOriginPool is the pool this daemon gives tab ports from, and whether it is
// the default one. An unreadable AF home leaves the default pool off.
func (m *Manager) tabOriginPool() (pool []int, isDefault bool, err error) {
	spec := ""
	if cfg := m.Config(); cfg != nil {
		spec = cfg.TabOriginPorts
	}
	if strings.TrimSpace(spec) != "" {
		pool, err = config.ParseTabOriginPorts(spec)
		return pool, false, err
	}
	home, err := config.GetConfigDir()
	if err != nil {
		return nil, false, nil
	}
	return config.DefaultTabOriginPorts(home), true, nil
}

// defaultPoolOffered reports whether r, a request from the web UI, may be given a
// port of the default pool: always for an explicit pool, and for the default one
// only when the web UI was opened at a loopback address (localhost or a loopback
// IP literal), the only address from which loopback ports can be reached
// without forwarding.
func (m *Manager) defaultPoolOffered(r *http.Request) bool {
	_, isDefault, err := m.tabOriginPool()
	if err != nil || !isDefault {
		return true
	}
	return webUIAtLoopback(r)
}

// webUIAtLoopback reports whether the web UI that sent r was opened at a
// loopback address: its Origin when the request names one, else its Host.
func webUIAtLoopback(r *http.Request) bool {
	u, err := url.Parse(mintOriginRaw(r))
	if err != nil {
		return false
	}
	host, ok := config.RequestHostName(u.Host)
	return ok && config.IsLoopbackHostName(host)
}

// tabOpenToMirror reports whether GET /v1/tab-open should send r to the mirror
// rather than to the tab's port of the default pool: when the web UI is not at a
// loopback address, or has not said its probe reached the port. An explicit pool
// keeps its behaviour (#8941): Open goes to the port.
func (m *Manager) tabOpenToMirror(r *http.Request) bool {
	_, isDefault, err := m.tabOriginPool()
	if err != nil || !isDefault {
		return false
	}
	return !webUIAtLoopback(r) || r.URL.Query().Get(tabOpenReachedParam) != "1"
}
