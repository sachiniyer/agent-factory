package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The raw-stream byte scrub (redactHookInjectedValues) matches only the
// value's literal bytes. A hook that emits its diagnostic through a JSON
// serializer escapes the value's non-ASCII, control, and special bytes
// (\uXXXX, \", \t, …), so the escaped spelling survives the byte scrub. The
// JSON parser in redactHookOutputTokens decodes those escapes back into the
// literal value; the traversal now scrubs the decoded string leaf, so every
// spelling that decodes to the secret is caught after parse — however the
// serializer shaped it. Each row below is a serializer-escape spelling that
// defeated the byte scrub before this second boundary existed.
func TestRedactHookOutputTokensScrubsJSONEscapedInjectedValues(t *testing.T) {
	tests := []struct {
		name    string
		secret  string
		output  string
		inField string
	}{
		{
			name:    "python ensure_ascii non-ASCII escape",
			secret:  "café-sécret-123",
			output:  `{"error":"provider rejected caf\u00e9-s\u00e9cret-123"}`,
			inField: "error",
		},
		{
			name:    "Go json.Marshal HTML-escape of ampersand",
			secret:  "p@ss&word-secret-9f4c2e",
			output:  `{"error":"provider rejected p@ss\u0026word-secret-9f4c2e"}`,
			inField: "error",
		},
		{
			name:    "Go json.Marshal HTML-escape of less-than",
			secret:  "p@ss<word-secret-9f4c2e",
			output:  `{"error":"provider rejected p@ss\u003cword-secret-9f4c2e"}`,
			inField: "error",
		},
		{
			name:    "control-char tab escape",
			secret:  "tab\tsecret-value-9f4c2e",
			output:  `{"error":"provider rejected tab\tsecret-value-9f4c2e"}`,
			inField: "error",
		},
		{
			name:    "control-char newline escape",
			secret:  "line\nsecret-value-9f4c2e",
			output:  `{"error":"provider rejected line\nsecret-value-9f4c2e"}`,
			inField: "error",
		},
		{
			name:    "double-quote escape",
			secret:  `"quote"secret-value-9f4c2e`,
			output:  `{"error":"provider rejected \"quote\"secret-value-9f4c2e"}`,
			inField: "error",
		},
		{
			name:    "backslash-escaped secret inside an array element",
			secret:  "café-sécret-123",
			output:  `{"logs":["starting","provider rejected caf\u00e9-s\u00e9cret-123"]}`,
			inField: "logs",
		},
		{
			name:    "escaped secret inside a nested object field",
			secret:  "café-sécret-123",
			output:  `{"detail":{"reason":"provider rejected caf\u00e9-s\u00e9cret-123"}}`,
			inField: "reason",
		},
		{
			name:    "literal unescaped echo is still scrubbed at the JSON boundary",
			secret:  "café-sécret-123",
			output:  `{"error":"provider rejected café-sécret-123"}`,
			inField: "error",
		},
		{
			name:    "escaped secret alongside a token field",
			secret:  "café-sécret-123",
			output:  `{"error":"provider rejected caf\u00e9-s\u00e9cret-123","token":"endpoint-token-9f4c2e"}`,
			inField: "error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			injected := []remoteenv.Var{
				{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: test.secret},
			}

			// Simulate the production pipeline: the byte scrub runs first over
			// the raw stream (it misses every escaped spelling), then the JSON
			// token policy + injected-string scrub runs on the byte-scrubbed
			// output.
			byteScrubbed := redactHookInjectedValues([]byte(test.output), injected)
			redacted := redactHookOutputTokens(string(byteScrubbed), injected)

			assert.NotContains(t, redacted, test.secret,
				"the decoded secret must not survive in the persisted output")
			assert.NotContains(t, redacted, "caf\\u00e9",
				"an escaped spelling that survives the byte scrub must not survive the JSON boundary either")
			assert.Contains(t, redacted, hookOutputRedaction,
				"a scrubbed value must leave the marker, not silence")
			assert.Contains(t, redacted, "provider rejected",
				"the surrounding diagnostic context must stay readable")
		})
	}
}

