package credbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"testing"
	"time"
)

// tokenEndpoint is one agent's OAuth token endpoint, as the agent itself calls
// it. Every value is read from the agent's own source, not chosen by af:
//
//   - claude: Claude Code 2.1.112's cli.js, the last npm build that ships
//     readable source. Its production OAuth config (r7()) has TOKEN_URL
//     https://platform.claude.com/v1/oauth/token and CLIENT_ID
//     9d1c250a-e61b-44d9-88ed-5944d1962f5e, and refreshOAuthToken posts JSON
//     with a 15s timeout. Both strings are byte-identical in the 2.1.346
//     binary (verified for #8340).
//   - codex: openai/codex rust-v0.174.0, codex-rs/login/src/auth/manager.rs —
//     REFRESH_TOKEN_URL https://auth.openai.com/oauth/token, CLIENT_ID
//     app_EMoamEEZ73f0CkXaXp7hrann, and request_chatgpt_token_refresh posts
//     JSON (TokenEncoding::Json) with a 45s timeout.
//
// TestTokenEndpointsArePinned pins the table, so a change here is a reviewed
// change. There is deliberately no override from configuration or the
// environment: a refresh token must never be redirectable. Only this package's
// tests point the broker elsewhere (Broker.endpoints).
type tokenEndpoint struct {
	url      string
	clientID string
	timeout  time.Duration
	// issuer is the authority whose recorded provenance (codex's
	// oauth_provenance) the broker accepts; a login issued elsewhere fails
	// closed. Empty for an agent that records none.
	issuer string
}

var tokenEndpoints = map[string]tokenEndpoint{
	Claude: {
		url:      "https://platform.claude.com/v1/oauth/token",
		clientID: "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
		timeout:  15 * time.Second,
	},
	Codex: {
		url:      "https://auth.openai.com/oauth/token",
		clientID: "app_EMoamEEZ73f0CkXaXp7hrann",
		timeout:  45 * time.Second,
		issuer:   "https://auth.openai.com",
	},
}

// endpointFor is the endpoint this login refreshes against. A codex login whose
// recorded provenance names another issuer is refused: codex would send it
// there, and af will not follow a file to an authority it was never told about.
func (b *Broker) endpointFor(agent string, cred credential) (tokenEndpoint, error) {
	ep, ok := tokenEndpoints[agent]
	if !ok {
		return tokenEndpoint{}, fmt.Errorf("agent %q is not brokered", agent)
	}
	if issuer, clientID := cred.issuer(); issuer != "" {
		if issuer != ep.issuer {
			return tokenEndpoint{}, fmt.Errorf("the login was issued by %s, which af does not refresh against", issuer)
		}
		if clientID != "" {
			ep.clientID = clientID
		}
	}
	override, injected := b.endpoints[agent]
	if injected {
		ep.url = override
	} else if testing.Testing() {
		// A test binary never reaches a real token endpoint. Session and
		// daemon tests sync fixture credentials, and one whose expiry falls
		// inside the lead would otherwise send its fake refresh token to the
		// provider. Only an endpoint a test injected is reachable.
		return tokenEndpoint{}, errors.New("this is a test binary, and a test binary never contacts a real token endpoint")
	}
	return ep, nil
}

// maxResponseBytes bounds a token endpoint's reply.
const maxResponseBytes = 64 << 10

// newHTTPClient is the broker's client: the daemon's proxy environment, and NO
// redirects — a 307 or 308 would re-send the refresh token to whatever host the
// reply named.
func newHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the token endpoint redirected, and af does not follow a redirect with a refresh token")
		},
	}
}

// refreshError is a refusal from the token endpoint: its HTTP status and the
// OAuth error code, sanitized. The body is never kept — a provider may echo
// the request, and the request carries the refresh token.
type refreshError struct {
	status int
	code   string
}

func (e *refreshError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("the token endpoint refused the refresh (HTTP %d, %s)", e.status, e.code)
	}
	return fmt.Sprintf("the token endpoint refused the refresh (HTTP %d)", e.status)
}

// loginRequired reports a refusal that means the refresh token is dead —
// expired, revoked, or already spent — so no retry can succeed and only a new
// login helps. Codex classifies the same codes the same way
// (classify_refresh_token_failure); invalid_grant is the RFC 6749 spelling both
// providers use.
func (e *refreshError) loginRequired() bool {
	if e.status != http.StatusBadRequest && e.status != http.StatusUnauthorized {
		return false
	}
	switch e.code {
	case "invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated":
		return true
	}
	return false
}

// oauthCodeRule keeps an echoed error code to the alphabet OAuth codes use.
var oauthCodeRule = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// exchange performs one refresh request and returns the decoded reply.
func (b *Broker) exchange(ctx context.Context, ep tokenEndpoint, cred credential) (map[string]any, error) {
	body, err := json.Marshal(cred.requestBody(ep.clientID))
	if err != nil {
		return nil, errors.New("af could not encode the refresh request")
	}
	ctx, cancel := context.WithTimeout(ctx, ep.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("af could not build the refresh request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := b.client
	if client == nil {
		client = newHTTPClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, errors.New("the token endpoint's reply could not be read")
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("the token endpoint's reply was larger than af reads")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &refreshError{status: resp.StatusCode, code: oauthErrorCode(data)}
	}
	out, err := decodeObject(data)
	if err != nil {
		return nil, errors.New("the token endpoint's reply was not a JSON object")
	}
	return out, nil
}

// oauthErrorCode is the reply's OAuth "error" field when it is a short code,
// else "". Codex's replies put the code under error.code; both are read.
func oauthErrorCode(data []byte) string {
	var reply struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &reply) != nil || len(reply.Error) == 0 {
		return ""
	}
	var code string
	if json.Unmarshal(reply.Error, &code) != nil {
		var nested struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(reply.Error, &nested) != nil {
			return ""
		}
		code = nested.Code
	}
	if !oauthCodeRule.MatchString(code) {
		return ""
	}
	return code
}

// transportError describes a request that never got a reply. The URL is the
// fixed endpoint, never anything from the request body, so the wrapped error is
// safe to show; a deadline reads as a timeout.
func transportError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("the token endpoint did not answer in time")
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return errors.New("the refresh was cancelled")
	}
	return fmt.Errorf("the token endpoint could not be reached: %v", err)
}
