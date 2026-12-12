package ui

import (
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// teardownFallback is what a tab shows for a session that is going away, "" for
// one that is not. A kill whose attempts fail says so, with the whole cause and
// way out that the rail's single line truncates (#8381).
func teardownFallback(instance *session.Instance) string {
	const tearingDown = "Tearing down session…"
	if instance.IsTearingDown() {
		return tearingDown
	}
	pending := instance.KillPendingSnapshot()
	if pending == nil {
		return ""
	}
	if pending.Failures == 0 {
		return tearingDown
	}
	lines := []string{capitalize(pending.Summary(time.Now()))}
	if pending.Remedy != "" {
		lines = append(lines, capitalize(pending.Remedy)+".")
	}
	if pending.LastCause != "" {
		lines = append(lines, "Last failure: "+pending.LastCause)
	}
	return strings.Join(lines, "\n\n")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
