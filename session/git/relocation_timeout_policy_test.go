package git

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	relocationIdentityTestTimeoutScale = 20
	// relocationIdentityCompletionBound is the bound a bounded flight gets in
	// this test binary unless a test narrows one explicitly. It is generous
	// enough that fixture and completion work — real file locks, journal
	// writes, spawned processes — always meets it on a loaded CI runner, and
	// finite so a flight that genuinely wedges still fails its test instead of
	// hanging the package (#8065).
	relocationIdentityCompletionBound = 30 * time.Second
	// This is a test-infrastructure watchdog, not the functional deadline under
	// test. Keep it independent and generous so a regression reports at the
	// focused assertion instead of consuming the package-level timeout.
	relocationTimeoutObservationBudget = 10 * time.Second
)

// relocationIdentityProductionBound captures the shipped bound before the
// test default below replaces it. Compression always scales against this —
// never against whatever happens to be stored when the helper runs — so a
// compressed bound cannot widen past the shipped two seconds no matter where
// in a test the helper is invoked.
var relocationIdentityProductionBound = relocationIdentityTimeout.Load()

// Bounded flights read relocationIdentityTimeout when they arm their timer.
// The two test shapes need different values: a completion test needs a bound
// its real work always meets, while a bound test needs a bound a deliberate
// stall reaches quickly. One production-sized default cannot serve both, so
// the test binary starts every flight at the completion bound and bound tests
// compress explicitly through the helpers below.
func init() {
	relocationIdentityTimeout.Store(relocationIdentityCompletionBound)
}

// useRelocationIdentityTimeoutForTest preserves a real deadline while giving
// filesystem and scheduler work enough headroom on a contended runner. The
// compressed values still choose the relative test budget; scaling is capped at
// the shipped production value, so tests never weaken the shipped two-second
// bound. Cleanup is registered here to keep restoration independent from a
// later cleanup that calls t.Fatal (#4160).
func useRelocationIdentityTimeoutForTest(t *testing.T, compressed time.Duration) {
	t.Helper()
	previous := relocationIdentityTimeout.Load()
	relocationIdentityTimeout.Store(scaledRelocationIdentityTestTimeout(compressed, relocationIdentityProductionBound))
	t.Cleanup(func() { relocationIdentityTimeout.Store(previous) })
}

// storeRelocationIdentityTimeoutForTest stores an explicit bound for the rest
// of the test, restoring the value in force on entry during cleanup. A test
// uses it to re-widen the bound once the flight it watches time out has
// already armed its timer.
func storeRelocationIdentityTimeoutForTest(t *testing.T, bound time.Duration) {
	t.Helper()
	previous := relocationIdentityTimeout.Load()
	relocationIdentityTimeout.Store(bound)
	t.Cleanup(func() { relocationIdentityTimeout.Store(previous) })
}

// setRelocationIdentityTimeoutForTest stores an explicit bound and returns
// the call that restores it. A seam callback that runs inside a bounded
// operation uses the returned restore with defer so exactly the flights armed
// while the callback runs see the narrowed bound.
func setRelocationIdentityTimeoutForTest(bound time.Duration) func() {
	previous := relocationIdentityTimeout.Load()
	relocationIdentityTimeout.Store(bound)
	return func() { relocationIdentityTimeout.Store(previous) }
}

func scaledRelocationIdentityTestTimeout(compressed, production time.Duration) time.Duration {
	if compressed <= 0 || production <= 0 || compressed > production/relocationIdentityTestTimeoutScale {
		return production
	}
	return compressed * relocationIdentityTestTimeoutScale
}

func TestScaledRelocationIdentityTestTimeout(t *testing.T) {
	const production = 2 * time.Second
	for _, test := range []struct {
		compressed time.Duration
		want       time.Duration
	}{
		{compressed: 25 * time.Millisecond, want: 500 * time.Millisecond},
		{compressed: 50 * time.Millisecond, want: time.Second},
		{compressed: 80 * time.Millisecond, want: 1600 * time.Millisecond},
		{compressed: 100 * time.Millisecond, want: production},
		{compressed: time.Second, want: production},
	} {
		if got := scaledRelocationIdentityTestTimeout(test.compressed, production); got != test.want {
			t.Errorf("scaledRelocationIdentityTestTimeout(%s, %s) = %s, want %s",
				test.compressed, production, got, test.want)
		}
	}
}

// TestRelocationIdentityTimeoutUsesSharedTestPolicy keeps every compressed
// test deadline behind one policy. A new direct assignment would otherwise
// silently restore the 25-100ms wall-clock race that made unrelated CI runs
// fail across both darwin and linux (#4155). The policy helpers in this file
// — the init that installs the completion bound, the compression helper, and
// the two explicit stores — are the only functions allowed to store the
// atomic.
func TestRelocationIdentityTimeoutUsesSharedTestPolicy(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", name, parseErr)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			switch function.Name.Name {
			case "useRelocationIdentityTimeoutForTest",
				"storeRelocationIdentityTimeoutForTest",
				"setRelocationIdentityTimeoutForTest":
				continue
			case "init":
				if name == "relocation_timeout_policy_test.go" {
					continue
				}
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				// relocationIdentityTimeout is an atomic: a bypass is a direct
				// reassignment of the variable or a .Store call on it.
				if call, ok := node.(*ast.CallExpr); ok {
					if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "Store" {
						if identifier, ok := selector.X.(*ast.Ident); ok && identifier.Name == "relocationIdentityTimeout" {
							files[name] = true
						}
					}
					return true
				}
				assignment, ok := node.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, target := range assignment.Lhs {
					identifier, ok := target.(*ast.Ident)
					if ok && identifier.Name == "relocationIdentityTimeout" {
						files[name] = true
					}
				}
				return true
			})
		}
	}
	if len(files) == 0 {
		return
	}
	direct := make([]string, 0, len(files))
	for name := range files {
		direct = append(direct, name)
	}
	sort.Strings(direct)
	t.Fatalf("%d test files bypass the shared relocation timeout policy:\n- %s",
		len(direct), strings.Join(direct, "\n- "))
}
