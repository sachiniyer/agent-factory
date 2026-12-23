package bugreport

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

// TestScrubLogRedactsABareRepoProjectCheckout (#8782 review): a bare
// repository's linked-worktree project has its checkout as the session's Path,
// a directory neither the repo root (the bare store) nor the worktree names.
// Outside HOME nothing else covers it, so the log line naming the project —
// the shutdown save's abandon line among them — must still be scrubbed.
func TestScrubLogRedactsABareRepoProjectCheckout(t *testing.T) {
	const (
		afHome   = "/srv/af-home"
		bare     = "/srv/BareStore/proj.git"
		checkout = "/srv/ClientCheckout/proj"
	)
	r := &redactor{}
	r.noteAFHome(afHome)
	r.redactInstancesJSON(mustMarshalInstances(t, []session.InstanceData{{
		ID:    "instance-1",
		Title: "lane",
		Path:  checkout,
		Worktree: session.GitWorktreeData{
			RepoPath:     bare,
			WorktreePath: afHome + "/worktrees/lane",
		},
	}}))

	line := "[DAEMON] WARNING: shutdown: the final save did not finish by 4.8s after the stop began; abandoning it while " +
		"taking the instances lock of project " + checkout + " (" + afHome + "/instances/0f8fc14cb4d0/instances.json)"
	got := r.scrubLog(line)
	for _, secret := range []string{"ClientCheckout", "BareStore"} {
		if strings.Contains(got, secret) {
			t.Fatalf("scrubLog leaked %q:\n%s", secret, got)
		}
	}
	if !strings.Contains(got, "taking the instances lock of project [repo:") {
		t.Fatalf("the project path should read as a repo token:\n%s", got)
	}
}
