package credbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
)

// The table is the agents' own constants (see tokenEndpoints): a change to any
// of them is a change to where af sends a refresh token, so it must be a
// reviewed one.
func TestTokenEndpointsArePinned(t *testing.T) {
	require.Equal(t, map[string]tokenEndpoint{
		Claude: {url: "https://platform.claude.com/v1/oauth/token", clientID: "9d1c250a-e61b-44d9-88ed-5944d1962f5e", timeout: 15 * time.Second},
		Codex:  {url: "https://auth.openai.com/oauth/token", clientID: "app_EMoamEEZ73f0CkXaXp7hrann", timeout: 45 * time.Second, issuer: "https://auth.openai.com"},
	}, tokenEndpoints)
	require.True(t, Rotating(Claude))
	require.True(t, Rotating(Codex))
	require.False(t, Rotating("gemini"))
	require.False(t, Rotating("devin"))
}

func claudeReply(access, refresh string, expiresIn int, scope string) func(http.ResponseWriter, map[string]string) {
	reply := map[string]any{"access_token": access, "expires_in": expiresIn, "token_type": "Bearer"}
	if refresh != "" {
		reply["refresh_token"] = refresh
	}
	if scope != "" {
		reply["scope"] = scope
	}
	return jsonReply(http.StatusOK, reply)
}

func TestTick_FreshClaudeLoginIsLeftAlone(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "", 28800, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	expires := h.clock.now().Add(2 * time.Hour)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-old-access", "SECRET-old-refresh", expires))
	before := credentialBytes(t, acct)

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeIdle, res.Outcome)
	require.Equal(t, StateOK, res.Status.State)
	require.True(t, res.Status.AccessExpiresAt.Equal(expires))
	require.Zero(t, ep.calls(), "a login outside the lead time is never refreshed")
	require.Equal(t, before, credentialBytes(t, acct))

	st, ok, err := ReadStatus(h.home, Claude, "work")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StateOK, st.State)
	h.requireNoSecrets(t, acct, res)
}

func TestTick_RefreshesAClaudeLoginInsideTheLeadAndPreservesTheRest(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new-access", "SECRET-new-refresh", 28800,
		"user:inference user:profile user:sessions:claude_code"))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-old-access", "SECRET-old-refresh", h.clock.now().Add(10*time.Minute)))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
	require.Equal(t, StateOK, res.Status.State)

	// The request is claude's own: JSON, refresh grant, its client id, and the
	// grant's recorded scopes.
	require.Equal(t, 1, ep.calls())
	require.Equal(t, map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": "SECRET-old-refresh",
		"client_id":     "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		"scope":         "user:inference user:profile user:sessions:claude_code",
	}, ep.body(0))
	require.Equal(t, "application/json", ep.header(0).Get("Content-Type"))

	doc := decodeJSON(t, credentialBytes(t, acct))
	oauth := doc["claudeAiOauth"].(map[string]any)
	require.Equal(t, "SECRET-new-access", oauth["accessToken"])
	require.Equal(t, "SECRET-new-refresh", oauth["refreshToken"])
	wantExpiry := h.clock.now().Add(8 * time.Hour)
	require.Equal(t, float64(wantExpiry.UnixMilli()), oauth["expiresAt"])
	require.True(t, res.Status.AccessExpiresAt.Equal(wantExpiry))
	// Everything the refresh does not rotate survives, byte for byte in value.
	require.Equal(t, "max", oauth["subscriptionType"])
	require.Equal(t, "default_claude_max_20x", oauth["rateLimitTier"])
	require.Equal(t, float64(1765000000000), oauth["subscriptionTypeVerifiedAt"])
	require.Equal(t, map[string]any{"kept": true}, doc["futureField"])
	mcp := doc["mcpOAuth"].(map[string]any)["linear|abc"].(map[string]any)
	require.Equal(t, "SECRET-mcp-refresh", mcp["refreshToken"], "the registry copy keeps every refresh token")

	info, err := os.Stat(filepath.Join(acct.Dir, ".credentials.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	_, err = os.Stat(lockPath(t, acct))
	require.True(t, os.IsNotExist(err), "the refresh lock is released")
	h.requireNoSecrets(t, acct, res)
}

func TestTick_ClaudeReplyWithoutARefreshTokenKeepsTheOneSent(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new-access", "", 3600, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-old-access", "SECRET-old-refresh", h.clock.now().Add(time.Minute)))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome)
	oauth := decodeJSON(t, credentialBytes(t, acct))["claudeAiOauth"].(map[string]any)
	require.Equal(t, "SECRET-new-access", oauth["accessToken"])
	require.Equal(t, "SECRET-old-refresh", oauth["refreshToken"])
	require.Len(t, oauth["scopes"], 3, "no scope in the reply keeps the recorded scopes")
}

