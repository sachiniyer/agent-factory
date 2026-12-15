package parity

// Operator-kind parity: the BUCKET a settled row reads as.
//
// The web rail groups a row into its operator vocabulary — attention, working,
// archived, waiting-limit, broken, needs-you — in web/src/status.ts's
// operatorKind, and the arms keyed on `idle_reason` are its only part the TUI
// did not already render: a Ready row whose prompt provably never delivered is
// broken even though its liveness is green, and a limit-blocked reason waits on
// the limit (#8449 TP-3). Both surfaces now read ONE Go table for those arms —
// session.IdleReason.RailKind — so this test is the pin that keeps the mirror
// honest: the reasons each surface maps to "broken" and "waiting-limit" must be
// the same set, verbatim.
//
// Drift here is the quiet kind: the enum-level checks in enum_coverage_test.go
// look at the values a surface OFFERS, not the ones it compares against, and
// the field check sees `idle_reason` arriving on the wire either way. A reason
// added to one side's arms alone would leave the rails disagreeing on the same
// session with every test green — the #1970 failure one level down.

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

// idleReasonConstRe reads the IdleReason enum's string values out of the Go
// const block — the vocabulary the daemon's wire field `idle_reason` carries.
var idleReasonConstRe = regexp.MustCompile(`IdleReason\w+\s+IdleReason\s*=\s*"([^"]*)"`)

// webIdleReasonArmRe finds the `s.idle_reason === "..."` comparisons inside
// operatorKind; each belongs to the if-arm whose `return` follows it.
var webIdleReasonArmRe = regexp.MustCompile(`s\.idle_reason === "([^"]+)"`)
var webReturnKindRe = regexp.MustCompile(`return "([a-z-]+)"`)

// TestWebOperatorKindMirrorsRailKind requires the reasons web's operatorKind
// buckets into each rail kind to be exactly the ones the shared Go table
// assigns — nothing classified on one side and read straight on the other.
func TestWebOperatorKindMirrorsRailKind(t *testing.T) {
	statusPath := filepath.Join(repoRoot(t), "web", "src", "status.ts")
	b, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read %s: %v", statusPath, err)
	}
	src := string(b)

	// Cut operatorKind's body: from its declaration to the first top-level `}`.
	start := regexp.MustCompile(`export function operatorKind\b`).FindStringIndex(src)
	if start == nil {
		t.Fatal("web/src/status.ts no longer declares operatorKind — the rail's operator grouping moved, so this pin has nothing to check. Repoint it at the new classifier.")
	}
	end := regexp.MustCompile(`\n\}\n`).FindStringIndex(src[start[0]:])
	if end == nil {
		t.Fatal("operatorKind's body never closes — the parse is blind; fix the cut rather than the check.")
	}
	body := src[start[0] : start[0]+end[0]]

	// Group the web's idle-reason arms by the kind they return.
	web := map[string]map[string]bool{}
	for _, m := range webIdleReasonArmRe.FindAllStringSubmatchIndex(body, -1) {
		reason := body[m[2]:m[3]]
		next := webReturnKindRe.FindStringSubmatch(body[m[1]:])
		if next == nil {
			t.Fatalf("operatorKind compares idle_reason to %q in an arm with no following `return \"kind\"` — the arm shape changed, so this parse is blind", reason)
		}
		if web[next[1]] == nil {
			web[next[1]] = map[string]bool{}
		}
		web[next[1]][reason] = true
	}
	if len(web) == 0 {
		t.Fatal("operatorKind makes no idle_reason comparisons at all — either its arms lost the classification this check pins, or the parse went blind. Fix webIdleReasonArmRe rather than accepting an empty mirror.")
	}

	// The Go table's sets, classified by the real code — never by re-reading
	// the method's arms as text, which would pin a parser rather than behaviour.
	goSrc, err := os.ReadFile(filepath.Join(repoRoot(t), "session", "idle_reason.go"))
	if err != nil {
		t.Fatal(err)
	}
	consts := idleReasonConstRe.FindAllStringSubmatch(string(goSrc), -1)
	if len(consts) < 6 {
		t.Fatalf("found only %d IdleReason consts in session/idle_reason.go — the enum parse is blind", len(consts))
	}
	goSets := map[string]map[string]bool{}
	for _, m := range consts {
		kind := string(session.IdleReason(m[1]).RailKind())
		if kind == "" {
			continue
		}
		if goSets[kind] == nil {
			goSets[kind] = map[string]bool{}
		}
		goSets[kind][m[1]] = true
	}
	for _, kind := range []string{string(session.RailKindBroken), string(session.RailKindWaitingLimit)} {
		if len(goSets[kind]) == 0 {
			t.Fatalf("session.IdleReason.RailKind classifies nothing as %q — the table and this pin drifted together", kind)
		}
	}

	for kind, goReasons := range goSets {
		got := sortedKeys(web[kind])
		want := sortedKeys(goReasons)
		if len(got) != len(want) {
			t.Errorf("operatorKind's %q arm covers %v, the shared rail table covers %v — a reason re-buckets a row on one surface only", kind, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("operatorKind's %q arm covers %v, the shared rail table covers %v — a reason re-buckets a row on one surface only", kind, got, want)
				break
			}
		}
	}
	for kind := range web {
		if _, ok := goSets[kind]; !ok {
			t.Errorf("operatorKind buckets idle reasons into %q, a rail kind session.RailKind does not define: %v — the shared table and the mirror must grow together", kind, sortedKeys(web[kind]))
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
