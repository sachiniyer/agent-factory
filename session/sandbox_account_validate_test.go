package session

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #8319: the content gate refused claude's own refresh. Treating every scalar
// that was not a known rotating secret as identity read the restamped
// claudeAiOauth.subscriptionTypeVerifiedAt as "another account", the reconcile
// converged the scope to the registry's pre-refresh copy, and the account was
// logged out. Only fields that name an account bind a write-back now.

// realClaudeCred is .credentials.json in the shape Claude Code writes it: no
// field in it names an account, and a refresh rewrites the secrets, their
// expiry and the subscription-verification stamp together.
func realClaudeCred(token string, expiresAt, verifiedAt int64, plan, tier string) string {
	return `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-` + token + `","refreshToken":"sk-ant-ort01-` + token + `",` +
		`"expiresAt":` + strconv.FormatInt(expiresAt, 10) + `,"scopes":["user:inference","user:profile","user:sessions:claude_code"],` +
		`"subscriptionType":"` + plan + `","rateLimitTier":"` + tier + `","subscriptionTypeVerifiedAt":` + strconv.FormatInt(verifiedAt, 10) + `}}`
}

func TestValidatePulledCredential_ClaudeRefreshRestampingVerifiedAtCommits(t *testing.T) {
	reg := realClaudeCred("OLD", 1765400000000, 1765390000000, "max", "default_claude_max_20x")
	refreshed := realClaudeCred("NEW", 1765428800000, 1765414000000, "max", "default_claude_max_20x")
	require.NoError(t, validatePulledCredential(".credentials.json", []byte(refreshed), []byte(reg)),
		"new secrets, expiry and subscriptionTypeVerifiedAt are one refresh, not another account")

	// Plan metadata changes on a refresh too: an upgrade or downgrade lands on
	// the next one, and it is still the same account.
	upgraded := realClaudeCred("NEW", 1765428800000, 1765414000000, "pro", "default_claude_pro")
	require.NoError(t, validatePulledCredential(".credentials.json", []byte(upgraded), []byte(reg)),
		"a changed subscriptionType and rateLimitTier is a refresh")

	// A refresh may drop a stamp, and may fill one in that the login wrote as
	// null: neither names an account, and a registry null held nothing to lose.
	dropped := strings.Replace(refreshed, `,"subscriptionTypeVerifiedAt":1765414000000`, "", 1)
	require.NotEqual(t, refreshed, dropped)
	require.NoError(t, validatePulledCredential(".credentials.json", []byte(dropped), []byte(reg)))
	nullPlan := strings.Replace(reg, `"subscriptionType":"max"`, `"subscriptionType":null`, 1)
	require.NotEqual(t, reg, nullPlan)
	require.NoError(t, validatePulledCredential(".credentials.json", []byte(refreshed), []byte(nullPlan)),
		"a plan the login could not read is filled in by a refresh")
}

// The end-to-end shape of #8319: the sandbox's refresh writes back and reaches
// a sibling, instead of converging the scope to the spent pre-refresh copy.
func TestAccountReconcileCommitsARealClaudeRefresh(t *testing.T) {
	wholeCopySync(t)
	reg := realClaudeCred("OLD", 1765400000000, 1765390000000, "max", "default_claude_max_20x")
	a, b := syncedPair(t, reg)
	refreshed := realClaudeCred("NEW", 1765428800000, 1765414000000, "max", "default_claude_max_20x")
	writeScopeCred(t, a, refreshed)

	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written, "the refresh is written back")
	assert.Empty(t, res.Skipped)
	assert.Equal(t, refreshed, registryCred(t, a), "the registry holds the refreshed credential")
	assert.Equal(t, refreshed, scopeCred(t, a), "the scope keeps its own refresh")

	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, refreshed, scopeCred(t, b), "and it reaches the sibling")

	// A changed plan commits through the same path.
	a2, _ := syncedPair(t, secretV1)
	writeScopeCred(t, a2, fakeClaudeCredWithPlan("v2", "acct-1", "max"))
	res, err = a2.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written, "a refresh that changes subscriptionType commits")
	assert.Equal(t, fakeClaudeCredWithPlan("v2", "acct-1", "max"), registryCred(t, a2))
}

