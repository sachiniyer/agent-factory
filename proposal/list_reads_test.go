package proposal

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// countingHost counts SessionTitles reads.
type countingHost struct {
	*fakeHost
	titleReads atomic.Int32
}

func (h *countingHost) SessionTitles(repoID string) map[string]string {
	h.titleReads.Add(1)
	return h.fakeHost.SessionTitles(repoID)
}

// countGit puts a git wrapper first on PATH that logs each invocation's
// arguments to the returned file, one line per process.
func countGit(t *testing.T) string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", log, real)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func gitCalls(t *testing.T, log, sub string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(" "+line+" ", " "+sub+" ") {
			n++
		}
	}
	return n
}

// TestListReadsAttachmentsOnce pins #8967: List reads the attachment refs and
// the session titles once per call, not once per proposal, so its git
// processes grow with proposals plus sessions rather than their product.
func TestListReadsAttachmentsOnce(t *testing.T) {
	store, _ := newTestStore(t)
	host := &countingHost{fakeHost: newFakeHost()}
	svc := NewService(host)
	const proposals, sessions = 4, 6
	for p := 0; p < proposals; p++ {
		if err := store.Create(fmt.Sprintf("p%d", p), []string{"goals"}, Committer{Author: AuthorExternal}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < sessions; i++ {
		id := fmt.Sprintf("%08d-1111-4111-8111-111111111111", i)
		if err := store.Attach(fmt.Sprintf("p%d", i%proposals), id); err != nil {
			t.Fatal(err)
		}
	}

	log := countGit(t)
	got, err := svc.List(byRepo())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != proposals {
		t.Fatalf("List returned %d proposals, want %d", len(got), proposals)
	}
	attached := 0
	for _, s := range got {
		attached += len(s.AttachedSessions)
	}
	if attached != sessions {
		t.Fatalf("List reported %d attachments, want %d", attached, sessions)
	}
	if n := gitCalls(t, log, "for-each-ref"); n != 1 {
		t.Errorf("List listed the attachment refs %d times, want 1", n)
	}
	if n := gitCalls(t, log, "cat-file"); n != sessions {
		t.Errorf("List read attachment blobs %d times, want %d (one per session)", n, sessions)
	}
	if n := host.titleReads.Load(); n != 1 {
		t.Errorf("List read session titles %d times, want 1", n)
	}
}