// Claude holds its own refresh lock: the broker stands aside, sends nothing,
// and the next tick finds whatever claude committed.
func TestTick_StandsAsideWhileClaudeHoldsItsRefreshLock(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "SECRET-new-r", 3600, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	require.NoError(t, os.Mkdir(lockPath(t, acct), 0o700))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeSkipped, res.Outcome)
	require.Zero(t, ep.calls())
	_, err := os.Stat(lockPath(t, acct))
	require.NoError(t, err, "a live holder's lock is never removed")
}

// A lock nobody has touched for over a minute is abandoned — six times claude's
// own stale threshold — and the broker takes it over.
func TestTick_BreaksAnAbandonedClaudeLock(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "SECRET-new-r", 3600, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	lock := lockPath(t, acct)
	require.NoError(t, os.Mkdir(lock, 0o700))
	old := h.clock.now().Add(-2 * time.Minute)
	require.NoError(t, os.Chtimes(lock, old, old))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
	require.Equal(t, 1, ep.calls())
	_, err := os.Stat(lock)
	require.True(t, os.IsNotExist(err))
}

// A registered account named like the lock is an account, not a lock: the
// broker never removes it, however old, and reports the conflict instead of
// refreshing (#8340).
func TestTick_NeverReclaimsARegisteredAccountNamedLikeTheLock(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "SECRET-new-r", 3600, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	_, err := agentaccount.Register(h.home, Claude, "work")
	require.NoError(t, err)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	sibling, err := agentaccount.Register(h.home, Claude, "work.lock")
	require.NoError(t, err)
	// Compare identities, not spellings: lockPath resolves symlinks the way
	// claude does, while Register returns the path verbatim, so under a
	// symlinked TMPDIR (macOS's /var → /private/var) the strings differ even
	// though they name one directory (#8445).
	lockInfo, err := os.Stat(lockPath(t, acct))
	require.NoError(t, err)
	siblingInfo, err := os.Stat(sibling)
	require.NoError(t, err)
	require.True(t, os.SameFile(lockInfo, siblingInfo), "the registered account %s is the lock the broker takes, %s", sibling, lockPath(t, acct))
	for _, age := range []time.Duration{time.Second, 2 * time.Minute} {
		stamp := h.clock.now().Add(-age)
		require.NoError(t, os.Chtimes(sibling, stamp, stamp))

		res := h.broker.Tick(context.Background(), acct)
		require.Equal(t, OutcomeFailed, res.Outcome)
		require.Contains(t, res.Status.Message, "work.lock is a registered claude account")
		require.Zero(t, ep.calls(), "nothing is sent while the lock cannot be taken")
		info, err := os.Stat(sibling)
		require.NoError(t, err, "the registered account is never removed")
		require.True(t, info.IsDir())
		h.clock.advance(time.Hour) // past the failure backoff
	}
}

// The lock is claude's protocol: while the broker holds it, a claude process
// trying mkdir gets EEXIST, and the lock's mtime is kept fresh.
func TestTick_HoldsClaudesLockForTheWholeExchange(t *testing.T) {
	var sawLock bool
	ep := newFakeTokenEndpoint(t, nil)
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	ep.setReply(func(w http.ResponseWriter, body map[string]string) {
		err := os.Mkdir(lockPath(t, acct), 0o700)
		sawLock = os.IsExist(err)
		claudeReply("SECRET-new", "SECRET-new-r", 3600, "")(w, body)
	})
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome)
	require.True(t, sawLock, "a claude that tries to lock mid-exchange is refused")
}

