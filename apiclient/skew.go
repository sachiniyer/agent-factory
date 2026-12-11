package apiclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/apiproto"
)

// unknownFieldPattern matches the daemon's strict-decoder rejection. It requires
// encoding/json's exact wording — `json: unknown field "tab_id"` — rather than a
// loose "unknown field", so the only thing that can match is a real JSON request
// decode. Two near-misses this deliberately excludes: the config loader's strict
// pass is TOML and reports `unknown key`, and a daemon error that happened to
// quote user text must never be re-read as a skew and send someone to restart a
// perfectly healthy daemon.
var unknownFieldPattern = regexp.MustCompile(`json: unknown field "([^"]+)"`)

// VersionSkewError reports that the daemon rejected a request field this client
// sent, which means the daemon is OLDER than this client.
//
// The inference is sound rather than a guess. Every request this client sends
// carries agentproto.ClientVersionHeader, and a daemon that understands that
// header never strict-decodes an af client's body — it ignores fields it does
// not know. So a daemon that still answers "unknown field" is necessarily one
// built before that behavior existed, and the field it choked on is one this
// client's version added. Nothing else in the API produces this message shape.
//
// This exists because the raw message is a dead end for a user: a TUI reporting
// `malformed JSON request body: json: unknown field "tab_id"` names a field the
// user never typed, on a request they never wrote, and says nothing about what to
// do. The actual remedy — restart the daemon so it matches the binary on disk —
// is not derivable from it.
//
// Why the client must self-diagnose at all: the daemon is upgraded independently
// of its clients (#960), and the party that rejects the field is by definition a
// daemon that predates the tolerant decoder. Making the decoder forward-compatible
// therefore cannot help anyone already running an older daemon — only the client
// noticing and saying so can.
type VersionSkewError struct {
	// Field is the request field the daemon refused, e.g. "tab_id".
	Field string
	// Detail is the daemon's verbatim message, preserved for the log.
	Detail string
}

func (e *VersionSkewError) Error() string {
	if IsRemoteTarget() {
		// `af daemon restart` acts on THIS machine, so recommending it for a
		// remote daemon sends the operator to restart the wrong host (W9.4).
		return fmt.Sprintf(
			"the daemon at %s is out of date and rejected the %q field this client sent — upgrade and restart af on that host (%s), or use an af client that matches it (daemon said: %s)",
			skewTargetName(), e.Field, remoteRestartRemedy(), e.Detail)
	}
	return fmt.Sprintf(
		"daemon is out of date and rejected the %q field this client sent — restart it with `af daemon restart` (daemon said: %s)",
		e.Field, e.Detail)
}

// skewTargetName is the remote target as the operator typed it, falling back to
// a generic noun when the target is configured but unresolvable.
func skewTargetName() string {
	if url := RemoteTargetURL(); url != "" {
		return url
	}
	return "the configured remote target"
}

// remoteRestartRemedy is a remedy runnable FROM THIS CLIENT: it names the
// daemon's host (taken from the target URL) so the operator runs the restart
// there, not here.
func remoteRestartRemedy() string {
	if host := remoteTargetHost(); host != "" {
		return fmt.Sprintf("for example `ssh %s 'af upgrade && af daemon restart'`", host)
	}
	return "run `af upgrade && af daemon restart` on the daemon host"
}

