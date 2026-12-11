package session

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// validatePulledCredential is the content gate on the pull→commit: the digest
// and the CAS prove ORDERING — which copy is newer — but nothing about what the
// bytes ARE. A committed file fans out to every sibling session on the account
// within a tick, so before it reaches the registry it must look like a REFRESH
// of the account's registry copy:
//
//   - it parses as the agent's format, a top-level object carrying the keys
//     that format is defined around (accountCredentialRequiredKeys);
//   - it keeps the secrets the login authenticates with
//     (credentialSecretPaths): a refresh rewrites them, it never drops one;
//   - every value it shares with the registry copy keeps its JSON type: a
//     string that became a null, a number or an object is a corrupted
//     credential, and the fan-out would log every sibling out with it (a
//     registry null may be filled in — it held nothing to lose);
//   - it names the SAME account: each field that names an account
//     (credentialIdentityFields, credentialFileIdentityFields) that the
//     registry copy carries is present with the same value. Gemini's
//     oauth_creds.json names its account only inside the id_token JWT, an
//     opaque string the allowlist walk cannot reach, so the gate decodes that
//     JWT and binds its account claim the same way (credentialGeminiOAuthIdentity).
//
// Everything else may change on a refresh (#8319): the rotating secrets, every
// stamp describing their lifetime (expiresAt, last_refresh,
// subscriptionTypeVerifiedAt, …), plan metadata (subscriptionType,
// rateLimitTier) and grant lists (scopes). A refresh may add keys, the way an
// agent upgrade extends its file, and may drop keys that are neither identity
// nor a secret the login authenticates with.
// Treating every unknown scalar as identity — the rule before #8319 — refused
// claude's own refresh as soon as it restamped subscriptionTypeVerifiedAt, and
// the scope then converged to the registry's pre-refresh copy, whose refresh
// token the refresh had already spent: the account was logged out.
//
// What the gate defends, and what it does not. Under the sandbox parity model
// (#5571) a sandbox is the user's own compute, running their own agent, so
// the gate guards against CORRUPTION — garbage, a truncated or mistyped file —
// and an ACCIDENTAL account switch: a login to another account inside one
// session must not silently replace the credential every sibling uses. It is
// not a defence against a hostile sandbox. Whoever can write the scope can
// write a well-formed file that keeps the registry's identity fields and
// carries other secrets, and a format that names no account at all —
// claude's .credentials.json, in the shape Claude Code writes it — is checked
// for corruption only. Two files keep stricter rules: devin's
// credentials.toml, nothing in which rotates (credentialNeverRotates), and
// gemini's FileKeychain file, an opaque seal whose format is the only thing
// provable about it (geminiKeychainRel).
//
// A refusal leaves the registry untouched and is logged — garbage, and a
// credential that names another account, never reach a sibling session.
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
	if credentialNeverRotates[rel] {
		return credentialUnchanged(rel, rObj, pObj)
	}
	if err := credentialSameAccount(rel, rObj, pObj, ""); err != nil {
		return err
	}
	if rel == geminiOAuthCredsRel {
		if err := credentialGeminiOAuthIdentity(rObj, pObj); err != nil {
			return err
		}
	}
	if dropped := credentialDroppedSecret(rel, rObj, pObj); dropped != "" {
		return fmt.Errorf("drops the %q secret the account's credential authenticates with — a corrupted credential, not a refresh of the same account", dropped)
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

// credentialUnchanged is the whole gate for a file nothing in which rotates
// (credentialNeverRotates): the pulled object must decode to the registry's —
// no key dropped, no value changed, at any depth, and no key added. It names
// the first difference it finds, in sorted key order.
func credentialUnchanged(rel string, reg, pulled map[string]any) error {
	if diff := credentialChangedField(reg, pulled, ""); diff != "" {
		return fmt.Errorf("%s — nothing in a %s file rotates", diff, rel)
	}
	if added := credentialAddedField(reg, pulled, ""); added != "" {
		return fmt.Errorf("adds the %q field the account's credential does not carry — "+
			"nothing in a %s file rotates, so a pulled file may differ from the registry's only in how it is written", added, rel)
	}
	return nil
}

// credentialChangedField describes the first registry key, in sorted order and
// at any depth, that the pulled object drops or holds a different value for, or
// returns "" when every registry value is present and equal.
func credentialChangedField(reg, pulled map[string]any, path string) string {
	for _, k := range sortedCredentialKeys(reg) {
		pv, ok := pulled[k]
		if !ok {
			return fmt.Sprintf("drops the %q field the account's credential carries", path+k)
		}
		rt, rIsObj := reg[k].(map[string]any)
		pt, pIsObj := pv.(map[string]any)
		if rIsObj && pIsObj {
			if diff := credentialChangedField(rt, pt, path+k+"."); diff != "" {
				return diff
			}
			continue
		}
		if !reflect.DeepEqual(reg[k], pv) {
			return fmt.Sprintf("changes the %q field", path+k)
		}
	}
	return ""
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

// geminiOAuthCredsRel is gemini's Google OAuth2 token file. Unlike every other
// synced credential, the account its tokens authenticate as is not named by any
// top-level field the identity allowlist matches: it lives only inside the
// id_token JWT, an opaque string to a JSON walk. validatePulledCredential binds
// it by decoding that JWT (see credentialGeminiOAuthIdentity), so a token file
// for another Google account is refused the way a changed account_id is — the
// accidental account switch the gate exists to prevent (#8330).
const geminiOAuthCredsRel = ".gemini/oauth_creds.json"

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

// geminiOAuthIdentityFields are the claim names inside .gemini/oauth_creds.json's
// id_token JWT that name the Google account the tokens authenticate as: "sub" is
// the stable Google account id, "email" the account's address. The gate reads
// them out of the JWT payload (decodeJWTClaims) because the identity allowlist's
// leaf-name walk cannot reach them — the id_token is an opaque string to a JSON
// walk, and the file's account identity is sealed inside it.
var geminiOAuthIdentityFields = []string{"sub", "email"}

// credentialGeminiOAuthIdentity binds the account a .gemini/oauth_creds.json
// token file authenticates as. The file's account identity lives only inside
// its id_token JWT (geminiOAuthIdentityFields) — no top-level field the
// identity allowlist names carries it — so credentialSameAccount's walk proves
// nothing about which Google account the file belongs to, and without this
// binding a re-authentication to another account inside one session commits a
// foreign token file into the registry and fans it out to every sibling (#8330).
//
// The id_token payloads of the registry and the pulled copy are decoded (no
// signature verification — the goal is only to read the account claim, not to
// prove the token's provenance; the registry copy is already trusted). A pulled
// file whose claim names a DIFFERENT account is refused the way a changed
// account_id is. A pulled file whose id_token carries no account claim when the
// registry copy's does is refused too: a refresh keeps the JWT the login
// issued, and losing it is corruption, not a refresh. A registry copy that
// carries none (an older login shape) is not bound by this rule — the file
// falls to the rest of the gate, the way a format that names no account at all
// does.
func credentialGeminiOAuthIdentity(reg, pulled map[string]any) error {
	rClaims, bound := geminiOAuthClaims(reg)
	if !bound {
		return nil
	}
	pClaims, ok := geminiOAuthClaims(pulled)
	if !ok {
		return fmt.Errorf("the id_token carries no account claim — a refresh of this account's tokens keeps the one the login issued; not a refresh of the same account")
	}
	for _, claim := range geminiOAuthIdentityFields {
		rv := rClaims[claim]
		if rv == nil {
			continue
		}
		if pv := pClaims[claim]; !reflect.DeepEqual(rv, pv) {
			return fmt.Errorf("changes the identity claim %q in the id_token — not a refresh of the same account", claim)
		}
	}
	return nil
}

// geminiOAuthClaims decodes the id_token JWT payload of a .gemini/oauth_creds.json
// object and reports whether it carries any account-identity claim the gate
// binds on (geminiOAuthIdentityFields).
func geminiOAuthClaims(obj map[string]any) (map[string]any, bool) {
	tok, ok := obj["id_token"].(string)
	if !ok || tok == "" {
		return nil, false
	}
	claims, ok := decodeJWTClaims(tok)
	if !ok {
		return nil, false
	}
	for _, claim := range geminiOAuthIdentityFields {
		if claims[claim] != nil {
			return claims, true
		}
	}
	return nil, false
}

// decodeJWTClaims decodes the payload of a compact-serialization JWT (the
// middle, base64url-without-padding segment) as a JSON object, WITHOUT verifying
// the signature. The content gate uses it only to read an account-identity
// claim, not to prove the token's provenance: the registry copy is already
// trusted, and the gate's contract is to refuse a pulled copy that names a
// DIFFERENT account. ok is false when the token is not a three-segment JWT or
// its payload is not a JSON object.
func decodeJWTClaims(token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	return claims, claims != nil
}

// credentialAddedField names the first key, in sorted order and at any depth,
// that the pulled object carries and the registry's does not, or "" when it adds
// none. credentialChangedField has already proved every registry key is present
// with an equal value, so a nested object here is an object on both sides.
func credentialAddedField(reg, pulled map[string]any, path string) string {
	for _, k := range sortedCredentialKeys(pulled) {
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
	// it — so the file is closed to every change and every addition
	// (credentialNeverRotates).
	devinCredentialRel: {"windsurf_api_key"},
}

// credentialSecretPaths name, per synced credential file and by dotted path,
// the secrets a login authenticates with. A refresh rewrites each one; a pulled
// file that drops one the registry copy holds is corrupted — committing it
// would fan an unusable login out to every sibling — so it is refused, the way
// a secret that turned null or changed type is. They are paths, not leaf names:
// claude's file can also hold per-MCP-server OAuth entries with secrets of the
// same names, and removing such a server legitimately drops its entry. Only
// what the registry copy holds, non-null, binds the pulled file, so a login of
// another shape is never wedged: codex's API-key login holds OPENAI_API_KEY and
// no tokens object, its OAuth login tokens and a null OPENAI_API_KEY.
// gemini's oauth_creds.json needs no entry: its two secrets are its required
// keys (accountCredentialRequiredKeys).
var credentialSecretPaths = map[string][]string{
	".credentials.json": {"claudeAiOauth.accessToken", "claudeAiOauth.refreshToken"},
	"auth.json":         {"OPENAI_API_KEY", "tokens.access_token", "tokens.refresh_token", "tokens.id_token"},
}

// credentialDroppedSecret names the first secret path of rel's file that the
// registry object holds, non-null, and the pulled object does not hold at all,
// or "" when the pulled object keeps every one.
func credentialDroppedSecret(rel string, reg, pulled map[string]any) string {
	for _, path := range credentialSecretPaths[rel] {
		if rv, ok := credentialAtPath(reg, path); !ok || rv == nil {
			continue
		}
		if _, ok := credentialAtPath(pulled, path); !ok {
			return path
		}
	}
	return ""
}

// credentialAtPath looks a dotted path up through nested objects, reporting
// whether every step of it is present.
func credentialAtPath(obj map[string]any, path string) (any, bool) {
	var cur any = obj
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// credentialIdentityFields are the leaf names, at any depth of any synced
// credential file, that NAME an account: account, user and organization ids,
// email addresses, and the OAuth client a login was issued to. A refresh never
// rewrites one, so a pulled file that changes or drops one the registry copy
// carries is another account's credential, not a refresh of this one. The list
// is deliberately explicit (#8319): every field not on it may change on a
// refresh, so a field an agent adds later can never wedge the sync the way an
// unknown stamp did. Today codex's auth.json is the file that carries one
// (tokens.account_id); the others are the spellings an agent's file would use.
var credentialIdentityFields = map[string]bool{
	"account_id": true, "accountId": true,
	"account_uuid": true, "accountUuid": true,
	"organization_id": true, "organizationId": true,
	"organization_uuid": true, "organizationUuid": true,
	"user_id": true, "userId": true,
	"email": true, "emailAddress": true, "email_address": true,
	"client_id": true,
}

// credentialFileIdentityFields are identity fields whose name is too generic to
// be identity in every file, by dotted path within the one file that defines
// them: gemini's google_accounts.json records the signed-in account's email as
// "active", and it changes only when the user switches account.
var credentialFileIdentityFields = map[string][]string{
	".gemini/google_accounts.json": {"active"},
}

// credentialSameAccount is the gate for a file that rotates: every value the
// registry object holds that the pulled object also holds keeps its JSON type,
// recursively, and every identity field the registry object carries is present
// in the pulled object with an equal value. Anything else may change, be added,
// or be dropped — except a secret the login authenticates with, which
// credentialDroppedSecret refuses after this walk. A registry null may be filled in with any value — it held
// nothing a sibling could lose, and an identity field held as null names no
// account — but a value never becomes null or another type.
func credentialSameAccount(rel string, reg, pulled map[string]any, path string) error {
	for _, k := range sortedCredentialKeys(reg) {
		rv, field := reg[k], path+k
		pv, ok := pulled[k]
		if !ok {
			if id := credentialIdentityWithin(rel, rv, field, k); id != "" {
				return fmt.Errorf("drops the identity field %q — not a refresh of the same account", id)
			}
			continue
		}
		if credentialIsIdentity(rel, field, k) {
			if rv != nil && !reflect.DeepEqual(rv, pv) {
				return fmt.Errorf("changes the identity field %q — not a refresh of the same account", field)
			}
			continue
		}
		if rv != nil && reflect.TypeOf(rv) != reflect.TypeOf(pv) {
			return fmt.Errorf("changes the type of the %q field — a corrupted credential, not a refresh of the same account", field)
		}
		if rt, ok := rv.(map[string]any); ok {
			if err := credentialSameAccount(rel, rt, pv.(map[string]any), field+"."); err != nil {
				return err
			}
		}
	}
	return nil
}

// credentialIsIdentity reports whether the field at dotted path field, whose
// leaf name is k, names the account in file rel.
func credentialIsIdentity(rel, field, k string) bool {
	return credentialIdentityFields[k] || slices.Contains(credentialFileIdentityFields[rel], field)
}

// credentialIdentityWithin names the first identity field, in sorted order, at
// or below a value the pulled object dropped — the value itself when it is one,
// or one inside it when it is an object — or "" when the dropped value names no
// account. Dropping codex's whole tokens object drops its account_id with it.
func credentialIdentityWithin(rel string, v any, field, k string) string {
	if credentialIsIdentity(rel, field, k) {
		if v == nil {
			return ""
		}
		return field
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	for _, ck := range sortedCredentialKeys(obj) {
		if id := credentialIdentityWithin(rel, obj[ck], field+"."+ck, ck); id != "" {
			return id
		}
	}
	return ""
}

// sortedCredentialKeys is obj's keys in sorted order, so a refusal names the
// same field on every run.
func sortedCredentialKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
