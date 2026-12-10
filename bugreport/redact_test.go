package bugreport

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
)

// Tests for the redactor's session-name registration (redact.go's noteSession
// and the scrub paths it feeds) — split out of bugreport_test.go, which sits
// at the file-length limit (#1145).

// A report_to of "root" is a session title like any other since the root agent
// was removed (#8250): noteSession must register it for scrubbing instead of
// exempting it as a reserved literal, or the target's user-chosen title leaks
// through the log tail (#8260). "human" stays exempt — it is never a title.
func TestNoteSessionRegistersReportToRootAsTitle(t *testing.T) {
	r := &redactor{}
	r.noteSession(&session.InstanceData{
		Title:    "worker-1",
		ReportTo: "root",
	})
	out := r.scrubLog(`dispatch finished; reported to root`)
	if strings.Contains(out, "to root") {
		t.Errorf("report_to title \"root\" leaked through log scrub:\n%s", out)
	}
	if strings.Contains(out, "worker-1") {
		t.Errorf("session title leaked through log scrub:\n%s", out)
	}

	// The reserved literal "human" is never user-authored — a report_to of
	// "human" must NOT register it, or every occurrence of the word in the log
	// would be over-redacted.
	r2 := &redactor{}
	r2.noteSession(&session.InstanceData{
		Title:    "worker-1",
		ReportTo: "human",
	})
	out2 := r2.scrubLog(`dispatch finished; reported to human`)
	if !strings.Contains(out2, "human") {
		t.Errorf("the reserved literal \"human\" must not be scrubbed:\n%s", out2)
	}
}
