package daemon

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNeedsYouCount_MatchesTheApp runs the cases web/src/needs_you.test.ts
// runs through the app's own hasAttention: the badge and the app agree.
func TestNeedsYouCount_MatchesTheApp(t *testing.T) {
	raw, err := os.ReadFile("testdata/needs_you.json")
	require.NoError(t, err)
	var fx struct {
		Cases []struct {
			Name      string             `json:"name"`
			Sessions  []needsYouRow      `json:"sessions"`
			Questions []needsYouQuestion `json:"questions"`
			Want      int                `json:"want"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.NotEmpty(t, fx.Cases)
	for _, c := range fx.Cases {
		require.Equal(t, c.Want, needsYouCount(c.Sessions, c.Questions), c.Name)
	}
}
