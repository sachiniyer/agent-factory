package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sachiniyer/agent-factory/proposal"
)

// The TUI's proposal picker (#8449 TP-8): the rows the `p` key lists, and the
// words its outcome reports. It is the web's Proposal modal
// (web/src/proposal_modal.ts) as a selection list: a "New proposal…" row that
// starts one, a Detach row while the session is attached, and one row per
// proposal of the project that attaches the session to it. Pure, so the app
// layer only wires it to the daemon.

// ProposalPickKind is what choosing a picker row does.
type ProposalPickKind int

const (
	// ProposalPickStart asks for a name, then starts a proposal.
	ProposalPickStart ProposalPickKind = iota
	// ProposalPickDetach drops the session's attachment.
	ProposalPickDetach
	// ProposalPickAttach attaches the session to Slug.
	ProposalPickAttach
	// ProposalPickCurrent is the proposal the session is already attached to;
	// choosing it changes nothing.
	ProposalPickCurrent
)

// ProposalPick is one picker row's action.
type ProposalPick struct {
	Kind ProposalPickKind
	Slug string
}

// ProposalNewLabel is the first row of the picker.
const ProposalNewLabel = "New proposal…"

// ProposalAttached returns the slugs of the proposals the session is attached
// to. The daemon names attached sessions by title, falling back to the id for
// one it no longer knows, so both match — the web modal's reconcile rule.
func ProposalAttached(rows []proposal.Summary, sessionTitle, sessionID string) []string {
	var out []string
	for _, r := range rows {
		if attachedTo(r, sessionTitle, sessionID) {
			out = append(out, r.Slug)
		}
	}
	return out
}

func attachedTo(r proposal.Summary, sessionTitle, sessionID string) bool {
	return (sessionTitle != "" && slices.Contains(r.AttachedSessions, sessionTitle)) ||
		(sessionID != "" && slices.Contains(r.AttachedSessions, sessionID))
}

// ProposalPickerRows builds the picker's rows and the action behind each, in
// the same order. rows is ListProposals' reply, newest edit first.
func ProposalPickerRows(rows []proposal.Summary, sessionTitle, sessionID string) ([]string, []ProposalPick) {
	items := []string{ProposalNewLabel}
	picks := []ProposalPick{{Kind: ProposalPickStart}}
	if attached := ProposalAttached(rows, sessionTitle, sessionID); len(attached) > 0 {
		items = append(items, "Detach from "+quoteSlugs(attached))
		picks = append(picks, ProposalPick{Kind: ProposalPickDetach})
	}
	for _, r := range rows {
		items = append(items, proposalRowLabel(r, attachedTo(r, sessionTitle, sessionID)))
		kind := ProposalPickAttach
		if attachedTo(r, sessionTitle, sessionID) {
			kind = ProposalPickCurrent
		}
		picks = append(picks, ProposalPick{Kind: kind, Slug: r.Slug})
	}
	return items, picks
}

// proposalRowLabel is one proposal's row: its name, its doc count, the
// sessions attached to it, and whether this session is one of them — the web
// modal's row meta.
func proposalRowLabel(r proposal.Summary, current bool) string {
	parts := []string{r.Slug, pluralDocs(len(r.Docs))}
	if len(r.AttachedSessions) > 0 {
		parts = append(parts, strings.Join(r.AttachedSessions, ", "))
	}
	if current {
		parts = append(parts, "attached")
	}
	return strings.Join(parts, " · ")
}

func pluralDocs(n int) string {
	if n == 1 {
		return "1 doc"
	}
	return fmt.Sprintf("%d docs", n)
}

func quoteSlugs(slugs []string) string {
	quoted := make([]string, len(slugs))
	for i, s := range slugs {
		quoted[i] = "“" + s + "”"
	}
	return strings.Join(quoted, ", ")
}

// ProposalPickerTitle is the picker's title. An attached session's title says
// that starting or attaching elsewhere moves it, as the web modal's hint does.
func ProposalPickerTitle(sessionTitle string, attached bool) string {
	title := "Proposal · " + sessionTitle
	if attached {
		title += " · another moves the session"
	}
	return title
}

// ProposalOutcome words a start or attach reply for the status line. verb is
// "Proposal started" or "Attached". Anything short of a clean outcome — a Docs
// tab that did not open, or working rules that did not reach the agent — is
// named, never implied: the web's attachNote, in the TUI's words.
func ProposalOutcome(verb, sessionTitle string, s proposal.Summary) (msg string, warn bool) {
	head := fmt.Sprintf("%s · '%s' on proposal %s", verb, sessionTitle, s.Slug)
	var notes []string
	if s.TabError != "" {
		notes = append(notes, "the Docs tab did not open: "+s.TabError)
	}
	switch s.RulesDelivery {
	case "delivered":
	case "unconfirmed":
		notes = append(notes, "the working rules were sent to the agent but its pane did not confirm them — they may still have landed")
	case "held":
		notes = append(notes, "the working rules are still owed to the agent: "+orDefault(s.RulesError, "its pane cannot take them yet"))
	case "failed":
		notes = append(notes, "the working rules could not reach the agent: "+orDefault(s.RulesError, "delivery failed"))
	default:
		notes = append(notes, `the agent was not briefed — this daemon predates rules delivery; run "af proposal attach" inside the session to show it the rules`)
	}
	if len(notes) == 0 {
		return head, false
	}
	return head + " — " + strings.Join(notes, "; "), true
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ProposalDetachOutcome words a detach reply for the status line.
func ProposalDetachOutcome(sessionTitle string, r proposal.DetachResult) string {
	if !r.Detached {
		return fmt.Sprintf("Session '%s' was not attached to a proposal", sessionTitle)
	}
	if r.Slug == "" {
		// A damaged attachment record is dropped without a name to report.
		return fmt.Sprintf("Detached '%s' from its proposal", sessionTitle)
	}
	return fmt.Sprintf("Detached '%s' from proposal %s", sessionTitle, r.Slug)
}
