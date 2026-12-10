package session

import (
	"encoding/json"
	"fmt"
	"reflect"
)

// validatePulledCredential is the structural gate on the pull→commit: the
// digest and the CAS prove ORDERING — which copy is newer — but nothing about
// what the bytes ARE. Before this gate, the only content check a pulled file
// passed was "non-empty, no NUL": any listed host's user could write garbage,
// or another account's token, into their own scope and the pull would
// CAS-commit it into the registry — from where the reconcile fans it out into
// every sibling session's scope within a tick. A live fan-out needs a content
// gate, not just an ordering one.
//
// A pulled file is committed only when it looks like a REFRESH of the
// account's registry copy:
//
//   - it parses as the agent's format — a JSON object carrying the defining
//     keys of that credential file (accountCredentialRequiredKeys);
//   - it holds the SAME account identity: every scalar the registry copy
//     carries that is not a rotating secret must be present and equal on the
//     pulled side, recursively — account ids, emails, client ids, plans and
//     scopes do not change on a refresh; only the rotating secrets and their
//     lifetime stamps may differ (credentialMutableFields);
//   - it may ADD keys (an agent upgrade writes new fields); it may not drop
//     or rewrite an identity field — that is a different credential, not a
//     refresh.
//
// A refusal leaves the registry untouched and is logged — garbage and
// another account's token never reach a sibling session.
func validatePulledCredential(rel string, pulled, registry []byte) error {
	var pObj, rObj map[string]any
	if err := json.Unmarshal(pulled, &pObj); err != nil || pObj == nil {
		return fmt.Errorf("not a JSON object — a %s file is JSON", rel)
	}
	if err := json.Unmarshal(registry, &rObj); err != nil || rObj == nil {
		return fmt.Errorf("the registry's %s does not parse as a JSON object — cannot prove the pulled file refreshes the same account", rel)
	}
	for _, key := range accountCredentialRequiredKeys[rel] {
		if _, ok := pObj[key]; !ok {
			return fmt.Errorf("missing %q — not the format a %s file is written in", key, rel)
		}
	}
	if rel == "auth.json" {
		if _, key := pObj["OPENAI_API_KEY"]; !key {
			if _, tok := pObj["tokens"]; !tok {
				return fmt.Errorf("carries neither OPENAI_API_KEY nor tokens — not the format an auth.json file is written in")
			}
		}
	}
	return credentialSubset(rObj, pObj, "")
}

// accountCredentialRequiredKeys names, per synced credential file, the
// top-level keys the agent's format is defined around. It is deliberately the
// minimum — the shape a future agent version still writes — because refusing a
// real refresh wedges the sync just as badly as accepting a fake.
var accountCredentialRequiredKeys = map[string][]string{
	// Claude Code's OAuth credential file wraps everything it rotates in one
	// claudeAiOauth object.
	".credentials.json": {"claudeAiOauth"},
	// Gemini's Google OAuth2 token file.
	".gemini/oauth_creds.json": {"access_token", "refresh_token"},
	// Codex's auth.json is checked in code: it must carry OPENAI_API_KEY or a
	// tokens object (API-key and OAuth logins differ in shape).
	// gemini-credentials.json (a FileKeychain entry) and google_accounts.json
	// ({"active": "..."}) declare no keys here — the continuity rule binds
	// them alone.
}

// credentialMutableFields are the leaf names a credential refresh legitimately
// rewrites: the rotating secrets themselves and the stamps that describe their
// lifetime. Every other scalar is identity and must match.
var credentialMutableFields = map[string]bool{
	"access_token": true, "accessToken": true,
	"refresh_token": true, "refreshToken": true,
	"id_token": true, "token": true, "oauth_token": true,
	"expires": true, "expiresAt": true, "expires_at": true,
	"expires_in": true, "expiry": true, "expiry_date": true, "expiryDate": true,
	"last_refresh": true, "lastRefresh": true,
	"issued_at": true, "iat": true, "created": true, "created_at": true,
	"updated_at": true, "timestamp": true, "date": true, "session_state": true,
}

// credentialSubset requires every value the registry object holds to still be
// present in the pulled object and compatible: nested objects recurse with the
// same rule, arrays must be identical (a refresh does not reorder grants), and
// scalars must be equal unless the leaf names a rotating secret.
func credentialSubset(reg, pulled map[string]any, path string) error {
	for k, rv := range reg {
		pv, ok := pulled[k]
		if !ok {
			return fmt.Errorf("drops the %q field the account's credential carries", path+k)
		}
		switch rt := rv.(type) {
		case map[string]any:
			pt, ok := pv.(map[string]any)
			if !ok {
				return fmt.Errorf("replaces the %q object with a non-object", path+k)
			}
			if err := credentialSubset(rt, pt, path+k+"."); err != nil {
				return err
			}
		case []any:
			if !reflect.DeepEqual(rv, pv) {
				return fmt.Errorf("rewrites the %q list — not a refresh of the same account", path+k)
			}
		default:
			if credentialMutableFields[k] {
				// A rotating secret may take any new VALUE — but it keeps
				// its JSON type: a pulled null, object or number where the
				// registry held a string is not a refresh, it is a corrupted
				// credential the fan-out would carry to every sibling.
				if reflect.TypeOf(rv) != reflect.TypeOf(pv) {
					return fmt.Errorf("changes the type of the rotating field %q — not a refresh of the same account", path+k)
				}
				continue
			}
			if !reflect.DeepEqual(rv, pv) {
				return fmt.Errorf("changes the identity field %q — not a refresh of the same account", path+k)
			}
		}
	}
	return nil
}
