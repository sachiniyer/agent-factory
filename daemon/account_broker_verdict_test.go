package daemon

import (
	"testing"

	"github.com/sachiniyer/agent-factory/internal/credbroker"
)

// A row shows the broker's verdict only when it needs attention (#8340): a
// healthy or never-looked-at account adds nothing to the row.
func TestBrokerVerdictNote(t *testing.T) {
	for _, tc := range []struct {
		st   credbroker.Status
		want string
	}{
		{credbroker.Status{}, ""},
		{credbroker.Status{State: credbroker.StateOK, Message: "fresh"}, ""},
		{credbroker.Status{State: credbroker.StateRefreshFailed, Message: "the token endpoint did not answer"}, "refresh failed: the token endpoint did not answer"},
		{credbroker.Status{State: credbroker.StateLoginRequired, Message: "log in again with af accounts login claude work"}, "login required: log in again with af accounts login claude work"},
		{credbroker.Status{State: credbroker.StateUnsupported, Message: "refresh unsupported: claude on macOS keeps its login in the Keychain"}, "refresh unsupported: claude on macOS keeps its login in the Keychain"},
	} {
		if got := brokerVerdictNote(tc.st); got != tc.want {
			t.Errorf("brokerVerdictNote(%q, %q) = %q, want %q", tc.st.State, tc.st.Message, got, tc.want)
		}
	}
}