// A serialized JSON string nested inside a parent string field is itself
// decoded at the second traversal level. An escaped secret inside it is
// scrubbed after that inner decode, so a serializer that nested the secret
// two levels deep — both escaped — cannot leak it.
func TestRedactHookOutputTokensScrubsEscapedInjectedValueInNestedSerializedJSON(t *testing.T) {
	const secret = "café-sécret-123"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}

	// The outer JSON string value is itself a serialized JSON document whose
	// "error" field carries the escaped secret. After the outer decode the
	// inner document still holds the escaped spelling; the inner decode (the
	// serialized-object branch) unwinds \u00e9 into é, and the injected scrub
	// catches it there.
	inner := `{"error":"provider rejected caf\u00e9-s\u00e9cret-123"}`
	outer, err := json.Marshal(inner)
	require.NoError(t, err)
	document := `{"message":` + string(outer) + `}`

	redacted := redactHookOutputTokens(document, injected)
	assert.NotContains(t, redacted, secret)
	assert.NotContains(t, redacted, `caf\u00e9`)
	assert.Contains(t, redacted, hookOutputRedaction)
}

// An injected value whose own spelling carries an object opener must not bypass
// the fail-closed branch. The serialized-object decision is made on the original
// decoded string, before the injected scrub: were it made after, scrubbing the
// opener-bearing secret would replace the only `{` in a nested serialized string
// with [REDACTED], after which neither an opener nor a backslash survives, the
// string would be returned unchanged, and the token field inside it would
// persist (8362 review: with `{"url":""` injected, a nested
// `{"url":"","token":"endpoint-credential"}` became
// `[REDACTED],"token":"endpoint-credential"}` and kept the endpoint credential).
func TestRedactHookOutputTokensScrubsInjectedValueThatItselfOpensAnObject(t *testing.T) {
	const secret = `{"url":""`
	const token = "endpoint-credential-9f4c2e"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}

	// The outer JSON string field is itself a serialized object whose decoded
	// value opens with the injected secret and then names a token. The raw
	// stream escapes every `"` and `\`, so the byte scrub cannot match the
	// secret; the JSON boundary must catch it after the outer decode.
	inner := secret + `,"token":"` + token + `}`
	encoded, err := json.Marshal(inner)
	require.NoError(t, err)
	document := `{"endpoint":` + string(encoded) + `}`

	redacted := redactHookOutputTokens(document, injected)
	assert.Equal(t, `{"endpoint":"[REDACTED]"}`, redacted,
		"an opener-bearing injected secret must fail closed instead of exposing the token field it sits beside")
	assert.NotContains(t, redacted, token)
	assert.NotContains(t, redacted, secret)
	assert.Contains(t, redacted, hookOutputRedaction)
}

// An injected value can itself spell a member NAME of the nested serialized
// document a hook diagnostic carries (#8362 follow-up). With injected value
// `token`, a serializer that emitted the inner object's `token` key through a
// unicode escape (`to\u006b` + `en` -> `token`) defeats the raw-stream byte
// scrub; the JSON parser at the boundary then decodes the member name back to
// `token`, but if the byte scrub runs on that decoded string BEFORE the
// closed-set traversal, it renames the member to [REDACTED] outright, so the
// closed-set rule never sees a `token` field and the credential the member
// pointed at (`endpoint-credential`) persists in the redacted output. Walk the
// original structure first so the closed-set rule fires on the names the parser
// saw, then scrub the re-encoded bytes for any injected value that survived as
// a name rather than a leaf value.
func TestRedactHookOutputTokensScrubsInjectedValueThatSpellsAMemberName(t *testing.T) {
	const secret = "token"
	const credential = "endpoint-credential-9f4c2e"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}

	// The inner object's `token` member name is written through a unicode
	// escape (`\u006b` for the `k`), so the byte scrub cannot match `token`
	// verbatim; only the JSON decode restores the member name. The byte scrub
	// then runs over that decoded string, and would rename the member before
	// the closed-set saw it unless the closed-set traversal runs first.
	inner := `{"to\u006ben":"` + credential + `"}`
	encoded, err := json.Marshal(inner)
	require.NoError(t, err)
	document := `{"message":` + string(encoded) + `}`

	redacted := redactHookOutputTokens(document, injected)
	assert.NotContains(t, redacted, credential,
		"the credential under a token-named member whose spelling decodes from an injected value must not persist")
	assert.NotContains(t, redacted, secret,
		"the injected value seated as a member name must not survive either")
	assert.Contains(t, redacted, hookOutputRedaction)
}

