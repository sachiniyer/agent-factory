package bugreport

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// hook_credentials.push_token_command exists to fetch a secret (#8655): the
// bundle redacts its whole value, in every spelling of both grammars, even
// when nothing in it looks like a credential (security review on #8662).
func TestConfigRedactsThePushTokenCommandWhole(t *testing.T) {
	const password = "hunter2-plain-not-token-shaped"
	command := "vault-get --password " + password + " gh"
	for name, tc := range map[string]struct{ data, format string }{
		"toml table":        {"[hook_credentials]\npush = true\npush_token_command = \"" + command + "\"\n", "toml"},
		"toml literal":      {"[hook_credentials]\npush = true\npush_token_command = '" + command + "'\n", "toml"},
		"toml dotted key":   {"hook_credentials.push = true\nhook_credentials.push_token_command = \"" + command + "\"\n", "toml"},
		"toml inline table": {"hook_credentials = { push = true, push_token_command = \"" + command + "\" }\n", "toml"},
		"json":              {`{"hook_credentials":{"push":true,"push_token_command":"` + command + `"}}`, "json"},
	} {
		t.Run(name, func(t *testing.T) {
			r := &redactor{}
			got := r.scrubConfig([]byte(tc.data), tc.format)
			if strings.Contains(got, password) || strings.Contains(got, "vault-get") {
				t.Fatalf("the token command survived the bundle's config section: %s", got)
			}
			var decoded map[string]any
			var err error
			if tc.format == "json" {
				err = json.Unmarshal([]byte(got), &decoded)
			} else {
				err = toml.Unmarshal([]byte(got), &decoded)
			}
			if err != nil {
				t.Fatalf("the scrubbed config no longer parses: %v\n%s", err, got)
			}
			hc, _ := decoded["hook_credentials"].(map[string]any)
			if hc["push_token_command"] != secretMarker {
				t.Fatalf("push_token_command = %v; want the whole value replaced by %q", hc["push_token_command"], secretMarker)
			}
			if hc["push"] != true {
				t.Fatalf("the rest of the table must survive: %v", hc)
			}
		})
	}

	// Control: the same plain password in a move_cmd is the shell scrubber's
	// business, which keeps non-credential-shaped words — the reason the token
	// command needs whole-value redaction.
	r := &redactor{}
	got := r.scrubConfig([]byte("move_cmd = \""+command+"\"\n"), "toml")
	if !strings.Contains(got, "vault-get") {
		t.Fatalf("control: move_cmd lost its non-secret text: %s", got)
	}
	// And the file leaf, a path, is not redacted whole.
	got = r.scrubConfig([]byte("[hook_credentials]\npush_token_file = \"/etc/af/token\"\n"), "toml")
	if !strings.Contains(got, "/etc/af/token") {
		t.Fatalf("push_token_file is a path, kept as config text: %s", got)
	}
}
