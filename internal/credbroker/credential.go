package credbroker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
)

// credential is one parsed rotating login, in the exact shape the broker knows.
// Anything else does not parse, and the broker fails closed: no refresh, and
// the registry copy untouched (#8340's format-drift rule).
//
// Parse errors are af's own fixed text naming a field — never a value from the
// file, and never encoding/json's own message, which quotes the offending byte.
type credential interface {
	// expiry is when the access token stops working.
	expiry() time.Time
	// requestBody is the refresh request, in the agent's own shape.
	requestBody(clientID string) map[string]string
	// apply writes a successful token response into the parsed document and
	// returns the new file and its access token's expiry. Every field the
	// response does not rotate is preserved.
	apply(resp map[string]any, now time.Time) ([]byte, time.Time, error)
	// issuer is the token authority the login was issued by, when the file
	// records one (codex's oauth_provenance); "" means the agent's default.
	issuer() (url, clientID string)
}

func parseCredential(agent string, data []byte) (credential, error) {
	doc, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	switch agent {
	case Claude:
		return parseClaude(doc)
	case Codex:
		return parseCodex(doc)
	}
	return nil, fmt.Errorf("agent %q is not brokered", agent)
}

// decodeObject parses a JSON object with numbers kept exact (json.Number), so a
// rewrite never rounds a large integer the agent wrote.
func decodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, errors.New("the file is not a JSON object")
	}
	if dec.More() {
		return nil, errors.New("the file holds more than one JSON value")
	}
	return doc, nil
}

func encodeObject(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, errors.New("af could not encode the refreshed credential")
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func nonEmptyString(obj map[string]any, key string) (string, bool) {
	s, ok := obj[key].(string)
	return s, ok && s != ""
}

// ---- claude -------------------------------------------------------------

// claudeCredential is claude's .credentials.json: everything the login rotates
// lives in the claudeAiOauth object — accessToken, refreshToken, expiresAt (ms
// since the epoch), scopes — beside plan metadata (subscriptionType,
// rateLimitTier, …) and other entries (mcpOAuth) the broker preserves.
type claudeCredential struct {
	doc     map[string]any
	oauth   map[string]any
	refresh string
	expires time.Time
	scopes  []string
}

func parseClaude(doc map[string]any) (*claudeCredential, error) {
	oauth, ok := doc["claudeAiOauth"].(map[string]any)
	if !ok {
		return nil, errors.New("claudeAiOauth is not an object")
	}
	if _, ok := nonEmptyString(oauth, "accessToken"); !ok {
		return nil, errors.New("claudeAiOauth.accessToken is not a non-empty string")
	}
	refresh, ok := nonEmptyString(oauth, "refreshToken")
	if !ok {
		return nil, errors.New("claudeAiOauth.refreshToken is not a non-empty string (an access-only login cannot be refreshed)")
	}
	n, ok := oauth["expiresAt"].(json.Number)
	if !ok {
		return nil, errors.New("claudeAiOauth.expiresAt is not a number")
	}
	ms, err := n.Int64()
	if err != nil || ms <= 0 {
		return nil, errors.New("claudeAiOauth.expiresAt is not a positive integer of milliseconds")
	}
	raw, ok := oauth["scopes"].([]any)
	if !ok || len(raw) == 0 {
		return nil, errors.New("claudeAiOauth.scopes is not a non-empty list")
	}
	scopes := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok || s == "" || strings.ContainsAny(s, " \t\r\n") {
			return nil, errors.New("claudeAiOauth.scopes holds something other than scope names")
		}
		scopes = append(scopes, s)
	}
	return &claudeCredential{doc: doc, oauth: oauth, refresh: refresh, expires: time.UnixMilli(ms), scopes: scopes}, nil
}

func (c *claudeCredential) expiry() time.Time { return c.expires }

func (c *claudeCredential) issuer() (string, string) { return "", "" }

// requestBody is claude's own refresh request (2.1.112 refreshOAuthToken):
// grant_type, refresh_token, client_id and scope, as JSON. The scope is the
// grant's own recorded scopes — never more than the login was issued.
func (c *claudeCredential) requestBody(clientID string) map[string]string {
	return map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": c.refresh,
		"client_id":     clientID,
		"scope":         strings.Join(c.scopes, " "),
	}
}

// apply mirrors claude's own handling of the reply: access_token is required,
// refresh_token defaults to the one just sent, expiresAt is now + expires_in
// seconds, and scope (when present) replaces scopes. Everything else in the
// file — plan metadata, verification stamps, MCP entries — is preserved.
func (c *claudeCredential) apply(resp map[string]any, now time.Time) ([]byte, time.Time, error) {
	access, ok := nonEmptyString(resp, "access_token")
	if !ok {
		return nil, time.Time{}, errors.New("the token endpoint's reply carried no access_token")
	}
	secs, ok := positiveSeconds(resp["expires_in"])
	if !ok {
		return nil, time.Time{}, errors.New("the token endpoint's reply carried no usable expires_in")
	}
	refresh := c.refresh
	if s, ok := nonEmptyString(resp, "refresh_token"); ok {
		refresh = s
	}
	expires := now.Add(time.Duration(secs) * time.Second)
	c.oauth["accessToken"] = access
	c.oauth["refreshToken"] = refresh
	c.oauth["expiresAt"] = json.Number(strconv.FormatInt(expires.UnixMilli(), 10))
	if s, ok := nonEmptyString(resp, "scope"); ok {
		var scopes []any
		for _, f := range strings.Fields(s) {
			scopes = append(scopes, f)
		}
		if len(scopes) > 0 {
			c.oauth["scopes"] = scopes
		}
	}
	data, err := encodeObject(c.doc)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, time.UnixMilli(expires.UnixMilli()), nil
}

