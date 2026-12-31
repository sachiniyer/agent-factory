package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestTitleClaimsMatchFindTitleConflict pins the suffix walk's index (#8917) to
// the per-candidate predicate it replaces: for every rung of every base, over
// both runtimes and two branch prefixes, the index and findTitleConflictLocked
// must agree on whether the candidate is taken.
func TestTitleClaimsMatchFindTitleConflict(t *testing.T) {
	const repoID, otherRepo = "repo-id", "other-repo"
	repoPath := t.TempDir()
	long := strings.Repeat("Long Title ", 40)

	disk := []session.InstanceData{
		{Title: "a_b-2", BackendType: "docker"},   // sandbox row: branch claim only
		{Title: "c/d", BackendType: "local"},      // tmux-only collision with c_d
		{Title: "e/f", BackendType: "docker"},     // the same shape, no tmux claim
		{Title: "ghost", Status: session.Loading}, // ghosts never block
		{Title: "Straße"},
		{Title: "K"}, // Kelvin sign: EqualFold with "k", sanitizes differently
		{Title: "日本"},
		{Title: long},
		{Title: git.BoundTitleForDisambiguation(long) + "-3"},
		{Title: "G/H"},
		{Title: ""}, // last: see titleClaimsLocked's empty-title rule
	}

	bases := []string{
		"myapp", "MYAPP", "feature-x", "Feature X", "x", "a/b", "a_b", "c_d", "e_f",
		"ghost", "deploy", "DEPLOY", "STRASSE", "straße", "k", "K", "日本", "مرحبا",
		long, strings.ToUpper(long), "a b", "zzz", "g_h", "g/h", "fresh",
	}

	sawConflict, sawFree, sawTmuxOnly := false, false, false
	for _, prefix := range []string{config.DefaultConfig().BranchPrefix, ""} {
		for _, localTmux := range []bool{false, true} {
			cfg := config.DefaultConfig()
			cfg.BranchPrefix = prefix
			m := &Manager{
				cfg:               cfg,
				instances:         make(map[string]*session.Instance),
				reservedTitles:    make(map[string]struct{}),
				reservedTmuxNames: make(map[string]string),
			}
			m.reservedTitles[daemonInstanceKey(repoID, "Deploy")] = struct{}{}
			m.reservedTitles[daemonInstanceKey(repoID, "a/b")] = struct{}{}
			m.reservedTmuxNames[daemonInstanceKey(repoID, tmux.SanitizedNameForRepo("a/b", repoPath))] = "a/b"
			m.reservedTitles[daemonInstanceKey(otherRepo, "zzz")] = struct{}{}
			for _, title := range []string{"MyApp", "feature x", "x-3", "x-5"} {
				m.instances[daemonInstanceKey(repoID, title)] = &session.Instance{Title: title}
			}
			m.instances[daemonInstanceKey(otherRepo, "fresh")] = &session.Instance{Title: "fresh"}
			m.instances[daemonInstanceKey(repoID, "nil-entry")] = nil

			claims := m.titleClaimsLocked(repoID, repoPath, localTmux, disk)
			for _, base := range bases {
				bounded := git.BoundTitleForDisambiguation(base)
				for i := 1; i <= 6; i++ {
					candidate := base
					if i > 1 {
						candidate = fmt.Sprintf("%s-%d", bounded, i)
					}
					existing, _, ns := m.findTitleConflictLocked(repoID, repoPath, candidate, localTmux, disk)
					want := existing != ""
					if got := claims.conflicts(m, candidate); got != want {
						t.Fatalf("prefix %q localTmux=%v candidate %q: index says taken=%v, findTitleConflictLocked says %v (existing %q)",
							prefix, localTmux, candidate, got, want, existing)
					}
					sawConflict = sawConflict || want
					sawFree = sawFree || !want
					sawTmuxOnly = sawTmuxOnly || ns == titleNamespaceTmux
				}
			}
		}
	}
	if !sawConflict || !sawFree || !sawTmuxOnly {
		t.Fatalf("table does not exercise every outcome: conflict=%v free=%v tmux=%v", sawConflict, sawFree, sawTmuxOnly)
	}
}

// TestTitleWalkDerivesEachClaimOnce pins the walk's cost without a clock
// (#8917). Every branch derivation (branchForTitleFn) and every pairwise title
// comparison (titlesCollideFn) is counted: the per-rung scan this replaced made
// one comparison per session per rung, ~240,000 here; the walk must instead
// derive each existing claim once and each rung a constant number of times.
func TestTitleWalkDerivesEachClaimOnce(t *testing.T) {
	const repoID, sessions, taken = "repo-id", 800, 300
	calls := 0
	prev := branchForTitleFn
	branchForTitleFn = func(prefix, title string) string {
		calls++
		return prev(prefix, title)
	}
	prevCollide := titlesCollideFn
	titlesCollideFn = func(a, b, prefix string) bool {
		calls++
		return prevCollide(a, b, prefix)
	}
	t.Cleanup(func() { branchForTitleFn, titlesCollideFn = prev, prevCollide })

	m := &Manager{
		cfg:               config.DefaultConfig(),
		instances:         make(map[string]*session.Instance),
		reservedTitles:    make(map[string]struct{}),
		reservedTmuxNames: make(map[string]string),
	}
	add := func(title string) { m.instances[daemonInstanceKey(repoID, title)] = &session.Instance{Title: title} }
	add("job")
	for i := 2; i <= taken; i++ {
		add(fmt.Sprintf("job-%d", i))
	}
	for i := len(m.instances); i < sessions; i++ {
		add(fmt.Sprintf("other %d", i))
	}

	// The sandbox namespace reaches no tmux and no git: no held-branch probe, no
	// runtime-name check.
	got, err := m.nextAvailableTitleLocked(repoID, t.TempDir(), "job", "claude", runtimeNamespaceSandbox, nil, false, nil)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if want := fmt.Sprintf("job-%d", taken+1); got != want {
		t.Fatalf("walk chose %q, want %q", got, want)
	}
	// One derivation per claim, two per rung (the held-branch key and the lookup).
	if limit := sessions + 2*(taken+1); calls > limit {
		t.Fatalf("walk made %d branch derivations and title comparisons, want at most %d (sessions + 2 × rungs)", calls, limit)
	}
}
