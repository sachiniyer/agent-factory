package ui

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

func TestDocsTabPlaceholderNamesTheViewAndTheEditor(t *testing.T) {
	got, ok := tabPlaceholder(&session.Tab{Kind: session.TabKindDocs, Proposal: "auth"}, WebUIHint{URL: "http://127.0.0.1:8443"})
	if !ok {
		t.Fatal("a Docs tab has a placeholder")
	}
	for _, want := range []string{"Proposal auth · ↵ reads its docs here.", "Edit them in the web UI at http://127.0.0.1:8443", "af proposal path auth"} {
		if !strings.Contains(got, want) {
			t.Fatalf("placeholder %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "web only") {
		t.Fatalf("the Docs tab is no longer web only: %q", got)
	}
}
