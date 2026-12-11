package credbroker

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Access-token-only copies (#8340).
//
// An off-box scope — a listed host, an opted-in hook sandbox — never holds a
// refresh token for a rotating agent, of any kind: not the account login's,
// and not the per-MCP-server OAuth entries claude keeps in the same file,
// which rotate the same way. It gets the account's file with every refresh
// token removed, so an agent there cannot spend one at all; the daemon is the
// account's only refresher, and the reconcile pushes each new access token
// into the scope.
//
// What each agent does with such a copy is read from its own source (#8340's
// design note):
//
//   - claude 2.1.112 accepts a claudeAiOauth with an accessToken and no
//     refreshToken — the shape it builds itself for CLAUDE_CODE_OAUTH_TOKEN —
//     and its proactive refresh returns before taking a lock or touching the
//     network when there is no refresh token. It re-reads .credentials.json
//     when the file's mtime changes and adopts a pushed token; on a 401 it
//     re-reads storage, and with no newer token the request fails as
//     unauthenticated.
//   - codex 0.174's TokenData.refresh_token is a required String, so a copy
//     without the key does not load at all: it is blanked to "" instead. At
//     its own threshold codex first re-reads auth.json and adopts a changed
//     file without contacting the endpoint; only an unchanged file leads to a
//     request, which with "" carries no secret.

// AccessOnly derives the copy of a rotating agent's credential file an off-box
// scope receives: the account's own file with every refresh token removed —
// deleted for claude (at any depth: claudeAiOauth and every mcpOAuth entry),
// blanked to "" for codex, whose format requires the key. Everything else is
// kept. The result is deterministic for the same input, so its digest is a
// stable baseline for the reconcile.
//
// It fails closed: a file it cannot parse, a claude file with no claudeAiOauth
// access token, or a result that still carries a refresh-token value is an
// error, and the caller refuses to send rather than send a refresh token
// off-box. An error names a field, never a value.
func AccessOnly(agent string, data []byte) ([]byte, error) {
	if !Rotating(agent) {
		return nil, fmt.Errorf("agent %q is not brokered", agent)
	}
	doc, err := decodeObject(data)
	if err != nil {
		return nil, err
	}
	switch agent {
	case Claude:
		oauth, ok := doc["claudeAiOauth"].(map[string]any)
		if !ok {
			return nil, errors.New("claudeAiOauth is not an object")
		}
		if _, ok := nonEmptyString(oauth, "accessToken"); !ok {
			return nil, errors.New("claudeAiOauth.accessToken is not a non-empty string")
		}
		stripRefreshTokens(doc, func(m map[string]any, k string) { delete(m, k) })
	case Codex:
		stripRefreshTokens(doc, func(m map[string]any, k string) { m[k] = "" })
	}
	if path := refreshTokenPath(doc, ""); path != "" {
		return nil, fmt.Errorf("%s still carries a refresh token after stripping", path)
	}
	return encodeObject(doc)
}

// isRefreshTokenKey matches every spelling of a refresh-token field the agents
// use — refreshToken, refresh_token — case-insensitively. Fields that merely
// mention a refresh (codex's last_refresh stamp) do not match.
func isRefreshTokenKey(k string) bool {
	n := strings.ToLower(strings.ReplaceAll(k, "_", ""))
	return n == "refreshtoken"
}

// stripRefreshTokens applies strip to every refresh-token field at any depth,
// in objects and in objects inside arrays.
func stripRefreshTokens(v any, strip func(map[string]any, string)) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if isRefreshTokenKey(k) {
				strip(t, k)
				continue
			}
			stripRefreshTokens(child, strip)
		}
	case []any:
		for _, child := range t {
			stripRefreshTokens(child, strip)
		}
	}
}

// refreshTokenPath names the first refresh-token field still holding a value
// (anything but absent, null or ""), or "".
func refreshTokenPath(v any, path string) string {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(t) {
			child := t[k]
			p := k
			if path != "" {
				p = path + "." + k
			}
			if isRefreshTokenKey(k) {
				if s, ok := child.(string); child == nil || (ok && s == "") {
					continue
				}
				return p
			}
			if found := refreshTokenPath(child, p); found != "" {
				return found
			}
		}
	case []any:
		for i, child := range t {
			if found := refreshTokenPath(child, fmt.Sprintf("%s[%d]", path, i)); found != "" {
				return found
			}
		}
	}
	return ""
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// shared holds one Broker per agent-factory home, so every caller in the
// process — the daemon's loop, a sync-in that refreshes first, a resume —
// shares one warning de-duplication and one view of the status file.
var shared sync.Map // home -> *Broker

// Shared is the process's broker for home.
func Shared(home string) *Broker {
	if b, ok := shared.Load(home); ok {
		return b.(*Broker)
	}
	b, _ := shared.LoadOrStore(home, New(home))
	return b.(*Broker)
}
