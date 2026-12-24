package bugreport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildNeverCarriesWebNotificationSecrets: the web-notification state
// (#8796) holds the VAPID private key and every device's push endpoint and
// keys. A bug report collects a fixed list of files and must never include it.
func TestBuildNeverCarriesWebNotificationSecrets(t *testing.T) {
	home := t.TempDir()
	afHome := filepath.Join(home, ".agent-factory")
	t.Setenv("HOME", home)
	t.Setenv("AGENT_FACTORY_HOME", afHome)
	if err := os.MkdirAll(afHome, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(afHome, "web-notifications.json"),
		`{"vapid_private_key":"VAPIDSECRETMARKER","devices":[{"endpoint":"https://push.example.net/ENDPOINTMARKER","p256dh":"P256MARKER","auth":"AUTHMARKER"}]}`)

	res, err := Build(Inputs{AFVersion: "test", GeneratedAt: "now"})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	for surface, out := range map[string]string{"text": res.Text, "json": string(res.JSON)} {
		for _, marker := range []string{"VAPIDSECRETMARKER", "ENDPOINTMARKER", "P256MARKER", "AUTHMARKER", "web-notifications"} {
			if strings.Contains(out, marker) {
				t.Errorf("%s bug report carries %s", surface, marker)
			}
		}
	}
}
