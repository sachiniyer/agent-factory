package daemon

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// namesFrom builds live sessionNames from titles.
func namesFrom(titles ...string) []sessionName {
	out := make([]sessionName, len(titles))
	for i, title := range titles {
		out[i] = sessionName{title: title}
	}
	return out
}

// numbered is n live sessions titled prefix-0000 … prefix-(n-1).
func numbered(prefix string, n int) []sessionName {
	out := make([]sessionName, n)
	for i := range out {
		out[i] = sessionName{title: fmt.Sprintf("%s-%04d", prefix, i)}
	}
	return out
}

// hintTitles splits a hint back into the titles it names, dropping the
// "… and N more" tail.
func hintTitles(hint string) []string {
	hint, _, _ = strings.Cut(hint, ", … and ")
	if hint == "" {
		return nil
	}
	return strings.Split(hint, ", ")
}

// TestSessionNameHint pins #8935: the list a no-such-session refusal carries
// names at most sessionNameHintMax sessions, likeliest first, and is the same
// sorted join as before for a small project.
func TestSessionNameHint(t *testing.T) {
	long := strings.Repeat("x", 10_000)
	archived := func(names []sessionName) []sessionName {
		for i := range names {
			names[i].archived = true
		}
		return names
	}
	tests := []struct {
		name  string
		typed string
		names []sessionName
		// want is the exact hint; when empty, the checks below apply.
		want      string
		wantFirst []string
		wantMore  int
		maxBytes  int
	}{
		{name: "empty", typed: "ghost", names: nil, want: ""},
		{name: "few stay a sorted join", typed: "ghost", names: namesFrom("c", "a", "b"), want: "a, b, c"},
		{
			name: "eight stay a sorted join", typed: "ghost",
			names: numbered("s", 8),
			want:  "s-0000, s-0001, s-0002, s-0003, s-0004, s-0005, s-0006, s-0007",
		},
		{name: "many are bounded", typed: "ghost", names: numbered("s", 1000), wantMore: 992, maxBytes: 200},
		{
			name: "long titles are bounded", typed: long,
			names:    append(numbered(long, 1000), namesFrom(long)...),
			wantMore: 993, maxBytes: sessionNameHintMax*(sessionNameHintTitleRunes+len("…, ")) + 40,
		},
		{
			name: "few long titles are bounded", typed: "ghost",
			names:    namesFrom(long, long+"y"),
			maxBytes: 2*(sessionNameHintTitleRunes+len("…, ")) + 10,
		},
		{
			name: "close match first", typed: "fix-auht",
			names:     append(numbered("s", 100), sessionName{title: "fix-auth", archived: true}),
			wantFirst: []string{"fix-auth"}, wantMore: 93,
		},
		{
			name: "live before archived", typed: "qqqqqqqqqqqqqqqq",
			names:     append(archived(numbered("a", 50)), namesFrom("zz-live-1", "zz-live-2")...),
			wantFirst: []string{"zz-live-1", "zz-live-2"}, wantMore: 44,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionNameHint(tc.typed, tc.names)
			if tc.want != "" || len(tc.names) == 0 {
				assert.Equal(t, tc.want, got)
				return
			}
			titles := hintTitles(got)
			assert.LessOrEqual(t, len(titles), sessionNameHintMax)
			if tc.wantMore > 0 {
				assert.Len(t, titles, sessionNameHintMax)
				assert.True(t, strings.HasSuffix(got, fmt.Sprintf(", … and %d more", tc.wantMore)), got)
			} else {
				assert.NotContains(t, got, "more")
			}
			if len(tc.wantFirst) > 0 && len(titles) >= len(tc.wantFirst) {
				assert.Equal(t, tc.wantFirst, titles[:len(tc.wantFirst)])
			}
			if tc.maxBytes > 0 {
				assert.LessOrEqual(t, len(got), tc.maxBytes)
			}
		})
	}
}

// TestNoSuchSessionRefusalsAreBoundedWithManySessions drives each of the four
// refusals (#8935) — the unknown mail recipient, --parent, --report-to and the
// reparent target — against a project of 1,000 sessions: each names
// sessionNameHintMax of them and the count of the rest, and keeps its lead and
// the pointer to `af sessions list`.
func TestNoSuchSessionRefusalsAreBoundedWithManySessions(t *testing.T) {
	shortAFHome(t)
	const repoID = "0123456789ab"
	m := newBareManagerForSweep()
	for i := range 1000 {
		title := fmt.Sprintf("session-%04d", i)
		m.instances[daemonInstanceKey(repoID, title)] = &session.Instance{Title: title}
	}
	repo := &config.RepoContext{Root: t.TempDir(), IdentityRoot: t.TempDir(), ID: repoID}

	_, mailErr := (&controlServer{manager: m}).expandMailAddress("ghost", repoID)
	_, reparentErr := m.resolveReparentTarget(ReparentSessionRequest{Parent: "ghost"}, repoID, "moved-id", "moved", false)
	refusals := map[string]struct {
		err  error
		lead string
	}{
		"mail":      {mailErr, MailUnknownRecipientLead},
		"parent":    {m.createParentMiss(CreateSessionRequest{Parent: "ghost"}, repo), CreateParentMissLead},
		"report-to": {m.validateCreateReportTo("ghost", repoID), CreateReportToLead},
		"reparent":  {reparentErr, ReparentMissLead},
	}
	for name, r := range refusals {
		t.Run(name, func(t *testing.T) {
			require.Error(t, r.err)
			msg := r.err.Error()
			assert.True(t, strings.HasPrefix(msg, r.lead), msg)
			assert.Contains(t, msg, "Sessions in this project: ")
			assert.Contains(t, msg, ", … and 992 more. Run `af sessions list` to see the fleet.")
			assert.Equal(t, sessionNameHintMax, strings.Count(msg, "session-"), msg)
			assert.Less(t, len(msg), 500, msg)
		})
	}
}