func positiveSeconds(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if i, err := n.Int64(); err == nil {
		return i, i > 0
	}
	f, err := n.Float64()
	if err != nil || f < 1 {
		return 0, false
	}
	return int64(f), true
}

// ---- codex --------------------------------------------------------------

// codexRefreshInterval is codex's own fallback refresh rule for an access token
// whose JWT carries no exp: refresh when last_refresh is older than 8 days
// (0.174 TOKEN_REFRESH_INTERVAL).
const codexRefreshInterval = 8 * 24 * time.Hour

// codexCredential is codex's auth.json for a ChatGPT login: tokens.{id_token,
// access_token, refresh_token, account_id, …} and last_refresh. An API-key
// login has no tokens and does not rotate, so it is not brokered.
type codexCredential struct {
	doc       map[string]any
	tokens    map[string]any
	refresh   string
	expires   time.Time
	issuerURL string
	clientID  string
}

func parseCodex(doc map[string]any) (*codexCredential, error) {
	if mode, ok := doc["auth_mode"].(string); ok && mode != "" && !strings.EqualFold(mode, "chatgpt") {
		return nil, fmt.Errorf("auth_mode is %q, which af does not refresh", mode)
	}
	tokens, ok := doc["tokens"].(map[string]any)
	if !ok {
		return nil, errors.New("tokens is not an object (an API-key login does not rotate)")
	}
	access, ok := nonEmptyString(tokens, "access_token")
	if !ok {
		return nil, errors.New("tokens.access_token is not a non-empty string")
	}
	refresh, ok := nonEmptyString(tokens, "refresh_token")
	if !ok {
		return nil, errors.New("tokens.refresh_token is not a non-empty string (an access-only login cannot be refreshed)")
	}
	if _, ok := nonEmptyString(tokens, "id_token"); !ok {
		return nil, errors.New("tokens.id_token is not a non-empty string")
	}
	c := &codexCredential{doc: doc, tokens: tokens, refresh: refresh}
	if exp, ok := jwtExpiry(access); ok {
		c.expires = exp
	} else {
		last, ok := doc["last_refresh"].(string)
		t, err := time.Parse(time.RFC3339Nano, last)
		if !ok || err != nil {
			return nil, errors.New("the access token carries no expiry and last_refresh is not a timestamp")
		}
		c.expires = t.Add(codexRefreshInterval)
	}
	if prov, ok := tokens["oauth_provenance"].(map[string]any); ok {
		issuer, _ := prov["issuer"].(string)
		clientID, _ := prov["client_id"].(string)
		c.issuerURL = strings.TrimRight(strings.TrimSpace(issuer), "/")
		c.clientID = strings.TrimSpace(clientID)
	}
	return c, nil
}

func (c *codexCredential) expiry() time.Time { return c.expires }

func (c *codexCredential) issuer() (string, string) { return c.issuerURL, c.clientID }

// requestBody is codex's own refresh request (0.174 request_chatgpt_token_refresh
// via OAuthClient::refresh): client_id, grant_type and refresh_token, as JSON.
func (c *codexCredential) requestBody(clientID string) map[string]string {
	return map[string]string{
		"client_id":     clientID,
		"grant_type":    "refresh_token",
		"refresh_token": c.refresh,
	}
}

// apply mirrors codex's persist_tokens: each of id_token, access_token and
// refresh_token replaces the stored one when the reply carries it, and
// last_refresh becomes now. af requires an access_token — a reply without one
// refreshed nothing a session can use.
func (c *codexCredential) apply(resp map[string]any, now time.Time) ([]byte, time.Time, error) {
	access, ok := nonEmptyString(resp, "access_token")
	if !ok {
		return nil, time.Time{}, errors.New("the token endpoint's reply carried no access_token")
	}
	if id, ok := nonEmptyString(resp, "id_token"); ok {
		if strings.Count(id, ".") != 2 {
			return nil, time.Time{}, errors.New("the token endpoint's reply carried an id_token that is not a JWT")
		}
		c.tokens["id_token"] = id
	}
	c.tokens["access_token"] = access
	if s, ok := nonEmptyString(resp, "refresh_token"); ok {
		c.tokens["refresh_token"] = s
	}
	now = now.UTC()
	c.doc["last_refresh"] = now.Format(time.RFC3339Nano)
	expires, ok := jwtExpiry(access)
	if !ok {
		expires = now.Add(codexRefreshInterval)
	}
	data, err := encodeObject(c.doc)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, expires, nil
}

// jwtExpiry reads the exp claim of a JWT without verifying it — the token is
// the account's own, read from its own file, and the claim decides only when to
// refresh. ok is false for anything that is not a JWT with a numeric exp.
func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var claims map[string]any
	if dec.Decode(&claims) != nil {
		return time.Time{}, false
	}
	n, ok := claims["exp"].(json.Number)
	if !ok {
		return time.Time{}, false
	}
	exp, err := n.Int64()
	if err != nil || exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(exp, 0), true
}

// codexCredentialStore is agentaccount.CodexCredentialStore; a variable so a
// test can drive the unreadable-config arm.
var codexCredentialStore = agentaccount.CodexCredentialStore
