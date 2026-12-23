package bugreport

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// #5571 W2.6: a running off-box setup's output and a failed entry's note quote
// hook output, which can hold tokens and private paths. Neither reaches a
// shared bug report; the line count and the start time do.
func TestRedactInstanceDataMarksSetupOutput(t *testing.T) {
	since := time.Unix(100, 0).UTC()
	d := session.InstanceData{
		ID:              "inst-1",
		SetupRunning:    &session.SetupRunningData{Since: since, Output: []string{"export TOKEN=ghp_Kingfisher", "/home/op/private"}},
		SetupHookFailed: `post_worktree_commands entry "make" failed: exit status 2 (full output: /home/op/x.log) — last output: Kingfisher`,
	}
	orig := d.SetupRunning
	(&redactor{}).redactInstanceData(&d)
	if d.SetupRunning == nil || !d.SetupRunning.Since.Equal(since) || len(d.SetupRunning.Output) != 2 {
		t.Fatalf("setup_running lost its shape: %+v", d.SetupRunning)
	}
	for _, line := range d.SetupRunning.Output {
		if line != redactedMarker {
			t.Errorf("an output line reached the report: %q", line)
		}
	}
	if d.SetupHookFailed != redactedMarker {
		t.Errorf("the failure note reached the report: %q", d.SetupHookFailed)
	}
	if orig.Output[0] == redactedMarker {
		t.Error("redaction wrote through to the caller's row")
	}
}

// The fallback path, for a row the typed decode rejects, is no less private.
func TestRedactInstancesFallbackRedactsSetupOutput(t *testing.T) {
	raw := json.RawMessage(`[{"id":"leg-1","status":"legacy-string-status","setup_running":{"since":"2026-12-23T00:00:00Z","output":["Kingfisher"]},"setup_hook_failed":"Kingfisher"}]`)
	out := string((&redactor{}).redactInstancesJSON(raw))
	if strings.Contains(out, "Kingfisher") {
		t.Errorf("fallback path leaked setup output:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") {
		t.Errorf("fallback dropped safe structure:\n%s", out)
	}
}
