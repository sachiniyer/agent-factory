package proposal

import (
	"fmt"
	"strings"
	"testing"
)

// TestServiceBriefTickLooksEachProjectUpOnce pins #6976: a tick over a home
// with thousands of archived rows looks each project's store and attachments
// up once, not once per row, and still delivers the held brief exactly as
// before.
func TestServiceBriefTickLooksEachProjectUpOnce(t *testing.T) {
	svc, host, _ := newTestService(t)
	svc.spawn = func(f func()) { f() }
	paneBusy(host, sessA)
	if _, err := svc.Start(sessA, "p", []string{"goals"}, true); err != nil {
		t.Fatal(err)
	}
	paneReady(host, sessA)

	lookups := map[string]int{}
	prev := briefProjectFor
	briefProjectFor = func(s *Service, repoID string) *briefProject {
		lookups[repoID]++
		return prev(s, repoID)
	}
	t.Cleanup(func() { briefProjectFor = prev })

	const otherRepo = "ba9876543210"
	targets := []BriefTarget{{RepoID: testRepoID, SessionID: sessA, Ready: true}}
	for i := range 2000 {
		targets = append(targets,
			BriefTarget{RepoID: testRepoID, SessionID: fmt.Sprintf("archived-%d", i)},
			BriefTarget{RepoID: otherRepo, SessionID: fmt.Sprintf("other-%d", i)})
	}
	svc.BriefTick(targets)

	if lookups[testRepoID] != 1 || lookups[otherRepo] != 1 || len(lookups) != 2 {
		t.Fatalf("project lookups = %v for %d rows, want one per project", lookups, len(targets))
	}
	prompts := promptList(host)
	if len(prompts) != 1 || !strings.Contains(prompts[0], "af proposal checkpoint") {
		t.Fatalf("the held contract did not land on the tick: %v", prompts)
	}
}
