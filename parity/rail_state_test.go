package parity

// Rail-filter parity (#8449 TP-2): the states the rail's status filter lists,
// in what order, under which words. The web's filter menu reads FILTER_KINDS
// (web/src/filter.ts) and labels each from OPERATOR_KIND_LABELS
// (web/src/status.ts); the TUI's overlay reads tree.RailStates and
// RailState.Label. The two lists must stay one list — a state the web filters
// that the TUI cannot, or the same state under two names, is the drift this
// pins.

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/sachiniyer/agent-factory/ui/tree"
)

var (
	webFilterKindsRe = regexp.MustCompile(`export const FILTER_KINDS[^=]*=\s*\[([^\]]*)\]`)
	webQuotedRe      = regexp.MustCompile(`"([^"]+)"`)
	webKindLabelsRe  = regexp.MustCompile(`(?s)export const OPERATOR_KIND_LABELS[^=]*=\s*\{(.*?)\};`)
	webLabelEntryRe  = regexp.MustCompile(`"?([a-z-]+)"?\s*:\s*"([^"]*)"`)
)

func TestRailStatesMirrorWebFilterKinds(t *testing.T) {
	root := repoRoot(t)
	filterSrc, err := os.ReadFile(filepath.Join(root, "web", "src", "filter.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statusSrc, err := os.ReadFile(filepath.Join(root, "web", "src", "status.ts"))
	if err != nil {
		t.Fatal(err)
	}

	m := webFilterKindsRe.FindSubmatch(filterSrc)
	if m == nil {
		t.Fatal("web/src/filter.ts no longer declares FILTER_KINDS as an array literal — the parse is blind; repoint it rather than dropping the pin")
	}
	var web []string
	for _, q := range webQuotedRe.FindAllSubmatch(m[1], -1) {
		web = append(web, string(q[1]))
	}

	lm := webKindLabelsRe.FindSubmatch(statusSrc)
	if lm == nil {
		t.Fatal("web/src/status.ts no longer declares OPERATOR_KIND_LABELS — the parse is blind")
	}
	labels := map[string]string{}
	for _, e := range webLabelEntryRe.FindAllSubmatch(lm[1], -1) {
		labels[string(e[1])] = string(e[2])
	}

	goStates := tree.RailStates()
	if len(goStates) != len(web) {
		t.Fatalf("TUI rail states %v, web FILTER_KINDS %v: the lists differ in length", goStates, web)
	}
	for i, k := range goStates {
		if string(k) != web[i] {
			t.Errorf("rail state %d: TUI %q, web %q — same list, same order", i, k, web[i])
		}
		if want, ok := labels[web[i]]; !ok {
			t.Errorf("OPERATOR_KIND_LABELS has no entry for %q", web[i])
		} else if k.Label() != want {
			t.Errorf("rail state %q: TUI label %q, web label %q", k, k.Label(), want)
		}
	}
}
