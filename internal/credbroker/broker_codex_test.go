package credbroker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func codexReply(id, access, refresh string) func(http.ResponseWriter, map[string]string) {
	reply := map[string]any{}
	if id != "" {
		reply["id_token"] = id
	}
	if access != "" {
		reply["access_token"] = access
	}
	if refresh != "" {
		reply["refresh_token"] = refresh
	}
	return jsonReply(http.StatusOK, reply)
}

func TestTick_RefreshesACodexLoginInsideTheLead(t *testing.T) {
	h := newHarness(t, nil)
	newAccess := fakeJWT(h.clock.now().Add(10*24*time.Hour), "new")
	newID := fakeJWT(time.Time{}, "new-id")
	ep := newFakeTokenEndpoint(t, codexReply(newID, newAccess, "SECRET-new-refresh"))
	h.broker.endpoints = map[string]string{Codex: ep.srv.URL}
	acct := h.account(t, Codex, "work", codexCredentialJSON(fakeJWT(h.clock.now().Add(20*time.Minute), "old"), "SECRET-old-refresh", nil))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
	require.Equal(t, map[string]string{
		"client_id":     "app_EMoamEEZ73f0CkXaXp7hrann",
		"grant_type":    "refresh_token",
		"refresh_token": "SECRET-old-refresh",
	}, ep.body(0), "codex's own request: JSON, its client id, no scope")

	doc := decodeJSON(t, credentialBytes(t, acct))
	tokens := doc["tokens"].(map[string]any)
	require.Equal(t, newAccess, tokens["access_token"])
	require.Equal(t, newID, tokens["id_token"])
	require.Equal(t, "SECRET-new-refresh", tokens["refresh_token"])
	require.Equal(t, "acct-1234", tokens["account_id"], "identity is never touched")
	require.Contains(t, doc, "OPENAI_API_KEY")
	require.Nil(t, doc["OPENAI_API_KEY"])
	last, err := time.Parse(time.RFC3339Nano, doc["last_refresh"].(string))
	require.NoError(t, err)
	require.True(t, last.Equal(h.clock.now()))
	require.True(t, res.Status.AccessExpiresAt.Equal(h.clock.now().Add(10*24*time.Hour).Truncate(time.Second)))
	h.requireNoSecrets(t, acct, res)
}

// codex's guarded reload is what keeps a local codex from spending the token
// the broker just rotated: it only works if the broker is well ahead of
// codex's own 5-minute window. A login outside the lead is left alone.
func TestTick_FreshCodexLoginIsLeftAlone(t *testing.T) {
	ep := newFakeTokenEndpoint(t, codexReply("", "SECRET-x", ""))
	h := newHarness(t, map[string]string{Codex: ep.srv.URL})
	acct := h.account(t, Codex, "work", codexCredentialJSON(fakeJWT(h.clock.now().Add(2*time.Hour), "old"), "SECRET-r", nil))
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeIdle, res.Outcome)
	require.Zero(t, ep.calls())
}

// An access token with no exp falls back to codex's own rule: refresh once
// last_refresh is older than 8 days.
func TestTick_CodexWithoutExpUsesLastRefresh(t *testing.T) {
	h := newHarness(t, nil)
	ep := newFakeTokenEndpoint(t, codexReply("", "SECRET-opaque-new", ""))
	h.broker.endpoints = map[string]string{Codex: ep.srv.URL}
	content := codexCredentialJSON("SECRET-opaque-access", "SECRET-r", nil)
	acct := h.account(t, Codex, "work", content)

	// last_refresh is 2026-12-01; the clock is real time. Pin it either side.
	lastRefresh, _ := time.Parse(time.RFC3339Nano, "2026-12-01T00:00:00.123456789Z")
	h.clock.set(lastRefresh.Add(time.Hour))
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeIdle, res.Outcome)
	require.True(t, res.Status.AccessExpiresAt.Equal(lastRefresh.Add(8*24*time.Hour)))

	h.clock.set(lastRefresh.Add(8*24*time.Hour - 10*time.Minute))
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
	tokens := decodeJSON(t, credentialBytes(t, acct))["tokens"].(map[string]any)
	require.Equal(t, "SECRET-opaque-new", tokens["access_token"])
	require.Equal(t, "SECRET-r", tokens["refresh_token"], "a reply without refresh_token keeps the one sent")
}

func TestTick_CodexProvenanceDecidesTheAuthority(t *testing.T) {
	h := newHarness(t, nil)
	ep := newFakeTokenEndpoint(t, codexReply("", fakeJWT(h.clock.now().Add(time.Hour*240), "n"), ""))
	h.broker.endpoints = map[string]string{Codex: ep.srv.URL}

	// The recorded client id is codex's own choice when provenance names the
	// default issuer.
	acct := h.account(t, Codex, "ok", codexCredentialJSON(fakeJWT(h.clock.now().Add(time.Minute), "o"), "SECRET-r",
		map[string]any{"issuer": "https://auth.openai.com/", "client_id": "app_recorded"}))
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
	require.Equal(t, "app_recorded", ep.body(0)["client_id"])

	// Another issuer fails closed: af never follows a file to an authority.
	other := h.account(t, Codex, "elsewhere", codexCredentialJSON(fakeJWT(h.clock.now().Add(time.Minute), "o"), "SECRET-r",
		map[string]any{"issuer": "https://idp.example.com", "client_id": "x"}))
	res = h.broker.Tick(context.Background(), other)
	require.Equal(t, OutcomeUnsupported, res.Outcome)
	require.Contains(t, res.Status.Message, "https://idp.example.com")
	require.Equal(t, 1, ep.calls())
}