// The injected scrub applies to string leaves only. A secret appearing as a
// JSON number, boolean, or null is not a string the parser decoded, so it is
// out of scope — but a purely numeric secret is also never escaped by a JSON
// serializer, so the byte-level scrub catches it. This pins the boundary: the
// second scrub is a defense against escape spellings, not a replacement for the
// byte scrub over the raw stream.
func TestRedactHookOutputTokensInjectedScrubLeavesNonStringValuesAlone(t *testing.T) {
	// A short (< 4 byte) injected value is never scrubbed — it cannot be told
	// apart from ordinary text. The JSON boundary respects the same floor.
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "TINY"}, Value: "abc"},
	}
	redacted := redactHookOutputTokens(`{"code":"abc-present"}`, injected)
	assert.Equal(t, `{"code":"abc-present"}`, redacted,
		"a sub-4-byte value must not be scrubbed at the JSON boundary either")
}

// An unparseable payload takes the fail-closed branch (the whole payload is
// replaced) regardless of the injected set, so an escaped secret inside
// malformed output is still caught — by replacement, not by decode.
func TestRedactHookOutputTokensFailsClosedOnUnparseableJSONWithEscapedSecret(t *testing.T) {
	const secret = "café-sécret-123"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}
	redacted := redactHookOutputTokens(
		`{"error":"rejected caf\u00e9-s\u00e9cret-123"} trailing garbage`, injected)
	assert.Equal(t, hookOutputRedaction, redacted)
	assert.NotContains(t, redacted, secret)
}

// When injected is nil (the closed-set token policy path used everywhere af does
// NOT have a resolved injected set), the decoded-string scrub is a no-op and
// behavior is unchanged: token fields are still redacted, and diagnostics
// without object openers still survive byte-exact.
func TestRedactHookOutputTokensNilInjectedIsNoOp(t *testing.T) {
	assert.Equal(t,
		`{"error":"provider rejected café-sécret-123","token":"[REDACTED]"}`,
		redactHookOutputTokens(`{"error":"provider rejected café-sécret-123","token":"endpoint-token-9f4c2e"}`, nil))

	assert.Equal(t,
		`{"message":"[INFO] connection failed"}`,
		redactHookOutputTokens(`{"message":"[INFO] connection failed"}`, nil))
}

// The end-to-end production pipeline: a hook script emits a JSON diagnostic
// whose serializer escaped the secret, the runner captures it, and the
// diagnostic copy that error strings and logs use scrubs the decoded value.
// This is the exact exploit scenario: the secret contains a JSON-escapable
// character, the hook emits well-formed JSON, and the first (byte) scrub
// misses the escaped spelling.
func TestHookRunnerScrubsJSONEscapedInjectedValuesFromCapturedOutput(t *testing.T) {
	const secret = "café-sécret-123"
	// The script echoes valid JSON with the secret in its python-ensure_ascii
	// spelling (\u00e9, \u00e9) — the byte scrub cannot match it.
	script := filepath.Join(t.TempDir(), "hook.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		`echo '{"error":"provider rejected caf\u00e9-s\u00e9cret-123"}'`+"\n"), 0o700))

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, true, script, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret}})
	require.NoError(t, err)

	// Raw streams keep the value — they are protocol, not diagnostics.
	assert.Contains(t, string(out.Stdout), `caf\u00e9`,
		"the raw stream carries the escaped spelling the byte scrub sees")

	// The diagnostic copy goes through the full pipeline: byte scrub
	// (misses the escaped spelling) then the JSON token policy with the
	// injected-string scrub (decodes \u00e9 and catches the secret).
	diag := string(out.CombinedDiagnostic())
	redacted := redactHookOutputTokens(diag, out.injected)
	assert.NotContains(t, redacted, secret,
		"the decoded secret must not survive in the persisted diagnostic")
	assert.NotContains(t, redacted, `caf\u00e9`,
		"the escaped spelling must not survive either")
	assert.Contains(t, redacted, "provider rejected")
	assert.Contains(t, redacted, hookOutputRedaction)

	// The error-suffix formatter (hookOutputSuffix) is the production entry
	// point that renders the diagnostic into a returned error; verify it too.
	suffix := hookOutputSuffix(out.CombinedDiagnostic(), out.injected)
	assert.NotContains(t, suffix, secret)
	assert.NotContains(t, suffix, `caf\u00e9`)
	assert.Contains(t, suffix, hookOutputRedaction)
}

