package tree

import (
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// killPendingDetail is the rail's line for a kill that has not finished. The way
// out comes before the cause because the line truncates from the right.
func killPendingDetail(k *session.KillPendingData, now time.Time) string {
	detail := k.Summary(now)
	if k.Remedy != "" {
		detail += idleDetailSeparator + k.Remedy
	}
	if k.LastCause != "" {
		detail += idleDetailSeparator + k.LastCause
	}
	return detail
}
