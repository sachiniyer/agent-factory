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

// An input that is not exactly one JSON value has no trustworthy field
// boundaries. Redacting any smaller span would claim structure the JSON parser
// rejected, so the complete payload must be replaced regardless of which bytes
// happen to resemble a token field.
func TestRedactHookOutputTokensClosesOverParseOutcome(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "parsed value uses structural redaction",
			output: `{"message":"quota exceeded","token":"secret"}`,
			want:   `{"message":"quota exceeded","token":"[REDACTED]"}`,
		},
		{
			name:   "HTML characters in a diagnostic survive alongside token redaction",
			output: `{"error":"pod <ns>/<name> not found & retrying","token":"sek"}`,
			want:   `{"error":"pod <ns>/<name> not found & retrying","token":"[REDACTED]"}`,
		},
		{
			name:   "unparseable payload with token-like bytes is replaced",
			output: `{"message":"quota exceeded","token":"secret"} trailing bytes`,
			want:   "[REDACTED]",
		},
		{
			name:   "unparseable payload without token-like bytes is still replaced",
			output: "provisioning failed: quota exceeded",
			want:   "[REDACTED]",
		},
		{
			name:   "overwritten duplicate member cannot survive from raw input",
			output: `{"message":{"token":"overwritten-secret"},"message":"ok"}`,
			want:   `{"message":"ok"}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, redactHookOutputTokens(test.output, nil))
		})
	}
}

func TestRedactHookOutputTokensRecursesThroughSerializedJSON(t *testing.T) {
	document := `{"token":"nested-secret"}`
	for range 4 {
		encoded, err := json.Marshal(document)
		require.NoError(t, err)
		document = string(encoded)
	}

	assert.NotContains(t, redactHookOutputTokens(document, nil), "nested-secret")
}

// A serialized child that parses keeps the precise half of the policy: only the
// token field is replaced, and the surrounding diagnostic stays readable.
func TestRedactHookOutputTokensRedactsParsedSerializedChildrenPrecisely(t *testing.T) {
	assert.Equal(t,
		`{"message":"{\"reason\":\"quota exceeded\",\"token\":\"[REDACTED]\"}"}`,
		redactHookOutputTokens(`{"message":"{\"reason\":\"quota exceeded\",\"token\":\"nested-secret\"}"}`, nil))
}

// A string carrying no object opener — literal or escaped — cannot name a token
// field however often it is re-parsed, so it survives byte-exact. This is the
// half of the boundary that keeps a hook's diagnostics worth printing.
func TestRedactHookOutputTokensPreservesDiagnosticsWithoutObjectOpeners(t *testing.T) {
	tests := []struct {
		name   string
		output string
	}{
		{
			name:   "bracket-prefixed diagnostic",
			output: `{"message":"[INFO] connection failed"}`,
		},
		{
			name:   "quote-prefixed diagnostic",
			output: `{"message":"\"quoted diagnostic"}`,
		},
		{
			name:   "opener-prefixed token prose",
			output: `{"message":"[INFO] diagnostic says \"token\": unavailable"}`,
		},
		{
			name:   "timestamp-prefixed quoted token prose",
			output: `{"message":"[2026-08-25] diagnostic says \"token\": unavailable"}`,
		},
		{
			name:   "array-prefixed comma-delimited quoted token prose",
			output: `{"message":"[INFO, \"token\": unavailable]"}`,
		},
		{
			name:   "unterminated array of diagnostics",
			output: `{"message":"[warn, retrying"}`,
		},
		{
			name:   "plain sentence naming a token",
			output: `{"message":"the token was rejected by the endpoint"}`,
		},
		{
			// Byte-exact means byte-exact: a string that cannot carry an object is not
			// parsed at all, so it cannot come back whitespace-normalized either.
			name:   "numeric-looking string keeps its spacing",
			output: `{"code":" 42 "}`,
		},
		{
			name:   "serialized array of scalars keeps its spacing",
			output: `{"list":"[1, 2, 3]"}`,
		},
		{
			name:   "less-than and greater-than survival",
			output: `{"message":"a < b > c"}`,
		},
		{
			name:   "ampersand survival",
			output: `{"message":"connect & retry"}`,
		},
		{
			name:   "all three HTML characters together",
			output: `{"message":"a < b > c & d"}`,
		},
		{
			name:   "angle brackets around a resource name",
			output: `{"message":"pod <ns>/<name> not found"}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.output, redactHookOutputTokens(test.output, nil),
				"a string with no object opener must survive byte-exact")
		})
	}
}

