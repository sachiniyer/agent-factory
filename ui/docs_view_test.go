package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/proposal"
)

func docRefs(names ...string) []proposal.DocRef {
	out := make([]proposal.DocRef, len(names))
	for i, n := range names {
		out[i] = proposal.DocRef{Name: n, File: n + ".md"}
	}
	return out
}

func docsKey(s string) tea.KeyMsg {
	switch s {
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "end":
		return tea.KeyMsg{Type: tea.KeyEnd}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func TestOrderDocsTemplateOrderThenName(t *testing.T) {
	got := OrderDocs(docRefs("zeta", "future", "api", "alpha", "goals", "steps"))
	var names []string
	for _, d := range got {
		names = append(names, d.Name)
	}
	if strings.Join(names, ",") != "goals,api,steps,future,alpha,zeta" {
		t.Fatalf("order = %v", names)
	}
}

func TestDocsViewLoadsAndSwitchesDocs(t *testing.T) {
	v := NewDocsView("auth")
	v.SetSize(60, 12)
	if !strings.Contains(xansi.Strip(v.String()), "Loading…") {
		t.Fatalf("before the proposal loads: %q", xansi.Strip(v.String()))
	}
	v.SetProposal(proposal.Detail{Slug: "auth", Docs: docRefs("api", "goals"), OpenQuestions: 2})
	if v.Current() != "goals.md" || !v.NeedsCurrent() {
		t.Fatalf("current = %q needs = %v", v.Current(), v.NeedsCurrent())
	}
	v.SetDoc("goals.md", "# Goals\n\nShip it.")
	out := xansi.Strip(v.String())
	for _, want := range []string{"Proposal · auth · 2 open questions · read-only", "goals · api", "Goals", "Ship it.", "←/→ doc · ↑/↓ scroll · r reload · esc close"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if k := v.HandleKey(docsKey("right")); k.Load != "api.md" || v.Current() != "api.md" {
		t.Fatalf("right → %+v current %q", k, v.Current())
	}
	if k := v.HandleKey(docsKey("left")); k.Load != "" || v.Current() != "goals.md" {
		t.Fatalf("left back to a loaded doc → %+v", k)
	}
	if k := v.HandleKey(docsKey("left")); k.Load != "api.md" {
		t.Fatalf("left wraps to the last doc → %+v", k)
	}
	v.SetDocError("api.md", errString("gone"))
	if !strings.Contains(xansi.Strip(v.String()), "Could not read api.md: gone") {
		t.Fatalf("doc error not shown:\n%s", xansi.Strip(v.String()))
	}
	if !v.HandleKey(docsKey("esc")).Close || !v.HandleKey(docsKey("q")).Close {
		t.Fatal("esc and q close")
	}
	if !v.HandleKey(docsKey("r")).Reload {
		t.Fatal("r reloads")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestDocsViewScrollsAndFitsItsSize(t *testing.T) {
	v := NewDocsView("auth")
	v.SetSize(40, 10)
	v.SetProposal(proposal.Detail{Docs: docRefs("goals")})
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		b.WriteString("- item " + string(rune('a'+i%26)) + "\n")
	}
	v.SetDoc("goals.md", b.String())
	lines := strings.Split(v.String(), "\n")
	if len(lines) != 10 {
		t.Fatalf("%d lines, want 10", len(lines))
	}
	for _, l := range lines {
		if xansi.StringWidth(l) > 40 {
			t.Fatalf("line %q wider than 40", xansi.Strip(l))
		}
	}
	if !strings.Contains(xansi.Strip(lines[len(lines)-1]), "1–6 of 30") {
		t.Fatalf("hint = %q", xansi.Strip(lines[len(lines)-1]))
	}
	v.HandleKey(docsKey("down"))
	if !strings.Contains(xansi.Strip(v.String()), "2–7 of 30") {
		t.Fatal("down scrolls one line")
	}
	v.HandleKey(docsKey("end"))
	if !strings.Contains(xansi.Strip(v.String()), "25–30 of 30") {
		t.Fatalf("end scrolls to the bottom:\n%s", xansi.Strip(v.String()))
	}
	v.HandleKey(docsKey("g"))
	if !strings.Contains(xansi.Strip(v.String()), "1–6 of 30") {
		t.Fatal("g returns to the top")
	}
}

func TestDocsViewReloadKeepsTheCurrentDoc(t *testing.T) {
	v := NewDocsView("auth")
	v.SetSize(60, 12)
	v.SetProposal(proposal.Detail{Docs: docRefs("goals", "api")})
	v.SetDoc("goals.md", "x")
	v.HandleKey(docsKey("right"))
	v.SetProposal(proposal.Detail{Docs: docRefs("goals", "api", "risks")})
	if v.Current() != "api.md" || !v.NeedsCurrent() {
		t.Fatalf("after reload: current %q needs %v", v.Current(), v.NeedsCurrent())
	}
	v.SetDoc("gone.md", "stale")
	if _, ok := v.texts["gone.md"]; ok {
		t.Fatal("a reply for a doc the view does not list is dropped")
	}
}

func TestDocsViewStripWindowsAroundTheCurrentDoc(t *testing.T) {
	v := NewDocsView("auth")
	v.SetSize(24, 10)
	v.SetProposal(proposal.Detail{Docs: docRefs("goals", "technical", "api", "ui", "steps", "future")})
	for range 3 {
		v.HandleKey(docsKey("right"))
	}
	strip := xansi.Strip(v.strip())
	if !strings.Contains(strip, "ui") || xansi.StringWidth(strip) > 24 || !strings.Contains(strip, "…") {
		t.Fatalf("strip = %q", strip)
	}
}