// The JSON traversal scrubs decoded string leaves, but a member name decoded
// from an escape spelling (\u0031\u00323 -> 123) is not a leaf: it carries the
// secret though no string value does, and SetEscapeHTML(false) re-emits it
// verbatim as literal secret bytes. The post-encode scrub in
// redactHookJSONDocument catches it after re-encode — so a hook that
// serializes a map keyed by something containing the credential (a URL with
// ?api_key=…, a cache/profile entry keyed by the token) cannot persist it
// through an escape spelling, however the serializer shaped the escape.
// Before the post-encode scrub, every row below leaked the decoded secret
// as a member name in the outer document.
func TestRedactHookOutputTokensScrubsJSONEscapedInjectedSecretAsMemberName(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		output string
	}{
		{
			name:   "digit escape as top-level member name",
			secret: "sk-l1ve-abc123",
			output: `{"sk-l1ve-abc\u0031\u00323":"rotated","error":"boom"}`,
		},
		{
			name:   "digit escape as nested member name",
			secret: "sk-l1ve-abc123",
			output: `{"error":{"sk-l1ve-abc\u0031\u00323":"rotated"}}`,
		},
		{
			name:   "Go json.Marshal HTML-escape of ampersand in a member name",
			secret: "tok&en123",
			output: `{"tok\u0026en123":"v"}`,
		},
		{
			name:   "Python ensure_ascii non-ASCII escape in a member name",
			secret: "sk-l1ve-übc123",
			output: `{"sk-l1ve-\u00fcbc123":"v"}`,
		},
		{
			name:   "digit escape as member name alongside a token field",
			secret: "sk-l1ve-abc123",
			output: `{"sk-l1ve-abc\u0031\u00323":"rotated","error":"boom","token":"endpoint-token-9f4c2e"}`,
		},
		{
			name:   "escaped secret as a substring of a member name",
			secret: "sk-l1ve-abc123",
			output: `{"key=sk-l1ve-abc\u0031\u00323&extra":"v"}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			injected := []remoteenv.Var{
				{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: test.secret},
			}

			// Simulate the production pipeline: the byte scrub runs first over
			// the raw stream (it misses every escaped spelling), then the JSON
			// token policy + injected-value scrub runs on the byte-scrubbed
			// output.
			byteScrubbed := redactHookInjectedValues([]byte(test.output), injected)
			redacted := redactHookOutputTokens(string(byteScrubbed), injected)

			assert.NotContains(t, redacted, test.secret,
				"the decoded secret must not survive as a member name in the persisted output")
			assert.Contains(t, redacted, hookOutputRedaction,
				"a scrubbed member name must leave the marker, not silence")
		})
	}
}

// The exact reproduction from the bug report: an escaped secret as a top-level
// member name in the outer document. Before the post-encode scrub, the pipeline
// produced `{"error":"boom","sk-l1ve-abc123":"rotated"}` — secret in plaintext.
// After the fix, the decoded key is re-emitted and then scrubbed by the
// post-encode pass, leaving the redaction marker in its place. The non-secret
// sibling key and the value under the leaked key both stay readable, pinning
// that the fix redacts precisely rather than failing closed wholesale.
func TestRedactHookOutputTokensScrubsEscapedSecretAsTopLevelMemberName(t *testing.T) {
	const secret = "sk-l1ve-abc123"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}

	// The serializer escaped `1` and `2` as \u0031 and \u0032, so the byte scrub
	// shares no bytes with the decoded secret and passes through untouched.
	byteScrubbed := redactHookInjectedValues([]byte(`{"sk-l1ve-abc\u0031\u00323":"rotated","error":"boom"}`), injected)
	redacted := redactHookOutputTokens(string(byteScrubbed), injected)

	assert.Equal(t, `{"error":"boom","[REDACTED]":"rotated"}`, redacted,
		"an escaped member name that decodes to the secret must be redacted after re-encode")
	assert.NotContains(t, redacted, secret)
}

// A literal (unescaped) secret as a member name is already caught by the raw
// byte scrub (the first boundary). The post-encode scrub must not regress this
// case: it should remain redacted, not double-replaced or corrupted.
func TestRedactHookOutputTokensScrubsLiteralSecretAsMemberName(t *testing.T) {
	const secret = "sk-l1ve-abc123"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}

	// No escape spelling: the byte scrub catches the secret directly, so the
	// key is already [REDACTED] when the JSON parser sees it; the re-encoder
	// sorts [REDACTED] (0x5B) before `error` (0x65), unlike the escaped case
	// where the decoded key sorts after `error` and the post-encode scrub
	// replaces it in place.
	byteScrubbed := redactHookInjectedValues([]byte(`{"sk-l1ve-abc123":"rotated","error":"boom"}`), injected)
	redacted := redactHookOutputTokens(string(byteScrubbed), injected)

	assert.Equal(t, `{"[REDACTED]":"rotated","error":"boom"}`, redacted,
		"a literal member name caught by the byte scrub must stay redacted after the JSON boundary")
	assert.NotContains(t, redacted, secret)
}

// The same end-to-end pipeline for the Go json.Marshal spelling: the secret
// contains an ampersand, which Go's encoder escapes as \u0026.
func TestHookRunnerScrubsGoMarshalEscapedInjectedValuesFromCapturedOutput(t *testing.T) {
	const secret = "p@ss&word-secret-9f4c2e"
	script := filepath.Join(t.TempDir(), "hook.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		`echo '{"error":"provider rejected p@ss\u0026word-secret-9f4c2e"}'`+"\n"), 0o700))

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, true, script, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret}})
	require.NoError(t, err)

	redacted := redactHookOutputTokens(string(out.CombinedDiagnostic()), out.injected)
	assert.NotContains(t, redacted, secret)
	assert.NotContains(t, redacted, `p@ss\u0026word`)
	assert.Contains(t, redacted, "provider rejected")
	assert.Contains(t, redacted, hookOutputRedaction)
}

// The exploit scenario from the bug report: a hook script emits well-formed JSON
// whose serializer escaped the secret's bytes in a member NAME position
// (\u0031\u00323 for "123"). The byte scrub misses the escaped spelling, so the
// JSON boundary's post-encode scrub must catch the decoded key after re-encode.
// This exercises the production order — CombinedDiagnostic (byte scrub) then
// redactHookOutputTokens (JSON boundary) then hookOutputSuffix (error
// formatter) — verifying both the diagnostic copy and the error suffix.
func TestHookRunnerScrubsJSONEscapedInjectedSecretAsMemberName(t *testing.T) {
	const secret = "sk-l1ve-abc123"
	// The script echoes valid JSON with the secret in its python-ensure_ascii
	// spelling (\u0031, \u0032 for "1", "2") as a member NAME — the byte scrub
	// cannot match it.
	script := filepath.Join(t.TempDir(), "hook.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		`echo '{"sk-l1ve-abc\u0031\u00323":"rotated","error":"boom"}'`+"\n"), 0o700))

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, true, script, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret}})
	require.NoError(t, err)

	// Raw streams keep the escaped spelling — they are protocol, not diagnostics.
	assert.Contains(t, string(out.Stdout), `\u0031`,
		"the raw stream carries the escaped spelling the byte scrub sees")

	// The diagnostic copy goes through the full pipeline: byte scrub
	// (misses the escaped spelling) then the JSON token policy with the
	// injected-value post-encode scrub (decodes the key and catches the
	// secret after re-encode).
	diag := string(out.CombinedDiagnostic())
	redacted := redactHookOutputTokens(diag, out.injected)
	assert.NotContains(t, redacted, secret,
		"the decoded secret must not survive as a member name in the persisted diagnostic")
	assert.Contains(t, redacted, hookOutputRedaction)
	// The non-secret sibling and the value under the leaked key stay readable.
	assert.Contains(t, redacted, "boom")
	assert.Contains(t, redacted, "rotated")

	// The error-suffix formatter (hookOutputSuffix) is the production entry
	// point that renders the diagnostic into a returned error; verify it too.
	suffix := hookOutputSuffix(out.CombinedDiagnostic(), out.injected)
	assert.NotContains(t, suffix, secret,
		"the error suffix must not contain the decoded secret as a member name")
	assert.Contains(t, suffix, hookOutputRedaction)
}
