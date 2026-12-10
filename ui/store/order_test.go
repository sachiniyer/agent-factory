package store

import (
	"sort"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// fixed, deterministic timestamps (no time.Now nondeterminism in assertions).
var (
	tOldest = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tMid    = time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	tNewer  = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	tNewest = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
)

func inst(title string, created time.Time) *session.Instance {
	return &session.Instance{Title: title, CreatedAt: created}
}

func titles(instances []*session.Instance) []string {
	out := make([]string, len(instances))
	for i, in := range instances {
		out[i] = in.Title
	}
	return out
}

func sortCopy(instances []*session.Instance) []*session.Instance {
	out := append([]*session.Instance(nil), instances...)
	sort.SliceStable(out, func(i, j int) bool { return LessInstanceOrder(out[i], out[j]) })
	return out
}

func assertOrder(t *testing.T, got []*session.Instance, want []string) {
	t.Helper()
	gotTitles := titles(got)
	if len(gotTitles) != len(want) {
		t.Fatalf("order length = %v, want %v", gotTitles, want)
	}
	for i := range want {
		if gotTitles[i] != want[i] {
			t.Fatalf("order = %v, want %v", gotTitles, want)
		}
	}
}

// "root" is an ordinary title (#8247): a session so named sorts by CreatedAt
// like every other, even when it is the newest — nothing pins it first.
func TestLessInstanceOrder_RootTitleSortsByCreatedAtLikeAnyOther(t *testing.T) {
	in := []*session.Instance{
		inst("bravo", tMid),
		inst("root", tNewest), // newest — sorts last like any newest row
		inst("alpha", tOldest),
	}
	assertOrder(t, sortCopy(in), []string{"alpha", "bravo", "root"})
}

// Non-root instances order oldest-first by CreatedAt.
func TestLessInstanceOrder_NonRootOldestFirst(t *testing.T) {
	in := []*session.Instance{
		inst("c", tNewest),
		inst("a", tOldest),
		inst("b", tMid),
	}
	assertOrder(t, sortCopy(in), []string{"a", "b", "c"})
}

// Equal CreatedAt breaks by Title, giving a total (and stable) order.
func TestLessInstanceOrder_TitleTiebreakOnEqualCreatedAt(t *testing.T) {
	in := []*session.Instance{
		inst("charlie", tMid),
		inst("alpha", tMid),
		inst("bravo", tMid),
	}
	assertOrder(t, sortCopy(in), []string{"alpha", "bravo", "charlie"})
}

// Sorting is idempotent: an already-sorted slice does not change, so two
// identical snapshots produce identical order (no jitter across poll ticks).
func TestLessInstanceOrder_StableAcrossIdenticalSnapshots(t *testing.T) {
	build := func() []*session.Instance {
		// arbitrary input order
		return []*session.Instance{
			inst("delta", tNewest),
			inst("root", tMid),
			inst("alpha", tOldest),
			inst("bravo", tNewer),
		}
	}
	first := sortCopy(build())
	want := []string{"alpha", "root", "bravo", "delta"}
	assertOrder(t, first, want)

	// A second identical poll sorts to the same order...
	second := sortCopy(build())
	assertOrder(t, second, want)

	// ...and re-sorting the already-sorted slice is a no-op.
	again := sortCopy(first)
	assertOrder(t, again, want)
}

// A Lost row still sorts by CreatedAt like any other instance, whatever its
// title — Lost is not special to ordering (#1108), and neither is "root"
// (#8247).
func TestLessInstanceOrder_LostStatusDoesNotAffectOrder(t *testing.T) {
	lostRoot := &session.Instance{Title: "root", CreatedAt: tNewest}
	lostRoot.SetStatusForTest(session.Lost)
	lostBravo := &session.Instance{Title: "bravo", CreatedAt: tMid}
	lostBravo.SetStatusForTest(session.Lost)
	in := []*session.Instance{
		lostBravo,
		inst("charlie", tNewer),
		lostRoot,
		inst("alpha", tOldest),
	}
	assertOrder(t, sortCopy(in), []string{"alpha", "bravo", "charlie", "root"})
}

// Projection integration: GetInstances() returns CreatedAt order regardless of
// the order rows were added in — a session titled "root" orders like any other
// (#8247).
func TestProjection_GetInstancesSortedOnAdd(t *testing.T) {
	p := NewProjection()
	for _, in := range []*session.Instance{
		inst("delta", tNewest),
		inst("root", tMid),
		inst("alpha", tOldest),
		inst("bravo", tNewer),
	} {
		p.AddInstance(in) // finalizer intentionally not run (no repo/worktree)
	}
	assertOrder(t, p.GetInstances(), []string{"alpha", "root", "bravo", "delta"})
}

// Replacing a row re-sorts it by CreatedAt like any other — a rebuilt session
// titled "root" moves to its newest position rather than pinning (#8247).
func TestProjection_ReplaceResortsByCreatedAt(t *testing.T) {
	p := NewProjection()
	oldRoot := inst("root", tOldest)
	p.AddInstance(oldRoot)
	p.AddInstance(inst("alpha", tMid))
	p.AddInstance(inst("bravo", tNewer))
	assertOrder(t, p.GetInstances(), []string{"root", "alpha", "bravo"})

	// A rebuilt root carries a brand-new (newest) CreatedAt.
	newRoot := inst("root", tNewest)
	if !p.ReplaceInstance(oldRoot, newRoot) {
		t.Fatalf("ReplaceInstance did not find the old root")
	}
	got := p.GetInstances()
	assertOrder(t, got, []string{"alpha", "bravo", "root"})
	if got[2] != newRoot {
		t.Fatalf("root row = %p, want the rebuilt root %p", got[2], newRoot)
	}
}