// A writer that ignores the lock and rewrites the file mid-exchange wins: the
// broker never clobbers it, and says so loudly.
func TestTick_NeverOverwritesACredentialThatMovedMidRefresh(t *testing.T) {
	ep := newFakeTokenEndpoint(t, nil)
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	theirs := claudeCredentialJSON("SECRET-theirs", "SECRET-theirs-r", h.clock.now().Add(8*time.Hour))
	ep.setReply(func(w http.ResponseWriter, body map[string]string) {
		_ = os.WriteFile(filepath.Join(acct.Dir, ".credentials.json"), theirs, 0o600)
		claudeReply("SECRET-mine", "SECRET-mine-r", 3600, "")(w, body)
	})

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeFailed, res.Outcome)
	require.Equal(t, StateRefreshFailed, res.Status.State)
	require.Contains(t, res.Status.Message, "changed while af was refreshing it")
	require.Equal(t, theirs, credentialBytes(t, acct))
	require.NotEmpty(t, h.warnings())
	h.requireNoSecrets(t, acct, res)
}

// A dead refresh token is terminal: login required, and nothing is retried —
// no request at all — until the credential file changes.
func TestTick_InvalidGrantIsLoginRequiredUntilTheFileChanges(t *testing.T) {
	ep := newFakeTokenEndpoint(t, jsonReply(http.StatusBadRequest, map[string]any{
		"error":             "invalid_grant",
		"error_description": "refresh token SECRET-r was already used",
	}))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	before := credentialBytes(t, acct)

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeFailed, res.Outcome)
	require.Equal(t, StateLoginRequired, res.Status.State)
	require.Contains(t, res.Status.Message, "HTTP 400, invalid_grant")
	require.Contains(t, res.Status.Message, "af accounts login claude work")
	require.Equal(t, before, credentialBytes(t, acct), "a failure never touches the registry copy")
	h.requireNoSecrets(t, acct, res)

	h.clock.advance(time.Hour)
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeSkipped, res.Outcome)
	require.Equal(t, 1, ep.calls(), "a dead login is not hammered")

	// A fresh login replaces the file; the broker judges it anew.
	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, ".credentials.json"),
		claudeCredentialJSON("SECRET-b", "SECRET-r2", h.clock.now().Add(5*time.Hour)), 0o600))
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeIdle, res.Outcome)
	require.Equal(t, StateOK, res.Status.State)
}

func TestTick_TransientFailureBacksOffAndRetries(t *testing.T) {
	ep := newFakeTokenEndpoint(t, jsonReply(http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"}))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(20*time.Minute)))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, StateRefreshFailed, res.Status.State)
	require.Equal(t, 1, res.Status.Failures)
	require.True(t, res.Status.NextAttemptAt.Equal(h.clock.now().Add(time.Minute)))
	require.Contains(t, res.Status.Message, "HTTP 503, temporarily_unavailable")

	h.clock.advance(30 * time.Second)
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeSkipped, res.Outcome)
	require.Equal(t, 1, ep.calls())

	h.clock.advance(31 * time.Second)
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, 2, ep.calls())
	require.Equal(t, 2, res.Status.Failures)
	require.True(t, res.Status.NextAttemptAt.Equal(h.clock.now().Add(2*time.Minute)), "the backoff doubles")
	require.Len(t, h.warnings(), 1, "one warning per distinct failure, not one per attempt")

	ep.setReply(claudeReply("SECRET-new", "SECRET-new-r", 3600, ""))
	h.clock.advance(3 * time.Minute)
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome)
	require.Equal(t, StateOK, res.Status.State)
	require.Zero(t, res.Status.Failures)
}

