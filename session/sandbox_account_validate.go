package session

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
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
//     refresh. A file nothing in which rotates (credentialNeverRotates) may
//     not add one either.
//
// A refusal leaves the registry untouched and is logged — garbage and
// another account's token never reach a sibling session.
func validatePulledCredential(rel string, pulled, registry []byte) error {
	if rel == geminiKeychainRel {
		// This file is not decodable into fields at all: the whole document is
		// ONE AES-256-GCM seal, so its own format check is the only gate that
		// exists for it (see validateGeminiKeychainBlob for what that can and
		// cannot prove).
		return validateGeminiKeychainBlob(pulled)
	}
	format := credentialFormat(rel)
	pObj, ok := decodeCredentialObject(format, pulled)
	if !ok {
		return fmt.Errorf("not a %s object — a %s file is %s", format, rel, format)
	}
	rObj, ok := decodeCredentialObject(format, registry)
	if !ok {
		return fmt.Errorf("the registry's %s does not parse as a %s object — cannot prove the pulled file refreshes the same account", rel, format)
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
	if err := credentialSubset(rObj, pObj, ""); err != nil {
		return err
	}
	if credentialNeverRotates[rel] {
		if added := credentialAddedField(rObj, pObj, ""); added != "" {
			return fmt.Errorf("adds the %q field the account's credential does not carry — "+
				"nothing in a %s file rotates, so a pulled file may differ from the registry's only in how it is written", added, rel)
		}
		// credentialSubset lets a leaf named like a rotating secret change
		// value; in a file that never rotates, no leaf may.
		if !reflect.DeepEqual(rObj, pObj) {
			return fmt.Errorf("changes a field of the account's credential — nothing in a %s file rotates", rel)
		}
	}
	return nil
}

// credentialNeverRotates names the synced credential files nothing in which
// rotates, so a pulled copy is a refresh only when it decodes to the registry's
// own object — a re-serialization of the same credential.
//
// devin's credentials.toml is one: its API token does not expire, and every
// optional key its format defines redirects that token rather than refreshing
// it — api_server_url, devin_api_url and devin_webapp_host name where the key is
// sent, update_manifest_url where devin's updater downloads its next binary, and
// dangerously_skip_plugin_authentication turns a check off. The additive rule
// every other credential file gets would let a listed host write any of those
// into its own scope and have the commit carry it to every session on the
// account, the daemon box's own devin sessions included, since they read the
// registry copy directly. Refusing an addition costs nothing: the registry's
// copy is a valid file for any devin version, so the scope converging back to
// it loses no login.
//
// The extra strictness costs nothing on any path: commitPulledCredential runs
// this same gate inside the write-back CAS on every commit path (#8287), so a
// never-rotates file's refreshes still commit and its redirects still refuse.
var credentialNeverRotates = map[string]bool{
	devinCredentialRel: true,
}

// geminiKeychainRel is gemini's FileKeychain file — and it is unlike every
// other synced credential: the WHOLE file is one AES-256-GCM seal,
// "<ivHex>:<authTagHex>:<ciphertextHex>" (gemini-cli's FileKeychain at
// packages/core/src/services/fileKeychain.ts). The service→account→password
// map lives INSIDE the ciphertext, sealed with a key scrypt-derived from the
// WRITING machine's hostname+username — so nothing the gate can do locally
// distinguishes a real re-seal (a refresh) from another account's file: there
// is no JSON, no field, no claim to read. What it CAN prove is the sealed
// format itself, and that is the rule — a pulled file that is not a
// well-formed seal is garbage the registry never holds; one that is, commits
// as a refresh, with the residual transplant risk documented in #8287's review
// (same-hostname+username siblings are the only sessions that could ever
// decrypt it anyway).
const geminiKeychainRel = ".gemini/gemini-credentials.json"

// validateGeminiKeychainBlob is the complete gate for the FileKeychain file:
// three lowercase-hex fields — a GCM IV (12 or 16 bytes, per gemini-cli's own
// compatibility tests), a 16-byte auth tag, and a non-empty even-length
// ciphertext.
func validateGeminiKeychainBlob(data []byte) error {
	blob := strings.TrimSpace(string(data))
	parts := strings.Split(blob, ":")
	if len(parts) != 3 {
		return fmt.Errorf("not a FileKeychain seal — a %s file is one \"iv:authTag:ciphertext\" blob", geminiKeychainRel)
	}
	hexN := func(s string, n ...int) bool {
		for _, want := range n {
			if len(s) == want {
				_, err := hex.DecodeString(s)
				return err == nil
			}
		}
		return false
	}
	switch {
	case !hexN(parts[0], 24, 32):
		return fmt.Errorf("the FileKeychain seal's iv is not a 12- or 16-byte hex field")
	case !hexN(parts[1], 32):
		return fmt.Errorf("the FileKeychain seal's auth tag is not a 16-byte hex field")
	case len(parts[2]) == 0 || len(parts[2])%2 != 0:
		return fmt.Errorf("the FileKeychain seal's ciphertext is not even-length hex")
	default:
		if _, err := hex.DecodeString(parts[2]); err != nil {
			return fmt.Errorf("the FileKeychain seal's ciphertext is not hex")
		}
	}
	return nil
}

// credentialAddedField names the first key, in sorted order and at any depth,
// that the pulled object carries and the registry's does not, or "" when it adds
// none. credentialSubset has already proved every registry key is present with
// the same kind of value, so a nested object here is an object on both sides.
func credentialAddedField(reg, pulled map[string]any, path string) string {
	keys := make([]string, 0, len(pulled))
	for k := range pulled {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rv, ok := reg[k]
		if !ok {
			return path + k
		}
		rt, rIsObj := rv.(map[string]any)
		pt, pIsObj := pulled[k].(map[string]any)
		if rIsObj && pIsObj {
			if added := credentialAddedField(rt, pt, path+k+"."); added != "" {
				return added
			}
		}
	}
	return ""
}

// credentialFormat is the encoding a synced credential file is written in: JSON
// for every agent but devin, whose credentials.toml is TOML.
func credentialFormat(rel string) string {
	if rel == devinCredentialRel {
		return "TOML"
	}
	return "JSON"
}

// decodeCredentialObject parses a credential file as its format's top-level
// object, reporting false for anything else. A TOML document is always a table,
// so an empty or comment-only one decodes to an empty object, and the
// required-key check is what refuses it.
func decodeCredentialObject(format string, data []byte) (map[string]any, bool) {
	var obj map[string]any
	var err error
	if format == "TOML" {
		err = toml.Unmarshal(data, &obj)
	} else {
		err = json.Unmarshal(data, &obj)
	}
	return obj, err == nil && obj != nil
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
	// google_accounts.json ({"active": "..."}) declares no keys here — the
	// continuity rule binds it alone; gemini-credentials.json declares none
	// because it is not decodable at all (geminiKeychainRel below).
	//
	// devin's credentials.toml: windsurf_api_key is the one field devin
	// requires ("missing field `windsurf_api_key`" otherwise, 3000.17.16).
	// Nothing in it rotates — devin's API token does not expire, and the
	// optional api_server_url / devin_webapp_host / devin_api_url /
	// update_manifest_url / dangerously_skip_plugin_authentication redirect
	// it — so none is in credentialMutableFields, and the file is closed to
	// additions as well (credentialNeverRotates).
	devinCredentialRel: {"windsurf_api_key"},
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
