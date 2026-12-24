package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeliverDefaultSummaryIsSharedByEverySurface pins the copies of
// DeliverDefaultSummary that cannot import it (#8685 review, P3): the web
// picker's hint, the agent skill text (through its golden) and the docs. The
// CLI help and af tasks show use the constant itself.
func TestDeliverDefaultSummaryIsSharedByEverySurface(t *testing.T) {
	web := "M" + DeliverDefaultSummary[1:] + "."
	for _, tc := range []struct{ path, want string }{
		{"web/src/task_rules.ts", web},
		{"session/testdata/af_usage_reference.golden", DeliverDefaultSummary},
		{"docs/tasks.md", DeliverDefaultSummary},
	} {
		b, err := os.ReadFile(filepath.Join("..", tc.path))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), tc.want) {
			t.Errorf("%s does not carry the shared default phrase %q", tc.path, tc.want)
		}
	}
}
