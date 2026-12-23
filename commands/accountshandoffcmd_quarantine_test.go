package commands

import (
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/daemon"
)

// Status prints the carry quarantine, and reset quarantine sends the path it
// is scoped to (#6776, #6852 round 2 (a)).
func TestAccountsHandoffQuarantineStatusAndReset(t *testing.T) {
	t.Cleanup(func() { accountsHandoffResetPathFlag = "" })
	d := newHandoffStubDaemon(t)
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	d.status = daemon.HandoffStatusResponse{Mode: "shadow", Quarantine: []daemon.HandoffQuarantineEntry{
		{Path: "/home/a/r.jsonl", Covered: 40, At: at},
		{Path: "/home/a/legacy.jsonl", At: at},
		{Path: "/home/b", Account: true, At: at},
	}}
	d.resetResp = daemon.HandoffResetResponse{Changed: true, Summary: "cleared the quarantine of \"/home/b\""}
	withAccountsRemoteDaemon(t, d.server.URL)

	stdout, _, err := runAccountsHere(t, "handoff", "status")
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	for _, want := range []string{
		"carry quarantine:",
		"/home/a/r.jsonl  first 40 bytes  since 2026-12-23T09:00:00Z",
		"/home/a/legacy.jsonl  whole file",
		"/home/b  whole account",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("status is missing %q:\n%s", want, stdout)
		}
	}

	if _, _, err := runAccountsHere(t, "handoff", "reset", "quarantine", "--path", "/home/b"); err != nil {
		t.Fatalf("reset failed: %v", err)
	}
	if len(d.resetReqs) != 1 || d.resetReqs[0].Record != "quarantine" || d.resetReqs[0].Path != "/home/b" {
		t.Fatalf("daemon was sent %+v, want record=quarantine path=/home/b", d.resetReqs)
	}
}
