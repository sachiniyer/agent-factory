package credbroker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Every secret in these fixtures carries the SECRET- prefix, so a test can prove
// no token material reached a status file, a warning, or a message. None of
// them is a real token, and no test talks to a real endpoint: every refresh
// goes to an httptest server.
const secretMarker = "SECRET-"

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Now().Truncate(time.Millisecond)} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeTokenEndpoint records every request it receives and answers with reply.
type fakeTokenEndpoint struct {
	srv *httptest.Server

	mu      sync.Mutex
	bodies  []map[string]string
	headers []http.Header
	reply   func(w http.ResponseWriter, body map[string]string)
}

func newFakeTokenEndpoint(t *testing.T, reply func(w http.ResponseWriter, body map[string]string)) *fakeTokenEndpoint {
	t.Helper()
	f := &fakeTokenEndpoint{reply: reply}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(data, &body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		reply := f.reply
		f.mu.Unlock()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		reply(w, body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTokenEndpoint) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *fakeTokenEndpoint) body(i int) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[i]
}

func (f *fakeTokenEndpoint) setReply(reply func(w http.ResponseWriter, body map[string]string)) {
	f.mu.Lock()
	f.reply = reply
	f.mu.Unlock()
}

func (f *fakeTokenEndpoint) header(i int) http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.headers[i]
}

// lockPath is claude's refresh lock for acct: the sibling of its real path.
func lockPath(t *testing.T, acct Account) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(acct.Dir)
	require.NoError(t, err)
	return real + ".lock"
}

func jsonReply(status int, v any) func(w http.ResponseWriter, body map[string]string) {
	return func(w http.ResponseWriter, _ map[string]string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

type brokerHarness struct {
	home   string
	clock  *testClock
	broker *Broker

	mu    sync.Mutex
	warns []string
}

func newHarness(t *testing.T, endpoints map[string]string) *brokerHarness {
	t.Helper()
	h := &brokerHarness{home: t.TempDir(), clock: newTestClock()}
	b := New(h.home)
	b.now = h.clock.now
	b.goos = "linux"
	b.endpoints = endpoints
	b.warnf = func(format string, args ...any) {
		h.mu.Lock()
		h.warns = append(h.warns, fmt.Sprintf(format, args...))
		h.mu.Unlock()
	}
	h.broker = b
	return h
}

func (h *brokerHarness) warnings() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.warns...)
}

// account registers an account directory under the harness home holding the
// given credential file content.
func (h *brokerHarness) account(t *testing.T, agent, name string, content []byte) Account {
	t.Helper()
	dir := filepath.Join(h.home, "accounts", agent, name)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	if content != nil {
		rel, _ := CredentialFile(agent)
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), content, 0o600))
	}
	return Account{Agent: agent, Name: name, Dir: dir}
}

func credentialBytes(t *testing.T, acct Account) []byte {
	t.Helper()
	rel, _ := CredentialFile(acct.Agent)
	data, err := os.ReadFile(filepath.Join(acct.Dir, rel))
	require.NoError(t, err)
	return data
}

func decodeJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

// requireNoSecrets proves no token material reached the account's status file,
// the broker's warnings, or the result's message.
func (h *brokerHarness) requireNoSecrets(t *testing.T, acct Account, res Result) {
	t.Helper()
	require.NotContains(t, res.Status.Message, secretMarker)
	for _, w := range h.warnings() {
		require.NotContains(t, w, secretMarker)
	}
	path, err := StatusPath(h.home, acct.Agent, acct.Name)
	require.NoError(t, err)
	if data, err := os.ReadFile(path); err == nil {
		require.NotContains(t, string(data), secretMarker)
	}
}

// claudeCredentialJSON is a real-shaped .credentials.json: the claudeAiOauth
// login plus plan metadata, a verification stamp, an MCP OAuth entry, and an
// unknown top-level key — everything the broker must preserve.
func claudeCredentialJSON(access, refresh string, expires time.Time) []byte {
	doc := map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":                access,
			"refreshToken":               refresh,
			"expiresAt":                  expires.UnixMilli(),
			"scopes":                     []string{"user:inference", "user:profile", "user:sessions:claude_code"},
			"subscriptionType":           "max",
			"rateLimitTier":              "default_claude_max_20x",
			"subscriptionTypeVerifiedAt": 1765000000000,
		},
		"mcpOAuth": map[string]any{
			"linear|abc": map[string]any{
				"accessToken":  "SECRET-mcp-access",
				"refreshToken": "SECRET-mcp-refresh",
				"expiresAt":    1765000000000,
			},
		},
		"futureField": map[string]any{"kept": true},
	}
	data, _ := json.Marshal(doc)
	return data
}

// fakeJWT is an unsigned JWT-shaped token carrying exp (and a marker so two
// fixtures differ); the broker reads exp without verifying.
func fakeJWT(exp time.Time, marker string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	claims := map[string]any{"marker": marker}
	if !exp.IsZero() {
		claims["exp"] = exp.Unix()
	}
	payload, _ := json.Marshal(claims)
	// The header segment is never decoded, so it carries the marker that lets
	// requireNoSecrets find the token anywhere it leaks.
	return secretMarker + header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// codexCredentialJSON is a real-shaped codex auth.json for a ChatGPT login.
func codexCredentialJSON(access, refresh string, provenance map[string]any) []byte {
	tokens := map[string]any{
		"id_token":      fakeJWT(time.Time{}, "SECRET-id"),
		"access_token":  access,
		"refresh_token": refresh,
		"account_id":    "acct-1234",
	}
	if provenance != nil {
		tokens["oauth_provenance"] = provenance
	}
	doc := map[string]any{
		"OPENAI_API_KEY": nil,
		"tokens":         tokens,
		"last_refresh":   "2026-12-01T00:00:00.123456789Z",
	}
	data, _ := json.Marshal(doc)
	return data
}
