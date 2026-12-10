package ui

import (
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/stretchr/testify/require"
)

func TestRecoveryNarrowActionWrapsWithinPane(t *testing.T) {
	r := layout.Rect{W: 18, H: 8}
	out := RecoveryScreen(r, "No tasks", "", "Press n to create one.", false)
	requireExactRect(t, out, r, "narrow recovery")
	plain := stripANSI(out)
	require.Contains(t, plain, "No tasks")
	require.Contains(t, plain, "Press n to create")
	require.Contains(t, plain, "one.")
	require.NotContains(t, plain, "╭", "recovery has no card frame")
}

func TestRecoveryLongErrorKeepsNextActionVisible(t *testing.T) {
	truecolor(t)
	r := layout.Rect{W: 40, H: 10}
	action := "Press any key to return to the form."
	out := RecoveryScreen(r, "Cannot create session", strings.Repeat("The daemon refused this request. ", 100), action, true)
	requireExactRect(t, out, r, "long failure at the minimum usable size")
	plain := stripANSI(out)
	require.Contains(t, plain, "Cannot create session")
	require.Contains(t, plain, action, "only raw details may be clipped")
	require.True(t, strings.HasSuffix(strings.TrimSpace(plain), action))
}
