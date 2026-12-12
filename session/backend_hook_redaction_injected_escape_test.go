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

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, script, "", nil, nil,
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

// The same end-to-end pipeline for the Go json.Marshal spelling: the secret
// contains an ampersand, which Go's encoder escapes as \u0026.
func TestHookRunnerScrubsGoMarshalEscapedInjectedValuesFromCapturedOutput(t *testing.T) {
	const secret = "p@ss&word-secret-9f4c2e"
	script := filepath.Join(t.TempDir(), "hook.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		`echo '{"error":"provider rejected p@ss\u0026word-secret-9f4c2e"}'`+"\n"), 0o700))

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, script, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret}})
	require.NoError(t, err)

	redacted := redactHookOutputTokens(string(out.CombinedDiagnostic()), out.injected)
	assert.NotContains(t, redacted, secret)
	assert.NotContains(t, redacted, `p@ss\u0026word`)
	assert.Contains(t, redacted, "provider rejected")
	assert.Contains(t, redacted, hookOutputRedaction)
}
