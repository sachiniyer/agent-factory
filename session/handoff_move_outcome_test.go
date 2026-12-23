package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
)

// A carried launch whose work af cannot tell launches nothing (#8714), and
// the rails halt the mover for it whatever on_failure says (#6776 phase 3):
// it needs a person to inspect the session.
func TestCarriedLaunchThatCannotBeToldHaltsTheMover(t *testing.T) {
	restored, _ := requireCarryCommittedAcrossARestart(t, func(path string) {
		appendCarriedTurn(t, path)
		home, err := config.GetConfigDir()
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(home, "instances", handoff.StateFileName)))
	})

	err := restored.AbandonCarriedConversationAfterFailedLaunch("work")
	var unverifiable *CarriedLaunchUnverifiableError
	require.ErrorAs(t, err, &unverifiable)
	action, reason := handoff.ClassifyMoveFailure(err, config.AccountHandoffOnFailureSkip, false)
	require.Equal(t, handoff.MoveHalt, action)
	require.Equal(t, handoff.HaltCarriedLaunchUnverifiable, reason)
}