func remoteTargetHost() string {
	u, err := url.Parse(RemoteTargetURL())
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// interpretEnvelopeError converts a daemon envelope error into a Go error,
// upgrading a provable version skew into an actionable VersionSkewError and
// passing everything else through verbatim so existing callers that match on
// daemon message text are unaffected.
//
// The two machine-readable outcome codes classify definitively only on a
// verified daemon answer — the web client's provenance rule (web/src/api.ts
// isDaemonRejection / isMutationCommittedError): a 502 or 504 is always an
// intermediary's answer no matter what the body carries, and a refusal code
// must also bear the daemon_rejected marker. Without those checks a proxy that
// forwarded the mutation could substitute or replay a project_rebound envelope
// and this client would report "nothing was written" for a request the daemon
// may have applied. An unverified outcome code is therefore an
// UnconfirmedHTTPResponseError — outcome unknown — never a definitive refusal
// or commit. On the local unix socket the checks are free: the daemon always
// sets the marker and never emits a gateway status, so a real daemon's answer
// always verifies.
func interpretEnvelopeError(route string, status int, envErr *apiproto.EnvelopeError) error {
	gatewayStatus := status == http.StatusBadGateway || status == http.StatusGatewayTimeout
	switch envErr.Code {
	case apiproto.ErrorCodeMutationCommitted:
		// A committed envelope omits daemon_rejected (daemon/httpserver.go), so
		// the gateway-status check is the whole provenance rule.
		if !gatewayStatus {
			return &mutationCommittedError{detail: envErr.Message, storedID: envErr.StoredID}
		}
	case apiproto.ErrorCodeProjectRebound:
		if envErr.DaemonRejected && !gatewayStatus {
			return &ProjectReboundError{Detail: envErr.Message}
		}
	case apiproto.ErrorCodeDaemonRestarting:
		// The daemon refused the request unrun because it is restarting; the
		// caller retries into its successor, by this code and not its text
		// (#7474).
		if envErr.DaemonRejected && !gatewayStatus {
			return &apiproto.LifecycleRefusal{Code: envErr.Code, Message: envErr.Message}
		}
	case apiproto.ErrorCodeMailRefusal, apiproto.ErrorCodeMailUnhandledCap:
		// A mail refusal's leads are daemon-composed text — the sandbox
		// response scrub can replace them, so the code is the category that
		// survives; `af mail` maps it back to its documented exit code
		// (#8235 PR 7). It is a considered refusal like the others:
		// daemon_rejected provenance, never a retry.
		if envErr.DaemonRejected && !gatewayStatus {
			return &MailOutcomeError{Code: envErr.Code, Message: envErr.Message}
		}
	default:
		if m := unknownFieldPattern.FindStringSubmatch(envErr.Message); m != nil {
			return &VersionSkewError{Field: m[1], Detail: envErr.Message}
		}
		return fmt.Errorf("%s", envErr.Message)
	}
	detail := envErr.Message
	if detail == "" {
		detail = fmt.Sprintf("envelope carried code %q without daemon provenance", envErr.Code)
	}
	return &UnconfirmedHTTPResponseError{Route: route, Status: status, Detail: detail}
}

// mutationCommittedError tells mutation callers that the daemon durably wrote
// their change before the reported follow-up failure. Its marker method keeps
// the classification usable through errors.Join and other wrappers.
type mutationCommittedError struct {
	detail   string
	storedID string
}

var _ apiproto.MutationCommittedError = (*mutationCommittedError)(nil)

func (e *mutationCommittedError) Error() string           { return e.detail }
func (e *mutationCommittedError) MutationCommitted() bool { return true }
func (e *mutationCommittedError) StoredID() string        { return e.storedID }

var _ apiproto.StoredIDCarrier = (*mutationCommittedError)(nil)

// IsMutationCommitted is apiproto.IsMutationCommitted under this package's name,
// so client callers classify an outcome without importing the wire package. The
// rule itself has one home; see apiproto/committed.go.
func IsMutationCommitted(err error) bool {
	return apiproto.IsMutationCommitted(err)
}

// MailOutcomeError is a mail route's refusal category decoded from the
// envelope code: mail_refusal or mail_unhandled_cap. The message may be the
// daemon's text or, for a sandbox credential, the scrub's fixed replacement —
// the CODE is the contract, and api/mail.go's exit-code mapping reads it.
type MailOutcomeError struct {
	Code    string
	Message string
}

func (e *MailOutcomeError) Error() string { return e.Message }

// RouteNotServedError reports that the daemon's 404 catch-all answered a
// /v1 route this client called. The catch-all's own sentence proves the route
// is absent from THAT daemon's table, so the daemon is older than this client.
//
// The inference is sound rather than a guess, and it is the reason this is a
// separate type from VersionSkewError. A handler CAN answer 404 — a create
// whose --parent names no session refuses with one — so status alone no
// longer separates "route absent" from "handler refused". What does is the
// catch-all's exact `unknown route "/v1/<path>"` envelope, which only the mux
// emits (daemon/httpserver.go) and only for a path no route registers.
//
// It exists because the two are opposite instructions to a caller. An envelope
// error is the daemon's considered answer and is final. A route that is not
// served means NOTHING happened server-side — which is exactly what `af config
// set --daemon-url` must be able to distinguish, because its only other option
// would be writing THIS machine's config file for a change the operator asked to
// make on another one (#3679). Collapsing both into a bare error is what would
// make that fallback look reasonable.
type RouteNotServedError struct {
	// Route is the request path that 404ed, e.g. "/v1/UnsetConfigValue".
	Route string
	// Detail is the daemon's verbatim `unknown route "…"` message.
	Detail string
}

func (e *RouteNotServedError) Error() string {
	if IsRemoteTarget() {
		return fmt.Sprintf("the daemon at %s does not serve %s (it answered 404: %s) — it is older than this client; upgrade and restart af on that host (%s)",
			skewTargetName(), e.Route, e.Detail, remoteRestartRemedy())
	}
	return fmt.Sprintf("daemon does not serve %s (it answered 404: %s)", e.Route, e.Detail)
}

// IsRouteNotServed reports whether err (or anything it wraps) is a
// RouteNotServedError — the route is missing from the daemon that answered, as
// opposed to present and refusing.
func IsRouteNotServed(err error) bool {
	var missing *RouteNotServedError
	return errors.As(err, &missing)
}

// UnconfirmedHTTPResponseError reports an unmarked intermediary response after
// a request was sent. It deliberately carries no "daemon rejected" or "route
// absent" classification: the intermediary cannot prove whether the handler ran.
type UnconfirmedHTTPResponseError struct {
	Route  string
	Status int
	Detail string
}

func (e *UnconfirmedHTTPResponseError) Error() string {
	return fmt.Sprintf("request to %s received an unverified HTTP %d response (%s); the request outcome could not be confirmed", e.Route, e.Status, e.Detail)
}

func routeNotServed404(raw []byte, route string, trustedLocalSocket bool) bool {
	var env struct {
		Error *apiproto.EnvelopeError `json:"error"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Error == nil {
		// With no envelope there is nothing to match the catch-all's sentence
		// against. The unix socket still has no intermediary — the peer bound
		// at the selected AF home's 0600 socket is the daemon — so a bare 404
		// there is a pre-envelope daemon's own catch-all answer. Remotely it
		// is an intermediary's and proves nothing.
		return trustedLocalSocket
	}
	// daemon_rejected alone cannot classify a 404: it marks EVERY error
	// envelope the daemon writes, a handler's refusal included. Only the
	// catch-all's own `unknown route "<this path>"` sentence proves the mux —
	// not a handler — answered, and binding it to the requested path keeps a
	// refusal whose text happens to name some other route from being read as
	// route absence.
	if env.Error.Message != fmt.Sprintf("unknown route %q", route) {
		return false
	}
	// On the socket the daemon's own envelope needs no further proof. Remote,
	// the daemon_rejected marker is what proves the answer is the daemon's;
	// the legacy clause keeps a pre-marker daemon's identical catch-all
	// envelope in — already bound to the path by the message check — and a
	// generic, mismatched, or non-envelope proxy 404 remains an
	// UnconfirmedHTTPResponseError.
	return trustedLocalSocket || env.Error.DaemonRejected || env.Error.Code == ""
}

// notServedDetail renders a 404 body for the refusal message: the daemon's own
// envelope message when it sent one (`unknown route "/v1/…"`), else a snippet of
// whatever an intermediary answered with. It is best-effort by construction:
// the daemon provenance marker decides the classification; this text describes it.
func notServedDetail(raw []byte) string {
	var env struct {
		Error *apiproto.EnvelopeError `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && env.Error != nil && env.Error.Message != "" {
		return env.Error.Message
	}
	return bodySnippet(raw)
}

// bodySnippetLimit caps how much of a non-envelope response body is quoted back.
// A proxy's 404 page is HTML and can be kilobytes; the first line is the part
// that identifies who answered.
const bodySnippetLimit = 200

// bodySnippet renders an unparseable response body for a human-readable error:
// whitespace-collapsed and truncated, so an nginx error page becomes a
// recognizable fragment rather than a wall of markup.
//
// The limit is a BYTE count (it is a cap on message size), but the cut is made
// on a rune boundary. A localized proxy error page is not ASCII, and slicing a
// Go string at an arbitrary byte index happily splits a multi-byte rune, so the
// naive form ends the message in an invalid fragment that renders as U+FFFD.
func bodySnippet(raw []byte) string {
	s := strings.Join(strings.Fields(string(raw)), " ")
	if s == "" {
		return "empty response body"
	}
	if len(s) <= bodySnippetLimit {
		return s
	}
	// Walk back to the start of the rune the limit lands inside. A rune is at
	// most 4 bytes, so this steps back 3 times at worst.
	cut := bodySnippetLimit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
