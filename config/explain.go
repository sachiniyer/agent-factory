package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// The explain surface (#2216): which config layers supplied an effective value.
// These are the ONE implementation of `af config get/list --explain`'s
// resolution, exported so every surface that answers the question — the CLI,
// the daemon's ExplainConfig route (which the web posts and the remote-target
// TUI reads), and the local TUI editor in-process — describes the same
// precedence rather than growing a second implementation of it.

// ExplainGlobalValue resolves one key's global-scope explanation — the same
// ResolvedValue `af config get <key> --explain` prints outside a project. It is
// the single entry point shared by the daemon's ExplainConfig route and the
// TUI's local read path: every manifest key resolves through the generic
// two-layer path, and a key no layer can explain reports as unknown.
func ExplainGlobalValue(keyPath string) (ResolvedValue, error) {
	resolved, err := ResolveGlobalConfig()
	if err != nil {
		return ResolvedValue{}, err
	}
	value, ok := resolved.ResolvedValuePath(keyPath)
	if !ok {
		return ResolvedValue{}, UnknownConfigKeyError(keyPath)
	}
	return value, nil
}

// ExplainRepoValue resolves one key's project-scoped explanation — the same
// ResolvedValue `af config get <key> --explain --repo <path>` prints. It is the
// explain half of EditorEntriesForRepo: an editor showing a project's rows must
// explain them in that project, or the trace contradicts the row it opened from.
func ExplainRepoValue(repo *RepoContext, keyPath string) (ResolvedValue, error) {
	resolved, err := ResolveConfigForRepoInspection(repo)
	if err != nil {
		return ResolvedValue{}, err
	}
	value, ok := resolved.ResolvedValuePath(keyPath)
	if !ok {
		return ResolvedValue{}, UnknownConfigKeyError(keyPath)
	}
	return value, nil
}

// FormatValue renders a resolved config value for human output: scalars bare
// (so `af config get default_program` prints exactly `claude`, script-friendly),
// composites as compact JSON. It is the one renderer the CLI's get/list output,
// --explain's values, and the TUI explain view share, so no surface spells the
// same value differently.
//
// FormatValueForKey is the key-aware counterpart: a cfgStringList leaf
// (isCommaListKey) renders as the comma-joined form `af config set` accepts back
// rather than JSON, so a get→set round-trip does not silently corrupt the list.
// Use FormatValueForKey anywhere the key is known; FormatValue remains the
// fallback when it is not (and for non-comma-list keys the two are identical).
func FormatValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

// FormatValueForKey renders a resolved config value for human output, keyed off
// the config key so a cfgStringList leaf (isCommaListKey) renders as the
// comma-joined form `af config set` accepts back rather than JSON. For every
// other key it is identical to FormatValue. It is the renderer `af config get`
// and `af config list` use for a typed value whose key is known, so a get→set
// round-trip is byte-identical for comma-list keys (cors_allowed_origins,
// allowed_hosts, limit_account_candidates, account_handoff.exclude_sessions).
func FormatValueForKey(key string, v any) string {
	if isCommaListKey(key) {
		if joined, ok := commaJoinStringList(key, v); ok {
			return joined
		}
	}
	return FormatValue(v)
}

// FormatExplainValue renders a value inside an explanation: an explicitly
// configured empty string stays visible as `""` — a bare blank would read as
// absent — while everything else prints as FormatValue.
func FormatExplainValue(value any) string {
	if text, ok := value.(string); ok && text == "" {
		return `""`
	}
	return FormatValue(value)
}

// FormatExplainValueForKey is the key-aware counterpart of FormatExplainValue: a
// cfgStringList leaf (isCommaListKey) renders as the comma-joined form (with an
// empty list shown as `""` to distinguish it from an absent value) rather than
// JSON, so the explain trace and the concise get output agree. For every other
// key it is identical to FormatExplainValue.
func FormatExplainValueForKey(key string, value any) string {
	if isCommaListKey(key) {
		if joined, ok := commaJoinStringList(key, value); ok {
			if joined == "" {
				return `""`
			}
			return joined
		}
	}
	return FormatExplainValue(value)
}

