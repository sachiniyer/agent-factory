package daemon

import (
	"errors"
	"net"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tabOriginPortsKey = "network.tab_origin_ports"

// poolLiveManager is a running manager with no pool, whose pool ports are not
// bound for real: listen is the seam, and refuse names the ports it fails.
func poolLiveManager(t *testing.T, refuse map[int]bool) (*Manager, *controlServer) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	m, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	m.editorPorts.listen = func(port int) (net.Listener, error) {
		if refuse[port] {
			return nil, errors.New("address already in use")
		}
		return net.Listen("tcp", "127.0.0.1:0")
	}
	t.Cleanup(func() {
		m.editorPorts.mu.Lock()
		defer m.editorPorts.mu.Unlock()
		for p := range m.editorPorts.servers {
			m.editorPorts.dropServerLocked(p)
		}
	})
	return m, &controlServer{manager: m}
}

// savePool writes the pool the way `af config set` and the config panes do, and
// applies it to the running manager.
func savePool(t *testing.T, m *Manager, spec string) ApplyConfigResult {
	t.Helper()
	var err error
	if spec == "" {
		_, err = config.UnsetGlobalConfigValue(tabOriginPortsKey)
	} else {
		_, err = config.SetGlobalConfigValue(tabOriginPortsKey, spec)
	}
	require.NoError(t, err)
	result, err := m.ApplyConfig()
	require.NoError(t, err)
	return result
}

// #8816: the pool is read on every allocation, so a running daemon uses a saved
// pool at once, the first one included, and every save surface must say so
// rather than "next daemon start".
func TestTabOriginPoolAppliesLive(t *testing.T) {
	for _, spelling := range []string{tabOriginPortsKey, "network.editor_origin_ports", "editor_origin_ports"} {
		assert.Equal(t, config.EffectAppliedLive, config.KeyEffectClass(spelling), spelling)
		assert.Equal(t, "Applied — the running daemon is using the new value now.",
			config.EffectNotice(spelling, config.ApplyOutcome{DaemonApply: config.DaemonApplyApplied}), spelling)
	}

	m, cs := poolLiveManager(t, nil)
	result := savePool(t, m, config.TabOriginPortsOff)
	assert.Contains(t, result.Applied, tabOriginPortsKey, "turning the pool off")
	_, err := m.tabPortFor(cs, "s1")
	require.ErrorIs(t, err, errEditorPortsOff, "off until a pool is saved")

	result = savePool(t, m, "9100-9101")
	assert.Contains(t, result.Applied, tabOriginPortsKey, "the first set")
	assert.NotContains(t, result.Pending, tabOriginPortsKey)
	assert.Empty(t, result.Warnings)
	editor, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, 9100, editor)
	web, err := m.tabPortFor(cs, webTabPortOwner("s2", "t1"))
	require.NoError(t, err)
	assert.Equal(t, 9101, web, "a web tab draws from the same pool")

	result = savePool(t, m, "9200-9201")
	assert.Contains(t, result.Applied, tabOriginPortsKey, "a change")
	editor, err = m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Equal(t, 9200, editor, "the next request moves onto the new pool")

	result = savePool(t, m, "9200-9203")
	assert.Contains(t, result.Applied, tabOriginPortsKey, "a widening")
	added, err := m.tabPortFor(cs, "s3")
	require.NoError(t, err)
	assert.Contains(t, []int{9201, 9202, 9203}, added)

	result = savePool(t, m, config.TabOriginPortsOff)
	assert.Contains(t, result.Applied, tabOriginPortsKey, "off again")
	_, err = m.tabPortFor(cs, "s1")
	require.ErrorIs(t, err, errEditorPortsOff, "off again with no restart")

	// An unset key is the default pool (#8944), with no restart either.
	result = savePool(t, m, "")
	assert.Contains(t, result.Applied, tabOriginPortsKey, "an unset")
	assert.Empty(t, result.Warnings, "the default pool is not probed on save: nothing binds before a tab asks")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	got, err := m.tabPortFor(cs, "s1")
	require.NoError(t, err)
	assert.Contains(t, config.DefaultTabOriginPorts(home), got)
}

// A pool applies live but binds a port only when a tab asks, so a save must not
// call a port another process holds in effect: each such port is named, and a
// pool none of whose ports can be bound is reported as not in effect.
func TestTabOriginPoolReportsPortsItCannotBind(t *testing.T) {
	t.Run("some ports", func(t *testing.T) {
		m, cs := poolLiveManager(t, map[int]bool{9101: true})
		result := savePool(t, m, "9100-9102")
		assert.Contains(t, result.Applied, tabOriginPortsKey, "the others serve")
		assert.Empty(t, result.FailedListenerKeys)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0], "network.tab_origin_ports: 1 of 3 ports cannot be bound on loopback right now")
		assert.Contains(t, result.Warnings[0], "9101 (address already in use)")
		_, err := m.tabPortFor(cs, "s1")
		require.NoError(t, err)
	})

	t.Run("every port", func(t *testing.T) {
		m, _ := poolLiveManager(t, map[int]bool{9100: true, 9101: true})
		result := savePool(t, m, "9100-9101")
		assert.NotContains(t, result.Applied, tabOriginPortsKey)
		assert.Contains(t, result.FailedListenerKeys, tabOriginPortsKey)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0], "2 of 2 ports cannot be bound")
		outcome := config.ApplyOutcome{DaemonApply: config.DaemonApplyApplied, FailedListenerKeys: result.FailedListenerKeys}
		assert.Equal(t, config.ApplyStatusDeferred, outcome.StatusForKey("network.editor_origin_ports"))
		notice := config.EffectNotice(tabOriginPortsKey, outcome)
		assert.Contains(t, notice, "no port in network.tab_origin_ports can be bound on loopback right now")
		assert.NotContains(t, notice, "Applied")
		assert.NotContains(t, notice, "next daemon start", "a freed port is used with no restart")
	})

	t.Run("a port this daemon already serves is not probed", func(t *testing.T) {
		m, cs := poolLiveManager(t, nil)
		savePool(t, m, "9100")
		_, err := m.tabPortFor(cs, "s1")
		require.NoError(t, err)
		m.editorPorts.listen = func(int) (net.Listener, error) { return nil, errors.New("must not be called") }
		result := savePool(t, m, "9100,9105")
		assert.Contains(t, result.Applied, tabOriginPortsKey)
		require.Len(t, result.Warnings, 1, "only 9105 is tried")
		assert.Contains(t, result.Warnings[0], "1 of 2 ports")
		assert.Contains(t, result.Warnings[0], "9105")
	})
}
