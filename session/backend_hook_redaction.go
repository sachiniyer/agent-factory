package session

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
)

const hookOutputRedaction = remoteenv.ScrubMarker

// redactHookInjectedValues removes this run's injected values from captured
// hook output before the output leaves the runner (#8236, Codex review) —
// the hook backend's slice of the one scrubber every backend shares:
// remoteenv.ScrubInjectedValues. The closed-set token policy below guards
// values af does NOT know: an endpoint's "token" field, or an unparseable
// payload whole. The injected set is the opposite — af resolved these
// values itself, so a hook diagnostic that echoes one verbatim
// (`{"error":"provider rejected <value>"}`) is scrubbed literally, in either
// stream.
//
// This byte-level pass is the first of TWO injected-value boundaries: it
// matches the value's literal bytes in the raw captured stream. A JSON
// serializer escapes a value's non-ASCII, control, and special bytes
// (\uXXXX, \", \t, …), so the escaped spelling survives this pass and lives
// on in a well-formed JSON diagnostic. The second boundary is in
// redactHookOutputTokens: the JSON traversal there scrubs the DECODED string
// value — what the parser actually saw — so any spelling that decodes to the
// secret is caught after parse, however it was shaped.
func redactHookInjectedValues(stream []byte, injected []remoteenv.Var) []byte {
	return remoteenv.ScrubInjectedValues(stream, injected)
}

// redactHookOutputTokens applies a closed-set policy to hook output that will
// be persisted in an error:
//
//   - Exactly one complete JSON value has trustworthy structure, so token fields
//     can be replaced precisely.
//   - Every other non-empty payload has no trustworthy field boundaries, so the
//     complete payload is replaced.
//
// The second case deliberately does not scan for token-looking bytes. Once the
// JSON parser rejects an input, locating a smaller value inside it would mean
// guessing at the same open-ended JSON grammar that repeatedly leaked new input
// shapes. Over-redacting an error payload is safer than persisting a guessed
// partial redaction.
//
// injected is the same closed set redactHookInjectedValues operates on, carried
// here because the JSON parser DECODES a value's escape spellings (\uXXXX, \",
// \t) back into the literal bytes the raw-stream scrub could not match. The
// traversal scrubs each decoded string leaf, so a hook that emitted its
// diagnostic through a JSON serializer — escaped however the serializer chose
// — cannot persist the secret by spelling it differently than the byte scrub
// looked for.
func redactHookOutputTokens(output string, injected []remoteenv.Var) string {
	if strings.TrimSpace(output) == "" {
		return output
	}

	redacted, parsed := redactHookJSONDocument(output, injected)
	if !parsed {
		return hookOutputRedaction
	}
	return redacted
}

// redactHookJSONDocument accepts exactly one complete JSON value. json.Valid is
// intentionally the admission check: Decoder.Decode alone accepts a valid value
// followed by trailing malformed bytes, which would put an unparseable payload
// back into the supposedly precise branch.
func redactHookJSONDocument(document string, injected []remoteenv.Var) (string, bool) {
	value, parsed := decodeHookJSONDocument(document)
	if !parsed {
		return "", false
	}

	value, _ = redactHookJSONValue(value, injected)
	// Always re-encode, even when traversal found no surviving token field. The
	// decoder collapses duplicate object members; returning the original bytes
	// would resurrect an overwritten earlier member that traversal could not see.
	encodedBytes, err := encodeHookJSON(value)
	if err != nil {
		// Values produced by encoding/json are marshalable, but fail closed if that
		// invariant ever changes rather than returning the original token.
		return hookOutputRedaction, true
	}
	encoded := string(encodedBytes)
	// The traversal scrubs decoded string leaves, but member names are not
	// leaves: a key decoded from an escape spelling (\u0031\u00323 -> 123)
	// carries the secret though no string leaf does, and SetEscapeHTML(false)
	// re-emits it verbatim. Scrub the re-encoded bytes against the injected
	// set so the outer document's escape-spelled member names are caught after
	// decode — the same scrub the nested-serialized-string branch applies to
	// its re-encoded bytes (#8362 follow-up: escaped member names survived
	// both boundaries because the raw-stream scrub can only match literal
	// bytes and the traversal never compared keys to the injected set).
	//
	// The encoder still escapes some bytes even with SetEscapeHTML(false) —
	// `"`, `\`, control characters and U+2028/U+2029 — so a secret holding
	// one of them appears here only in its escaped spelling. Scrub that
	// spelling too, as this same encoder produces it (#8388 follow-up).
	encoded = scrubHookEncodedInjectedValues(encoded, injected)
	return encoded, true
}

// encodeHookJSON is the one encoder configuration redaction re-emits JSON
// with. hookJSONStringSpelling depends on it being the only one: the escaped
// spelling it scrubs must be byte-identical to what this produces.
func encodeHookJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Keep legal JSON bytes such as &, <, and > verbatim so redaction does not
	// rewrite content merely because it round-tripped through the document encoder.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// hookJSONStringSpelling returns the bytes encodeHookJSON emits for value as
// a JSON string, without the surrounding quotes: the spelling an injected
// value takes inside af's own re-encoded output, member names included.
func hookJSONStringSpelling(value string) []byte {
	encoded, err := encodeHookJSON(value)
	if err != nil || len(encoded) < 2 {
		return nil
	}
	return encoded[1 : len(encoded)-1]
}

