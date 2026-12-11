package credbroker

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// claude's copy loses every refresh token — the login's and each MCP server's —
// and keeps everything else, numbers exact.
func TestAccessOnly_ClaudeDropsEveryRefreshToken(t *testing.T) {
	in := claudeCredentialJSON("SECRET-access", "SECRET-refresh", time.UnixMilli(1893456000123))
	out, err := AccessOnly(Claude, in)
	require.NoError(t, err)
	require.NotContains(t, string(out), "SECRET-refresh")
	require.NotContains(t, string(out), "SECRET-mcp-refresh")
	require.NotContains(t, strings.ToLower(string(out)), "refreshtoken")

	doc := decodeJSON(t, out)
	oauth := doc["claudeAiOauth"].(map[string]any)
	require.Equal(t, "SECRET-access", oauth["accessToken"])
	require.NotContains(t, oauth, "refreshToken")
	require.Contains(t, string(out), `"expiresAt":1893456000123`, "numbers survive exactly")
	require.Equal(t, "max", oauth["subscriptionType"])
	require.Contains(t, doc, "futureField")
	mcp := doc["mcpOAuth"].(map[string]any)["linear|abc"].(map[string]any)
	require.Equal(t, "SECRET-mcp-access", mcp["accessToken"])
	require.NotContains(t, mcp, "refreshToken")
	require.Contains(t, mcp, "expiresAt", "only the refresh token goes")

	again, err := AccessOnly(Claude, in)
	require.NoError(t, err)
	require.Equal(t, out, again, "deterministic: the digest of the copy is a stable baseline")
	twice, err := AccessOnly(Claude, out)
	require.NoError(t, err)
	require.Equal(t, out, twice, "idempotent")
}

// codex's TokenData requires the key, so it is blanked rather than removed.
func TestAccessOnly_CodexBlanksTheRefreshToken(t *testing.T) {
	access := fakeJWT(time.Now().Add(time.Hour), "a")
	in := codexCredentialJSON(access, "SECRET-refresh", nil)
	out, err := AccessOnly(Codex, in)
	require.NoError(t, err)
	require.NotContains(t, string(out), "SECRET-refresh")
	tokens := decodeJSON(t, out)["tokens"].(map[string]any)
	require.Contains(t, tokens, "refresh_token")
	require.Equal(t, "", tokens["refresh_token"])
	require.Equal(t, access, tokens["access_token"])
	require.Equal(t, "acct-1234", tokens["account_id"])
	require.Contains(t, string(out), "last_refresh", "a field that only mentions a refresh is kept")
}

// Refresh tokens are found wherever they sit and however they are spelled.
func TestAccessOnly_StripsAtAnyDepthAndSpelling(t *testing.T) {
	in := []byte(`{"claudeAiOauth":{"accessToken":"SECRET-a","refreshToken":"SECRET-1"},` +
		`"list":[{"refresh_token":"SECRET-2"},{"deep":{"RefreshToken":"SECRET-3"}}],"refreshTokenExpiresAt":5}`)
	out, err := AccessOnly(Claude, in)
	require.NoError(t, err)
	for _, s := range []string{"SECRET-1", "SECRET-2", "SECRET-3"} {
		require.NotContains(t, string(out), s)
	}
	require.Contains(t, string(out), "refreshTokenExpiresAt", "a key that is not a token stays")
}

// Anything it cannot reduce is refused, and the refusal never echoes a value.
func TestAccessOnly_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		agent string
		in    string
	}{
		"not json":            {Claude, `SECRET-garbage`},
		"not an object":       {Claude, `["SECRET-a"]`},
		"claude without auth": {Claude, `{"mcpOAuth":{"x":{"refreshToken":"SECRET-r"}}}`},
		"claude no access":    {Claude, `{"claudeAiOauth":{"refreshToken":"SECRET-r"}}`},
		"claude empty access": {Claude, `{"claudeAiOauth":{"accessToken":"","refreshToken":"SECRET-r"}}`},
		"trailing data":       {Codex, `{"tokens":{}} SECRET-x`},
		"gemini is not ours":  {"gemini", `{"refresh_token":"SECRET-r"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := AccessOnly(tc.agent, []byte(tc.in))
			require.Error(t, err)
			require.Nil(t, out)
			require.NotContains(t, err.Error(), "SECRET-")
		})
	}
}

// A refresh-token value the strip cannot blank — one that is not a string —
// is still a refusal, never a copy that carries it.
func TestAccessOnly_RefusesAResultThatStillCarriesAToken(t *testing.T) {
	out, err := AccessOnly(Codex, []byte(`{"tokens":{"access_token":"SECRET-a","refresh_token":"SECRET-r"}}`))
	require.NoError(t, err)
	require.False(t, bytes.Contains(out, []byte("SECRET-r")))
	require.Empty(t, refreshTokenPath(decodeJSON(t, out), ""))
	require.Equal(t, "tokens.refresh_token", refreshTokenPath(map[string]any{"tokens": map[string]any{"refresh_token": 7}}, ""))
	require.Equal(t, "a[0].refreshToken", refreshTokenPath(map[string]any{"a": []any{map[string]any{"refreshToken": "x"}}}, ""))
}

func TestShared_IsOneBrokerPerHome(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	require.Same(t, Shared(a), Shared(a))
	require.NotSame(t, Shared(a), Shared(b))
}