func TestTick_CodexKeyringStoreIsUnsupported(t *testing.T) {
	ep := newFakeTokenEndpoint(t, codexReply("", "SECRET-x", ""))
	h := newHarness(t, map[string]string{Codex: ep.srv.URL})
	acct := h.account(t, Codex, "work", codexCredentialJSON(fakeJWT(h.clock.now().Add(time.Minute), "o"), "SECRET-r", nil))
	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, "config.toml"), []byte("cli_auth_credentials_store = \"auto\"\n"), 0o600))

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeUnsupported, res.Outcome)
	require.Contains(t, res.Status.Message, `cli_auth_credentials_store = "auto"`)
	require.Zero(t, ep.calls())

	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, "config.toml"), []byte("cli_auth_credentials_store = \"file\"\n"), 0o600))
	res = h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
}

func TestTick_UnreadableCodexConfigIsUnsupported(t *testing.T) {
	saved := codexCredentialStore
	t.Cleanup(func() { codexCredentialStore = saved })
	codexCredentialStore = func(string) (string, bool, error) { return "", false, errors.New("boom") }
	h := newHarness(t, nil)
	acct := h.account(t, Codex, "work", codexCredentialJSON(fakeJWT(h.clock.now().Add(time.Minute), "o"), "SECRET-r", nil))
	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeUnsupported, res.Outcome)
	require.Contains(t, res.Status.Message, "config.toml")
}

func TestTick_UnknownCodexFormatFailsClosed(t *testing.T) {
	cases := map[string]string{
		"api-key login":     `{"OPENAI_API_KEY":"SECRET-sk"}`,
		"apikey auth mode":  `{"auth_mode":"apikey","OPENAI_API_KEY":"SECRET-sk","tokens":{"access_token":"SECRET-a","refresh_token":"SECRET-r","id_token":"a.b.c"}}`,
		"empty refresh":     `{"tokens":{"access_token":"SECRET-a","refresh_token":"","id_token":"a.b.c"},"last_refresh":"2026-12-01T00:00:00Z"}`,
		"no id_token":       `{"tokens":{"access_token":"SECRET-a","refresh_token":"SECRET-r"},"last_refresh":"2026-12-01T00:00:00Z"}`,
		"no expiry at all":  `{"tokens":{"access_token":"SECRET-a","refresh_token":"SECRET-r","id_token":"a.b.c"}}`,
		"tokens not object": `{"tokens":"SECRET-a"}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			ep := newFakeTokenEndpoint(t, codexReply("", "SECRET-new", ""))
			h := newHarness(t, map[string]string{Codex: ep.srv.URL})
			acct := h.account(t, Codex, "work", []byte(content))
			res := h.broker.Tick(context.Background(), acct)
			require.Equal(t, OutcomeUnsupported, res.Outcome)
			require.Zero(t, ep.calls())
			require.Equal(t, []byte(content), credentialBytes(t, acct))
			h.requireNoSecrets(t, acct, res)
		})
	}
}

// codex commits under an flock on auth.json.lock; the broker's commit takes the
// same lock, so it waits out a codex commit in flight rather than interleave.
func TestTick_CodexCommitWaitsForCodexsCommitLock(t *testing.T) {
	h := newHarness(t, nil)
	ep := newFakeTokenEndpoint(t, nil)
	h.broker.endpoints = map[string]string{Codex: ep.srv.URL}
	acct := h.account(t, Codex, "work", codexCredentialJSON(fakeJWT(h.clock.now().Add(time.Minute), "o"), "SECRET-r", nil))
	lockFile, err := os.OpenFile(filepath.Join(acct.Dir, "auth.json.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { lockFile.Close() })

	held := make(chan struct{})
	ep.setReply(func(w http.ResponseWriter, body map[string]string) {
		// "codex" takes its commit lock as the reply goes out, and holds it.
		if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
			t.Errorf("taking the stand-in codex commit lock: %v", err)
		}
		close(held)
		codexReply("", fakeJWT(h.clock.now().Add(240*time.Hour), "n"), "SECRET-n")(w, body)
	})
	done := make(chan Result, 1)
	go func() { done <- h.broker.Tick(context.Background(), acct) }()
	<-held
	select {
	case <-done:
		t.Fatal("the broker committed while codex held its commit lock")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, unix.Flock(int(lockFile.Fd()), unix.LOCK_UN))
	res := <-done
	require.Equal(t, OutcomeRefreshed, res.Outcome, res.Status.Message)
}

func TestJWTExpiry(t *testing.T) {
	exp := time.Unix(1800000000, 0)
	got, ok := jwtExpiry(fakeJWT(exp, "x"))
	require.True(t, ok)
	require.True(t, got.Equal(exp))
	_, ok = jwtExpiry(fakeJWT(time.Time{}, "x"))
	require.False(t, ok)
	_, ok = jwtExpiry("SECRET-opaque")
	require.False(t, ok)
	_, ok = jwtExpiry("a.!!!.c")
	require.False(t, ok)
}
