package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Go's encoder escapes `"`, `\`, control characters and U+2028/U+2029 even
// with SetEscapeHTML(false). A secret holding one of those bytes, used as a
// member name, decodes to its raw spelling but is re-emitted by af's own
// encoder in its escaped spelling — which a raw-bytes scrub of the re-encoded
// document cannot match (#8388 follow-up to #8395). Each case pins the secret
// absent in BOTH spellings.
var hookEscapedMemberSecrets = []struct {
	name    string
	secret  string
	escaped string // the JSON-escaped spelling, written out by hand
}{
	{name: "double quote", secret: `sk-qu"ote-9f4c2e`, escaped: `sk-qu\"ote-9f4c2e`},
	{name: "backslash", secret: `sk-back\slash-9f4c2e`, escaped: `sk-back\\slash-9f4c2e`},
	{name: "newline", secret: "sk-new\nline-9f4c2e", escaped: `sk-new\nline-9f4c2e`},
	{name: "tab", secret: "sk-ta\tb-9f4c2e", escaped: `sk-ta\tb-9f4c2e`},
	{name: "U+0001 control", secret: "sk-ctl\u0001rl-9f4c2e", escaped: `sk-ctl\u0001rl-9f4c2e`},
	{name: "U+2028 line separator", secret: "sk-ls\u2028ep-9f4c2e", escaped: `sk-ls\u2028ep-9f4c2e`},
}

// hookSerialize renders v the way a hook's JSON serializer would, so the
// captured stream holds the escaped spelling and the raw-stream scrub misses
// it.
func hookSerialize(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	require.NoError(t, err)
	return string(out)
}

func TestRedactHookOutputTokensScrubsEscapeRequiringSecretAsMemberName(t *testing.T) {
	for _, secret := range hookEscapedMemberSecrets {
		shapes := []struct {
			name   string
			output func(t *testing.T) string
		}{
			{name: "top-level member name", output: func(t *testing.T) string {
				return hookSerialize(t, map[string]any{secret.secret: "rotated", "error": "boom"})
			}},
			{name: "nested member name", output: func(t *testing.T) string {
				return hookSerialize(t, map[string]any{"error": map[string]any{"detail": map[string]any{secret.secret: "rotated"}}})
			}},
			{name: "substring of a member name", output: func(t *testing.T) string {
				return hookSerialize(t, map[string]any{"key=" + secret.secret + "&extra": "v"})
			}},
			{name: "member name inside a serialized string", output: func(t *testing.T) string {
				inner := hookSerialize(t, map[string]any{secret.secret: "rotated"})
				return hookSerialize(t, map[string]any{"error": inner})
			}},
		}
		for _, shape := range shapes {
			t.Run(secret.name+"/"+shape.name, func(t *testing.T) {
				injected := []remoteenv.Var{
					{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret.secret},
				}
				output := shape.output(t)
				require.NotContains(t, output, secret.secret,
					"fixture: the serializer must escape the secret so the raw-stream scrub misses it")

				byteScrubbed := redactHookInjectedValues([]byte(output), injected)
				redacted := redactHookOutputTokens(string(byteScrubbed), injected)

				assert.NotContains(t, redacted, secret.secret, "raw spelling survived")
				assert.NotContains(t, redacted, secret.escaped, "escaped spelling survived")
				assert.NotContains(t, redacted, hookSerializeInner(t, secret.escaped),
					"doubly escaped spelling survived")
				assert.Contains(t, redacted, hookOutputRedaction)
				assert.True(t, json.Valid([]byte(redacted)), "redacted output must stay valid JSON: %s", redacted)
			})
		}
	}
}

// hookSerializeInner is the escaped spelling escaped once more — how a
// member name inside a serialized string appears in the outer document.
func hookSerializeInner(t *testing.T, escaped string) string {
	t.Helper()
	quoted := hookSerialize(t, escaped)
	return quoted[1 : len(quoted)-1]
}

// The exact output for the top-level case: the member is redacted in place,
// its sibling and value stay readable.
func TestRedactHookOutputTokensRedactsEscapedSpellingPrecisely(t *testing.T) {
	const secret = "sk-qu\"ote\n-9f4c2e"
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "PROV_SECRET", Source: remoteenv.SourceFile}, Value: secret},
	}
	output := `{"sk-qu\"ote\n-9f4c2e":"rotated","error":"boom"}`

	redacted := redactHookOutputTokens(string(redactHookInjectedValues([]byte(output), injected)), injected)

	assert.Equal(t, `{"error":"boom","[REDACTED]":"rotated"}`, redacted)
}

// The minimum-length rule is decided on the raw value: a three-byte value is
// left alone even though its escaped spelling is four bytes long.
func TestRedactHookOutputTokensEscapedSpellingKeepsMinimumLength(t *testing.T) {
	injected := []remoteenv.Var{
		{Entry: remoteenv.Entry{Name: "SHORT", Source: remoteenv.SourceFile}, Value: "a\"b"},
	}
	output := `{"a\"b":"v"}`

	assert.Equal(t, output, redactHookOutputTokens(output, injected))
}

func TestHookJSONStringSpellingMatchesEncoder(t *testing.T) {
	for _, secret := range hookEscapedMemberSecrets {
		assert.Equal(t, secret.escaped, string(hookJSONStringSpelling(secret.secret)), secret.name)
	}
	// SetEscapeHTML(false): `&`, `<`, `>` keep their raw spelling.
	assert.Equal(t, "a&b<c>", string(hookJSONStringSpelling("a&b<c>")))
	assert.False(t, strings.ContainsAny(string(hookJSONStringSpelling("plain")), `"`))
}