// A redirect would re-send the refresh token to whatever host the reply named.
func TestTick_NeverFollowsARedirectWithTheRefreshToken(t *testing.T) {
	var elsewhere int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere++ }))
	t.Cleanup(other.Close)
	ep := newFakeTokenEndpoint(t, func(w http.ResponseWriter, _ map[string]string) {
		w.Header().Set("Location", other.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, StateRefreshFailed, res.Status.State)
	require.Zero(t, elsewhere)
	h.requireNoSecrets(t, acct, res)
}

// Format drift fails closed: no refresh, no request, registry untouched.
func TestTick_UnknownClaudeFormatFailsClosed(t *testing.T) {
	cases := map[string]string{
		"not JSON":              `not json SECRET-x`,
		"no claudeAiOauth":      `{"somethingElse":{"accessToken":"SECRET-a"}}`,
		"expiresAt is a string": `{"claudeAiOauth":{"accessToken":"SECRET-a","refreshToken":"SECRET-r","expiresAt":"soon","scopes":["user:inference"]}}`,
		"access-only login":     `{"claudeAiOauth":{"accessToken":"SECRET-a","expiresAt":1,"scopes":["user:inference"]}}`,
		"no scopes":             `{"claudeAiOauth":{"accessToken":"SECRET-a","refreshToken":"SECRET-r","expiresAt":1}}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "", 3600, ""))
			h := newHarness(t, map[string]string{Claude: ep.srv.URL})
			acct := h.account(t, Claude, "work", []byte(content))
			res := h.broker.Tick(context.Background(), acct)
			require.Equal(t, OutcomeUnsupported, res.Outcome)
			require.Equal(t, StateUnsupported, res.Status.State)
			require.Contains(t, res.Status.Message, "unsupported credential format")
			require.Zero(t, ep.calls())
			require.Equal(t, []byte(content), credentialBytes(t, acct))
			h.requireNoSecrets(t, acct, res)
		})
	}
}

func TestTick_ClaudeOnMacOSIsUnsupported(t *testing.T) {
	ep := newFakeTokenEndpoint(t, claudeReply("SECRET-new", "", 3600, ""))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	h.broker.goos = "darwin"
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeUnsupported, res.Outcome)
	require.Contains(t, res.Status.Message, "Keychain")
	require.Zero(t, ep.calls())
}

func TestTick_MissingCredentialIsLoginRequired(t *testing.T) {
	h := newHarness(t, nil)
	acct := h.account(t, Claude, "work", nil)
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, StateLoginRequired, res.Status.State)
	require.Contains(t, res.Status.Message, "af accounts login claude work")
}

// Two passes for one account at once — the daemon loop and a sync-in that
// refreshes first — spend the refresh token exactly once.
func TestTick_ConcurrentPassesRefreshOnce(t *testing.T) {
	release := make(chan struct{})
	ep := newFakeTokenEndpoint(t, nil)
	ep.setReply(func(w http.ResponseWriter, body map[string]string) {
		<-release
		claudeReply("SECRET-new", "SECRET-new-r", 28800, "")(w, body)
	})
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	other := New(h.home)
	other.now, other.goos, other.endpoints, other.warnf = h.clock.now, "linux", h.broker.endpoints, h.broker.warnf

	var wg sync.WaitGroup
	results := make([]Result, 2)
	for i, b := range []*Broker{h.broker, other} {
		wg.Add(1)
		go func(i int, b *Broker) {
			defer wg.Done()
			results[i] = b.Tick(context.Background(), acct)
		}(i, b)
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	require.Equal(t, 1, ep.calls())
	outcomes := []Outcome{results[0].Outcome, results[1].Outcome}
	require.ElementsMatch(t, []Outcome{OutcomeRefreshed, OutcomeIdle}, outcomes)
}

// No test anywhere — this package's, session's, the daemon's — can make the
// broker contact a real provider: without an injected endpoint the refresh is
// refused before any request is built.
func TestTick_ATestBinaryNeverReachesARealEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	before := credentialBytes(t, acct)
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeUnsupported, res.Outcome)
	require.Contains(t, res.Status.Message, "test binary")
	require.Equal(t, before, credentialBytes(t, acct))
}

func TestOAuthErrorCodeIsSanitized(t *testing.T) {
	require.Equal(t, "invalid_grant", oauthErrorCode([]byte(`{"error":"invalid_grant"}`)))
	require.Equal(t, "refresh_token_reused", oauthErrorCode([]byte(`{"error":{"code":"refresh_token_reused","message":"SECRET-x"}}`)))
	require.Equal(t, "", oauthErrorCode([]byte(`{"error":"bad SECRET-token here"}`)))
	require.Equal(t, "", oauthErrorCode([]byte(`<html>SECRET-x</html>`)))
}

func TestStatusFileIsOwnerOnly(t *testing.T) {
	h := newHarness(t, nil)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(5*time.Hour)))
	h.broker.Tick(context.Background(), acct)
	path, err := StatusPath(h.home, Claude, "work")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(h.home, "account-broker", "claude", "work.json"), path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	var raw map[string]any
	data, _ := os.ReadFile(path)
	require.NoError(t, json.Unmarshal(data, &raw))
	require.EqualValues(t, 1, raw["version"])

	_, err = StatusPath(h.home, Claude, "../escape")
	require.Error(t, err)
	_, err = StatusPath(h.home, "gemini", "work")
	require.Error(t, err)
}
