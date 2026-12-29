package daemon

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// The four "no session answers to it" refusals (an unknown mail recipient,
// --parent, --report-to, a reparent target) name this project's sessions so
// the caller can see what it meant. In a project with thousands of archived
// sessions the whole roster is a very long reply that lands in an agent's
// context and in every daemon log line that repeats it (#8935), so the list is
// bounded: at most sessionNameHintMax names, then "… and N more".
const (
	// sessionNameHintMax is how many titles a refusal names.
	sessionNameHintMax = 8
	// sessionNameHintTitleRunes bounds each title a refusal names, so very
	// long titles cannot defeat the count bound.
	sessionNameHintTitleRunes = 64
	// sessionNameScoreBytes bounds the strings the edit distance compares:
	// its cost is the product of the two lengths, once per session.
	sessionNameScoreBytes = 64
)

// sessionName is one title a refusal may name, and whether its row is
// archived: live sessions are named before archived ones.
type sessionName struct {
	title    string
	archived bool
}

// projectSessionNames collects repoID's session titles, plus its pending
// creates when withPending. Only the collection runs under m.mu; the archived
// read takes each instance's own lock after m.mu is released, and the ranking
// in sessionNameHint runs with no lock held.
func (m *Manager) projectSessionNames(repoID string, withPending bool) []sessionName {
	type row struct {
		title string
		inst  *session.Instance
	}
	m.mu.Lock()
	rows := make([]row, 0, len(m.instances))
	for key, inst := range m.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID && inst != nil {
			rows = append(rows, row{inst.Title, inst})
		}
	}
	if withPending {
		for key, pending := range m.pendingCreates {
			if rid, _ := splitDaemonInstanceKey(key); rid == repoID {
				rows = append(rows, row{title: pending.Title})
			}
		}
	}
	m.mu.Unlock()
	names := make([]sessionName, len(rows))
	for i, r := range rows {
		names[i] = sessionName{title: r.title, archived: r.inst != nil && r.inst.IsArchived()}
	}
	return names
}

// sessionNameHint is the session list a refusal for the mistyped name typed
// carries. With sessionNameHintMax or fewer sessions it is every title in
// sorted order, as it always was. With more it names the sessionNameHintMax
// likeliest, best first — titles close to typed (within max(2, len/2) edits,
// the rule the config typo suggestion uses), closest first; then live
// sessions before archived ones — and ends "… and N more". An empty project
// yields "".
func sessionNameHint(typed string, names []sessionName) string {
	if len(names) <= sessionNameHintMax {
		titles := make([]string, len(names))
		for i, n := range names {
			titles[i] = boundedTitle(n.title)
		}
		slices.Sort(titles)
		return strings.Join(titles, ", ")
	}
	target := scoreKey(typed)
	threshold := max(2, len(target)/2)
	type ranked struct {
		sessionName
		dist  int
		close bool
	}
	all := make([]ranked, len(names))
	for i, n := range names {
		d := config.EditDistance(target, scoreKey(n.title))
		all[i] = ranked{n, d, d <= threshold}
	}
	slices.SortFunc(all, func(a, b ranked) int {
		if a.close != b.close {
			if a.close {
				return -1
			}
			return 1
		}
		byDist, byLive := cmp.Compare(a.dist, b.dist), cmpLive(a.archived, b.archived)
		if a.close {
			return cmp.Or(byDist, byLive, strings.Compare(a.title, b.title))
		}
		return cmp.Or(byLive, byDist, strings.Compare(a.title, b.title))
	})
	titles := make([]string, sessionNameHintMax)
	for i := range titles {
		titles[i] = boundedTitle(all[i].title)
	}
	return fmt.Sprintf("%s, … and %d more", strings.Join(titles, ", "), len(names)-sessionNameHintMax)
}

// cmpLive orders a live row before an archived one.
func cmpLive(aArchived, bArchived bool) int {
	switch {
	case aArchived == bArchived:
		return 0
	case bArchived:
		return -1
	default:
		return 1
	}
}

// scoreKey is s cut to sessionNameScoreBytes, the part the edit distance
// compares.
func scoreKey(s string) string {
	if len(s) > sessionNameScoreBytes {
		return s[:sessionNameScoreBytes]
	}
	return s
}

// boundedTitle cuts a title to sessionNameHintTitleRunes runes.
func boundedTitle(s string) string {
	if utf8.RuneCountInString(s) <= sessionNameHintTitleRunes {
		return s
	}
	return string([]rune(s)[:sessionNameHintTitleRunes]) + "…"
}