// scrubHookEncodedInjectedValues scrubs injected values out of text that
// encodeHookJSON produced, in both their raw and their JSON-escaped spelling.
// Use it only on re-encoded output: on a raw stream the escaped spelling is
// not af's own and the raw-only redactHookInjectedValues applies.
func scrubHookEncodedInjectedValues(encoded string, injected []remoteenv.Var) string {
	if len(injected) == 0 {
		return encoded
	}
	return string(remoteenv.ScrubInjectedValuesAndSpellings([]byte(encoded), injected, hookJSONStringSpelling))
}

func decodeHookJSONDocument(document string) (any, bool) {
	if !json.Valid([]byte(document)) {
		return nil, false
	}

	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func redactHookJSONValue(value any, injected []remoteenv.Var) (any, bool) {
	switch value := value.(type) {
	case map[string]any:
		changed := false
		for key, child := range value {
			if strings.EqualFold(key, "token") {
				value[key] = hookOutputRedaction
				changed = true
				continue
			}
			redacted, childChanged := redactHookJSONValue(child, injected)
			if childChanged {
				value[key] = redacted
				changed = true
			}
		}
		return value, changed
	case []any:
		changed := false
		for index, child := range value {
			redacted, childChanged := redactHookJSONValue(child, injected)
			if childChanged {
				value[index] = redacted
				changed = true
			}
		}
		return value, changed
	case string:
		// The raw-stream scrub (redactHookInjectedValues) matches literal
		// bytes only, so a JSON serializer's escape spellings (\uXXXX, \",
		// \t, …) survive it. The decoder just unwound exactly those escapes,
		// so a decoded string this far carries the value's literal bytes —
		// scrub the closed set against what the parser actually saw. This is
		// the second injected-value boundary, and it is the robust one: it
		// scrubs every spelling that decodes to the secret without having to
		// enumerate the shapes a serializer might emit.
		//
		// When the string may itself carry a serialized object, sanitize the
		// nested structure on the ORIGINAL bytes FIRST. The closed-set rule
		// redacts a "token" member name only while that name survives; an
		// injected value can spell itself like such a member (e.g. an
		// injected value `token`), and scrubbing injected values before the
		// closed-set traversal would rename that member to [REDACTED] — after
		// which the document still parses cleanly, but the field the rule
		// redacts is gone and the credential it pointed at persists
		// (#8362 follow-up: the decoded inner `{"token":"endpoint-credential"}`
		// survived as `{"[REDACTED]":"endpoint-credential"}`). Recursing into
		// the original keeps the closed-set rule on the names the parser saw;
		// the byte scrub afterward still catches an injected value that sat as
		// a member name rather than a leaf value.
		mayCarrySerializedObject := hookStringMayCarrySerializedObject(value)
		if !mayCarrySerializedObject {
			// No object opener: cannot name a token field however often it is
			// re-parsed, so keep it byte-exact — scrub injected values against
			// this decoded leaf only, without re-encoding the unrelated bytes.
			changed := false
			if len(injected) > 0 {
				if scrubbed := string(remoteenv.ScrubInjectedValues([]byte(value), injected)); scrubbed != value {
					value = scrubbed
					changed = true
				}
			}
			return value, changed
		}
		redacted, parsed := redactHookJSONDocument(value, injected)
		if !parsed {
			// Held an opener but would not parse as a single JSON value: the
			// open-ended JSON grammar hunt starts here, so over-redact rather
			// than guess at a partial structure.
			return hookOutputRedaction, true
		}
		// The recursive redact scrubbed injected values in the string leaves it
		// parsed; member names are not leaves, so a name spelled like an
		// injected secret (or an injected value appearing inside a member name)
		// survives the recursive scrub. redactHookJSONDocument now scrubs the
		// re-encoded bytes for exactly this case, so the scrub below is a
		// defense-in-depth passthrough: it costs nothing, and the guarantee is
		// security-critical.
		changed := redacted != value
		if scrubbed := scrubHookEncodedInjectedValues(redacted, injected); scrubbed != redacted {
			redacted = scrubbed
			changed = true
		}
		return redacted, changed
	default:
		return value, false
	}
}

// hookStringMayCarrySerializedObject reports whether a string the JSON parser
// rejected could still be carrying a serialized object, and with it a token
// field.
//
// A token field exists only inside an object, and an object needs a `{`. That
// byte reaches an unparseable string in exactly two spellings: literally, or
// escaped for a serialization layer this decode did not unwrap — `{`, or a
// `{` behind further backslashes. A backslash is the only way to write the
// second, so `{` and `\` together close the set: a string holding neither cannot
// name a token field however many times it is re-parsed, and survives
// byte-exact. That keeps ordinary diagnostics — "[INFO] connection failed",
// "quota exceeded", `he said "token": no` — readable in the error.
//
// The inverse is deliberately blunt. Once a rejected string does hold an object
// opener, this replaces the whole string instead of hunting for the token field
// inside it. That hunt is the open-ended half of the JSON grammar — escapes,
// truncation, raw controls, duplicate members, comments, recovery after a syntax
// error — and each round of hardening it received answered one spelling while
// leaving the next one reachable. Absence of evidence is not the property a
// redaction boundary can be built on, so the boundary is drawn where the parser
// stops instead: over-redacting a brace-bearing diagnostic costs a line of
// context, and under-redacting one persists a credential.
func hookStringMayCarrySerializedObject(value string) bool {
	return strings.ContainsAny(value, `{\`)
}