// Every case here is a string the JSON parser rejected that still holds an
// object opener. The rule replaces the whole string rather than deciding which
// bytes were the secret, so each spelling below is closed by construction rather
// than by a scan that has to recognize it.
//
// The list is kept as regression evidence: every entry was reachable at some
// revision of the scanning fallback this rule replaced, and several leaked.
func TestRedactHookOutputTokensRedactsUnparseableStringsHoldingObjectOpeners(t *testing.T) {
	const want = `{"message":"[REDACTED]"}`
	tests := []struct {
		name   string
		output string
	}{
		{
			name:   "brace-prefixed diagnostic",
			output: `{"message":"{error}: bad config"}`,
		},
		{
			name:   "serialized document with trailing malformed bytes",
			output: `{"message":"{\"token\":\"trailing-secret\"} trailing"}`,
		},
		{
			name:   "truncated serialized document with an overwritten token member",
			output: `{"message":"{\"payload\":{\"token\":\"duplicate-secret\"},\"payload\":\"safe\""}`,
		},
		{
			name:   "malformed multiply serialized document with a token",
			output: `{"message":"\"{\\\"token\\\":\\\"deep-secret\\\"}\" trailing"}`,
		},
		{
			name:   "serialized document with a token after a syntax error",
			output: `{"message":"{\"level\":INVALID,\"token\":\"post-error-secret\"}"}`,
		},
		{
			name:   "serialized child with a token after a syntax error",
			output: `{"message":"{\"level\":INVALID,\"child\":\"{\\\"token\\\":\\\"nested-post-error-secret\\\"}\"}"}`,
		},
		{
			name:   "token after a raw newline in a malformed string",
			output: `{"message":"{\"message\":\"unterminated\n,\"token\":\"newline-secret\"}"}`,
		},
		{
			name:   "quoted token prose after a syntax error",
			output: `{"message":"{\"message\":\"diagnostic says \\\"token\\\": unavailable\""}`,
		},
		{
			name:   "serialized child followed by a colon after a syntax error",
			output: `{"message":"{\"level\":INVALID,\"child\":\"{\\\"token\\\":\\\"colon-secret\\\"}\": junk}"}`,
		},
		{
			name:   "truncated serialized child string with a token",
			output: `{"message":"{\"child\":\"{\\\"token\\\":\\\"truncated-string-secret\\\"}"}`,
		},
		{
			name:   "escaped serialized child after a raw newline",
			output: `{"message":"{\"message\":\"unterminated\n{\\\"token\\\":\\\"invalid-string-child-secret\\\"}\"}"}`,
		},
		{
			name:   "escaped serialized child before a later invalid escape",
			output: `{"message":"{\"message\":\"unterminated\n{\\\"token\\\":\\\"invalid-escape-secret\\\"}\\q\"}"}`,
		},
		{
			name:   "serialized token key split by a raw newline",
			output: `{"message":"{\"to\nken\":\"split-key-secret\"}"}`,
		},
		{
			name:   "serialized token escape split by a raw newline",
			output: `{"message":"{\"\\u00\n74oken\":\"split-escape-secret\"}"}`,
		},
		{
			name:   "malformed object whose first item is invalid",
			output: `{"message":"{INVALID,\"token\":\"first-secret\"}"}`,
		},
		{
			name:   "malformed array whose first item is invalid",
			output: `{"message":"[INVALID,{\"token\":\"first-array-secret\"}]"}`,
		},
		{
			name:   "escaped serialized child after an invalid escape",
			output: `{"message":"{\"message\":\"unterminated\n{error}\\q{\\\"token\\\":\\\"later-secret\\\"}\"}"}`,
		},
		{
			name:   "token key after a stray backslash",
			output: `{"message":"{\"a\":INVALID,\\\"token\":\"slash-secret\"}"}`,
		},
		{
			name:   "unicode-escaped object opener after a raw newline",
			output: `{"message":"{\"message\":\"unterminated\n\\u007b\\\"token\\\":\\\"unicode-open-secret\\\"}\"}"}`,
		},
		{
			name:   "serialized child opener immediately before a raw newline",
			output: `{"message":"{\"child\":\"{\n\\\"token\\\":\\\"brace-before-newline-secret\\\"}\"}"}`,
		},
		{
			name:   "token key after a malformed block comment",
			output: `{"message":"{/*comment*/\"token\":\"comment-secret\"}"}`,
		},
		{
			name:   "token key after a malformed line comment",
			output: `{"message":"{// comment\n\"token\":\"line-comment-secret\"}"}`,
		},
		{
			name:   "serialized token document after a byte order mark",
			output: `{"message":"\ufeff{\"token\":\"bom-secret\"}"}`,
		},
		{
			name:   "unicode-escaped object opener split by a raw newline",
			output: `{"message":"{\"message\":\"unterminated\n\\u00\n7b\\\"token\\\":\\\"split-opener-secret\\\"}\"}"}`,
		},
		{
			name:   "escaped token key quote split by a raw newline",
			output: `{"message":"{\"child\":\"{\\\n\"token\\\":\\\"split-quote-secret\\\"}\"}"}`,
		},
		{
			name:   "delimiter inside a quoted value before the token key",
			output: `{"message":"{\"a\":INVALID,\"b\":\"}\",\"token\":\"quoted-delimiter-secret\"}"}`,
		},
		{
			name:   "block comment between the token key and its colon",
			output: `{"message":"{INVALID,\"token\"/*comment*/:\"comment-colon-secret\"}"}`,
		},
		{
			name:   "line comment between the token key and its colon",
			output: `{"message":"{INVALID,\"token\"// comment\n:\"line-comment-colon-secret\"}"}`,
		},
		{
			name:   "serialized document behind a prose prefix",
			output: `{"message":"error: {\"token\":\"prose-prefix-secret\"}"}`,
		},
		{
			name:   "serialized document behind a prose line",
			output: `{"message":"provisioning failed\n{\"token\":\"prose-line-secret\"}"}`,
		},
		{
			name:   "doubly serialized object opener with no literal brace",
			output: `{"message":"\\u007b\\\"token\\\":\\\"double-serialized-secret\\\"\\u007d"}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, want, redactHookOutputTokens(test.output, nil))
		})
	}
}

// The rule reaches strings wherever they sit in the parsed document, not only
// under an object member.
func TestRedactHookOutputTokensRedactsSerializedObjectsInsideArrays(t *testing.T) {
	assert.Equal(t,
		`{"logs":["[INFO] starting","[REDACTED]"]}`,
		redactHookOutputTokens(`{"logs":["[INFO] starting","error: {\"token\":\"array-prose-secret\"}"]}`, nil))
}

// Codex on the #8236 credential review: the closed-set policy only knows
// fields NAMED token — a hook diagnostic that echoes an injected credential
// inside an ordinary string (`{"error":"provider rejected <value>"}`) kept it
// verbatim, and the value rode the captured output into the returned error or
// daemon log. Diagnostic copies now scrub the very values the run overlaid
// into the hook's environment — while the raw streams stay protocol data:
// Codex's follow-up showed an injected PORT=8080 scrubbed out of
// Stdout corrupting a valid `http://127.0.0.1:8080` endpoint echo and
// reaping the just-provisioned resource. Both halves are pinned here.
func TestHookRunnerScrubsInjectedValuesFromCapturedOutput(t *testing.T) {
	const secret = "prov-live-secret-9f4c2e"
	script := filepath.Join(t.TempDir(), "hook.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"+
		`echo '{"error":"provider rejected `+secret+`"}'`+"\n"+
		`echo 'quota trace `+secret+` again' >&2`+"\n"), 0o700))

	out, _, err := runHookScriptWithResolvedEnvironment(time.Minute, true, script, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PROVIDER_TOKEN", Source: remoteenv.SourceFile}, Value: secret}})
	require.NoError(t, err)

	// Raw streams keep the value — they are protocol, not diagnostics.
	assert.Contains(t, string(out.Stdout), secret)
	assert.Contains(t, string(out.Stderr), secret)

	// The diagnostic copy scrubs both streams, keeping their context.
	diag := string(out.CombinedDiagnostic())
	assert.NotContains(t, diag, secret,
		"an injected value must not survive in a captured diagnostic")
	assert.Contains(t, diag, "provider rejected")
	assert.Contains(t, diag, "quota trace")

	// An injected value inside the endpoint echo itself must not corrupt
	// protocol parsing — Codex's exact case: the diagnostic copy redacts,
	// the raw stdout still parses to the endpoint the launch needs.
	const port = "127.0.0.1:8080"
	epScript := filepath.Join(t.TempDir(), "endpoint.sh")
	require.NoError(t, os.WriteFile(epScript, []byte("#!/bin/sh\n"+
		`echo '{"url":"http://`+port+`","token":"t"}'`+"\n"), 0o700))
	epOut, _, err := runHookScriptWithResolvedEnvironment(time.Minute, true, epScript, "", nil, nil,
		[]remoteenv.Var{{Entry: remoteenv.Entry{Name: "PORT"}, Value: "8080"}})
	require.NoError(t, err)
	endpoint, sawJSON, violation := parseHookEndpoint(string(epOut.Stdout))
	require.Nil(t, violation)
	require.True(t, sawJSON)
	require.NotNil(t, endpoint, "an injected value inside the endpoint echo must not break the parse")
	assert.NotContains(t, string(epOut.CombinedDiagnostic()), "8080",
		"the diagnostic copy still scrubs the injected value")

	// And the direct helper honours the longest-first ordering so a value
	// that is a suffix of another cannot leave its tail visible.
	scrubbed := redactHookInjectedValues(
		[]byte("x super-secret-value and secret-value y"),
		[]remoteenv.Var{
			{Entry: remoteenv.Entry{Name: "SHORT"}, Value: "secret-value"},
			{Entry: remoteenv.Entry{Name: "LONG"}, Value: "super-secret-value"},
		})
	assert.Equal(t, "x "+hookOutputRedaction+" and "+hookOutputRedaction+" y", string(scrubbed))
}
