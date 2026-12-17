package ui

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/proposal"
)

func TestProposalPickerRowsUnattached(t *testing.T) {
	rows := []proposal.Summary{
		{Slug: "auth-rework", Docs: []string{"goals", "api"}, AttachedSessions: []string{"other"}},
		{Slug: "cache", Docs: []string{"goals"}},
	}
	items, picks := ProposalPickerRows(rows, "mine", "id-1")
	want := []string{"New proposal…", "auth-rework · 2 docs · other", "cache · 1 doc"}
	if strings.Join(items, "|") != strings.Join(want, "|") {
		t.Fatalf("items = %q, want %q", items, want)
	}
	if picks[0].Kind != ProposalPickStart || picks[1] != (ProposalPick{Kind: ProposalPickAttach, Slug: "auth-rework"}) ||
		picks[2] != (ProposalPick{Kind: ProposalPickAttach, Slug: "cache"}) {
		t.Fatalf("picks = %+v", picks)
	}
}

func TestProposalPickerRowsAttachedOffersDetachAndMarksCurrent(t *testing.T) {
	rows := []proposal.Summary{
		{Slug: "auth-rework", Docs: []string{"goals"}, AttachedSessions: []string{"mine", "other"}},
		// The daemon names a session it no longer knows by id; that still counts.
		{Slug: "cache", Docs: nil, AttachedSessions: []string{"id-1"}},
		{Slug: "free"},
	}
	items, picks := ProposalPickerRows(rows, "mine", "id-1")
	want := []string{
		"New proposal…",
		"Detach from “auth-rework”, “cache”",
		"auth-rework · 1 doc · mine, other · attached",
		"cache · 0 docs · id-1 · attached",
		"free · 0 docs",
	}
	if strings.Join(items, "|") != strings.Join(want, "|") {
		t.Fatalf("items = %q, want %q", items, want)
	}
	if len(picks) != len(items) {
		t.Fatalf("%d picks for %d items", len(picks), len(items))
	}
	if picks[1].Kind != ProposalPickDetach || picks[2].Kind != ProposalPickCurrent || picks[3].Kind != ProposalPickCurrent || picks[4].Kind != ProposalPickAttach {
		t.Fatalf("picks = %+v", picks)
	}
}

func TestProposalPickerRowsEmpty(t *testing.T) {
	items, picks := ProposalPickerRows(nil, "mine", "id-1")
	if len(items) != 1 || items[0] != ProposalNewLabel || picks[0].Kind != ProposalPickStart {
		t.Fatalf("items = %q picks = %+v", items, picks)
	}
}

func TestProposalPickerTitle(t *testing.T) {
	if got := ProposalPickerTitle("mine", false); got != "Proposal · mine" {
		t.Fatalf("got %q", got)
	}
	if got := ProposalPickerTitle("mine", true); got != "Proposal · mine · another moves the session" {
		t.Fatalf("got %q", got)
	}
}

func TestProposalOutcome(t *testing.T) {
	cases := []struct {
		name string
		s    proposal.Summary
		want string
		warn bool
	}{
		{"clean", proposal.Summary{Slug: "p", RulesDelivery: "delivered"}, "Attached · 'mine' on proposal p", false},
		{"tab error", proposal.Summary{Slug: "p", RulesDelivery: "delivered", TabError: "boom"},
			"Attached · 'mine' on proposal p — the Docs tab did not open: boom", true},
		{"held default", proposal.Summary{Slug: "p", RulesDelivery: "held"},
			"Attached · 'mine' on proposal p — the working rules are still owed to the agent: its pane cannot take them yet", true},
		{"failed reason", proposal.Summary{Slug: "p", RulesDelivery: "failed", RulesError: "gone"},
			"Attached · 'mine' on proposal p — the working rules could not reach the agent: gone", true},
		{"unconfirmed", proposal.Summary{Slug: "p", RulesDelivery: "unconfirmed"},
			"Attached · 'mine' on proposal p — the working rules were sent to the agent but its pane did not confirm them — they may still have landed", true},
		{"old daemon", proposal.Summary{Slug: "p"},
			`Attached · 'mine' on proposal p — the agent was not briefed — this daemon predates rules delivery; run "af proposal attach" inside the session to show it the rules`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, warn := ProposalOutcome("Attached", "mine", c.s)
			if got != c.want || warn != c.warn {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, warn, c.want, c.warn)
			}
		})
	}
}

func TestProposalDetachOutcome(t *testing.T) {
	if got := ProposalDetachOutcome("mine", proposal.DetachResult{Slug: "p", Detached: true}); got != "Detached 'mine' from proposal p" {
		t.Fatalf("got %q", got)
	}
	if got := ProposalDetachOutcome("mine", proposal.DetachResult{}); got != "Session 'mine' was not attached to a proposal" {
		t.Fatalf("got %q", got)
	}
	if got := ProposalDetachOutcome("mine", proposal.DetachResult{Detached: true}); got != "Detached 'mine' from its proposal" {
		t.Fatalf("got %q", got)
	}
}