// commaJoinStringList renders a []string or []any-of-strings as a comma-joined
// string. The explain trace's candidate values come from map[string]any (TOML
// decode) which produces []any rather than []string, so both spellings are
// accepted. ok is false for any other type, leaving the caller to its fallback.
//
// ok is also false when the joined form would not round-trip back through the
// leaf setter exactly: an element containing a comma (the setter splits on
// commas), an element that splitListValue would alter (it trims surrounding
// whitespace and drops empty elements, so " work " or "" would silently change
// the list on the way back), an element the per-key leaf validator rejects
// (e.g. exclude_sessions titles containing brackets or quotes), or an element
// containing a control character (a whole-table value may carry one, and the
// raw join would write terminal control sequences where JSON marshaling would
// escape them). The comma form is returned only when re-splitting and re-validating the joined string
// reproduces every original element; otherwise the caller falls back to JSON —
// the unambiguous form that signals "use the whole-table form to set this back"
// rather than a value that looks round-trippable but is not.
func commaJoinStringList(key string, v any) (string, bool) {
	var list []string
	switch l := v.(type) {
	case []string:
		list = l
	case []any:
		parts := make([]string, len(l))
		for i, elem := range l {
			s, ok := elem.(string)
			if !ok {
				return "", false
			}
			parts[i] = s
		}
		list = parts
	default:
		return "", false
	}
	for _, s := range list {
		if strings.ContainsRune(s, ',') {
			return "", false
		}
		// A whole-table element may legally contain a control character (the
		// exclude_sessions validator rejects only trim-empty titles), and
		// emitting such a title raw would write terminal control sequences
		// verbatim through `config get` and the explain table — JSON marshaling
		// escapes them, and the TUI path strips them with explainSafe. Treat
		// control-bearing elements as non-representable so they keep the JSON
		// fallback instead of corrupting terminal output.
		if strings.ContainsFunc(s, unicode.IsControl) {
			return "", false
		}
	}
	joined := strings.Join(list, ",")
	roundTripped := splitListValue(joined)
	if len(roundTripped) != len(list) {
		return "", false
	}
	for i := range list {
		if roundTripped[i] != list[i] {
			return "", false
		}
	}
	if _, leaf, spec, ok := resolveSettable(key); ok && spec.validate != nil {
		if err := spec.validate(leaf, joined); err != nil {
			return "", false
		}
	}
	return joined, true
}

// ErrUnknownConfigKey matches every refusal UnknownConfigKeyError builds. A
// caller that must not echo arbitrary resolver errors to a remote client — the
// daemon's project explain — can still echo this one, because it names only
// the key the caller sent.
var ErrUnknownConfigKey = errors.New("unknown config key")

// unknownConfigKeyError tags a key refusal with ErrUnknownConfigKey without
// changing its text or hiding the retired-key error it carries.
type unknownConfigKeyError struct{ err error }

func (e *unknownConfigKeyError) Error() string   { return e.err.Error() }
func (e *unknownConfigKeyError) Unwrap() []error { return []error{e.err, ErrUnknownConfigKey} }

// UnknownConfigKeyError reports a key no manifest entry can explain, keeping
// the removed-key hints alongside the generic message so a user typing a
// removed spelling is told where it went rather than just "unknown".
func UnknownConfigKeyError(key string) error {
	if err := RetiredThemeKeyError(key); err != nil {
		return &unknownConfigKeyError{err}
	}
	if key == "auto_yes" {
		return &unknownConfigKeyError{RemovedAutoYesError()}
	}
	if removedRootAgentKey(key) {
		return &unknownConfigKeyError{RemovedRootAgentError()}
	}
	if removedPreviewListenAddrKey(key) {
		return &unknownConfigKeyError{errors.New(RemovedPreviewListenAddrMessage)}
	}
	return &unknownConfigKeyError{fmt.Errorf("unknown config key %q; run `af config list` to see all keys", key)}
}
