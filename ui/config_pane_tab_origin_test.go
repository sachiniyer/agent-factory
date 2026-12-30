package ui

import (
	"os"
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/config"
)

// TestUntouchedUnsetTabOriginPortsWritesNothing (#8944): an unset
// network.tab_origin_ports is the default pool and a written "" turns it off,
// so committing the field without typing must not write, and the file must
// still not set the key.
func TestUntouchedUnsetTabOriginPortsWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("default_program = \"claude\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	c := openPaneOn(t, path, "network.tab_origin_ports")
	var writes int
	real := c.save
	c.save = func(k, v string) (*config.SetResult, string, error) {
		writes++
		return real(k, v)
	}
	c.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})
	c.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter}) // commit without typing
	if writes != 0 {
		t.Fatalf("saving the untouched field issued %d write(s); it must issue none", writes)
	}
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TabOriginPorts != "" {
		t.Fatalf("the pool is %q after an untouched save; it must stay unset (the default pool)", cfg.TabOriginPorts)
	}
}