// What still refuses: a field that names an account changed or dropped, a
// missing required key, and a value whose JSON type changed.
func TestValidatePulledCredential_RefusesIdentityAndCorruption(t *testing.T) {
	codexReg := fakeCodexAuth("t0", "acct-codex")
	claudeReg := realClaudeCred("OLD", 1765400000000, 1765390000000, "max", "default_claude_max_20x")
	for _, tc := range []struct {
		name, rel, reg, pulled, want string
	}{
		{"codex account_id changed", "auth.json", codexReg, fakeCodexAuth("t1", "acct-OTHER"),
			`changes the identity field "tokens.account_id"`},
		{"codex tokens dropped with its account_id", "auth.json", codexReg,
			`{"OPENAI_API_KEY":"sk-x","last_refresh":"2026-01-01T00:00:00Z"}`,
			`drops the identity field "tokens.account_id"`},
		{"codex account_id dropped", "auth.json", codexReg,
			`{"OPENAI_API_KEY":null,"tokens":{"id_token":"i","access_token":"a","refresh_token":"r"},"last_refresh":"2026-01-02T00:00:00Z"}`,
			`drops the identity field "tokens.account_id"`},
		{"codex stamp changes type", "auth.json", codexReg,
			strings.Replace(fakeCodexAuth("t1", "acct-codex"), `"2026-01-01T00:00:00Z"`, `1767225600`, 1),
			`changes the type of the "last_refresh" field`},
		{"claude required key dropped", ".credentials.json", claudeReg, `{"mcpOAuth":{}}`,
			`missing "claudeAiOauth"`},
		{"claude login emptied", ".credentials.json", claudeReg, `{"claudeAiOauth":{}}`,
			`drops the "claudeAiOauth.accessToken" secret`},
		{"claude refresh token dropped", ".credentials.json", claudeReg,
			strings.Replace(claudeReg, `"refreshToken":"sk-ant-ort01-OLD",`, "", 1),
			`drops the "claudeAiOauth.refreshToken" secret`},
		{"codex API key dropped", "auth.json", `{"OPENAI_API_KEY":"sk-valid"}`, `{"tokens":{}}`,
			`drops the "OPENAI_API_KEY" secret`},
		{"codex access token dropped", "auth.json", codexReg,
			strings.Replace(fakeCodexAuth("t1", "acct-codex"), `"access_token":"at-t1",`, "", 1),
			`drops the "tokens.access_token" secret`},
		{"claude expiry changes type", ".credentials.json", claudeReg,
			strings.Replace(claudeReg, `"expiresAt":1765400000000`, `"expiresAt":"soon"`, 1),
			`changes the type of the "claudeAiOauth.expiresAt" field`},
		{"claude secret becomes null", ".credentials.json", claudeReg,
			strings.Replace(claudeReg, `"sk-ant-oat01-OLD"`, `null`, 1),
			`changes the type of the "claudeAiOauth.accessToken" field`},
		{"claude grant list becomes a string", ".credentials.json", claudeReg,
			strings.Replace(claudeReg, `["user:inference","user:profile","user:sessions:claude_code"]`, `"user:inference"`, 1),
			`changes the type of the "claudeAiOauth.scopes" field`},
		{"claude accountUuid changed", ".credentials.json", fakeClaudeCred("v1", "acct-1"), fakeClaudeCred("v2", "acct-2"),
			`changes the identity field "claudeAiOauth.accountUuid"`},
		{"gemini active account switched", ".gemini/google_accounts.json",
			`{"active":"me@example.com","old":[]}`, `{"active":"other@example.com","old":["me@example.com"]}`,
			`changes the identity field "active"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEqual(t, tc.reg, tc.pulled, "the case must actually change the file")
			err := validatePulledCredential(tc.rel, []byte(tc.pulled), []byte(tc.reg))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	// The contrast arms: the same files refreshed in place still commit, and so
	// does removing an MCP server's OAuth entry from claude's file — its secrets
	// share the login's names but are not the login (credentialSecretPaths).
	require.NoError(t, validatePulledCredential("auth.json", []byte(fakeCodexAuth("t1", "acct-codex")), []byte(codexReg)))
	withMCP := strings.Replace(claudeReg, `{"claudeAiOauth"`,
		`{"mcpOAuth":{"srv|1":{"serverName":"srv","accessToken":"m-at","refreshToken":"m-rt","expiresAt":1}},"claudeAiOauth"`, 1)
	require.NotEqual(t, claudeReg, withMCP)
	require.NoError(t, validatePulledCredential(".credentials.json",
		[]byte(strings.Replace(withMCP, `"srv|1":{"serverName":"srv","accessToken":"m-at","refreshToken":"m-rt","expiresAt":1}`, "", 1)), []byte(withMCP)),
		"an MCP server's entry may go")
	require.NoError(t, validatePulledCredential(".gemini/google_accounts.json",
		[]byte(`{"active":"me@example.com","old":["prev@example.com"]}`), []byte(`{"active":"me@example.com","old":[]}`)),
		"google_accounts.json's history list may change while the active account stays")
}
