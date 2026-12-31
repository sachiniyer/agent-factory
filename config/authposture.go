package config

import "fmt"

// ListenerServesUnauthenticatedNetwork reports whether cfg would serve the
// daemon's full control API to network peers with NO authentication — the
// #2090 exposure.
//
// The predicate is deliberately two-term, not three. A reader reaching for
// network.require_loopback_token as a third safety term will be wrong, and the mistake
// is not obvious, so it is spelled out here:
//
//	daemon.webListenerPolicy sets tokenDisabled = !RequireToken, and
//	tokenDisabled SHORT-CIRCUITS the gate — it overrides loopbackExempt
//	(daemon/tcpserver.go, daemon/httpauth.go). So while network.require_token is
//	false, NOTHING authenticates anyone: network.require_loopback_token only ever
//	withdraws an exemption that a disabled token already made irrelevant.
//	Treating network.require_loopback_token = true as making a network bind safe
//	would report a listener that is wide open as a listener that is fine.
//
// So on a non-loopback bind the one question that matters is whether the token
// is on. Loopback binds are exempt (nothing off-box can reach them — the
// same-host trust the unix socket already grants), and an empty network.listen_addr
// disables the web server outright, exposing nothing.
//
// The loopback test is IsLoopbackListenAddr, the SAME predicate the daemon's
// token gate derives its policy from. Two definitions of "is this loopback"
// drifting apart is how a security check rots, so there is only one. "Loopback"
// means exactly 127.0.0.0/8, ::1, or localhost: every wildcard, private, and
// Tailscale (100.64.0.0/10) address is NON-loopback — a tailnet is a network
// like any other and gets no special case (#5137).
//
// This predicate is the ONE definition of the exposure. Every surface that
// mentions it — the daemon's startup warning (daemon/listener_reload.go),
// `af config set` (exposureWarning), `af doctor`, `af daemon status` — asks it
// rather than re-deriving the answer.
func ListenerServesUnauthenticatedNetwork(listenAddr string, requireToken bool) bool {
	if listenAddr == "" {
		return false // web server disabled — nothing is served at all
	}
	return !requireToken && !IsLoopbackListenAddr(listenAddr)
}

// ListenerBindRefusal returns the reason the daemon REFUSES to bind cfg's
// control-plane TCP listener, or "" when the posture is allowed (#5137).
//
// The refusal is exactly the exposure predicate above plus one term: the
// operator's explicit opt-in, network.allow_unauthenticated_network. A
// non-loopback bind with the token off is therefore refused BY DEFAULT —
// #2168 Phase 0's warn-and-serve posture is reversed by owner decision, because
// a warning is not a boundary: a listener that answers DeliverPrompt
// unauthenticated runs instructions through the operator's agents for anyone
// who can route to the address.
//
// The refusal is scoped to the TCP listener only. The daemon itself still
// starts, and the unix control socket is unaffected, so the TUI, CLI, and
// sessions keep working — breaking the whole install over a network posture
// would be worse than the exposure (and is exactly what crash-looped the
// autostart unit under #2090's process-level refusal, #2168 §1.2). Returning
// the reason as a string rather than a bool keeps the message identical on
// every surface that reports it — the startup log line, the `af config set`
// refusal, the `af doctor` FAIL, and `af daemon status` — so the remediation
// can never drift between them.
func ListenerBindRefusal(cfg *Config) string {
	if cfg == nil || !ListenerServesUnauthenticatedNetwork(cfg.ListenAddr, cfg.RequireToken) || cfg.AllowUnauthenticatedNetwork {
		return ""
	}
	return fmt.Sprintf("network.listen_addr %q is reachable from the network and network.require_token is false, so af's "+
		"full control API — including DeliverPrompt, which runs instructions through your agents — would be served to "+
		"anyone who can reach that address, with no authentication and no TLS · the TCP listener is refused; the daemon "+
		"itself still starts and the unix control socket still works, so the TUI, CLI, and sessions are unaffected · "+
		"fix one of: `af config set network.require_token true` to require a bearer token (`af token show` prints it), "+
		"`af config set network.listen_addr 127.0.0.1:8443` to serve this machine only, or `af config set "+
		"network.allow_unauthenticated_network true` to accept the risk explicitly", cfg.ListenAddr)
}

// ListenerExposureNotice returns the one-line operator notice for a config that
// serves the control API unauthenticated on a network interface (#2090), or ""
// when the posture is safe.
//
// Since #5137 this posture is reached ONLY through the explicit opt-in,
// network.allow_unauthenticated_network — without it the TCP listener is
// refused outright (ListenerBindRefusal), so this notice never describes a bind
// the operator did not deliberately ask for. The notice still matters on the
// opted-in bind: the exposure is real (the API this listener serves includes
// DeliverPrompt, which types instructions into a running agent and submits
// them, and an agent runs with the user's shell permissions), so it is still
// SAID — once, plainly, with the way to add auth.
//
// A string, not an error: every caller reports it rather than acting on it.
// The acting-on-it decision lives in ListenerBindRefusal — keeping this a
// string is what stops it growing a second refusal channel.
//
// Callers must emit this AT MOST ONCE per daemon start. It is deliberately not
// wired into any per-request or per-connection path: a warning repeated on
// every call is a warning nobody reads.
func ListenerExposureNotice(cfg *Config) string {
	// A refused bind serves nothing, so "af serves its full control API" would
	// be a lie: the refusal reason (ListenerBindRefusal) is the notice for that
	// posture, and surfaces pick it first. Gate here too so a caller that
	// forgets can never print the exposure half of a refused bind.
	if cfg == nil || !ListenerServesUnauthenticatedNetwork(cfg.ListenAddr, cfg.RequireToken) || ListenerBindRefusal(cfg) != "" {
		return ""
	}
	return fmt.Sprintf("network.listen_addr %q is reachable from the network and network.require_token is false, so af serves its "+
		"full control API — including DeliverPrompt, which runs instructions through your agents — to anyone who can "+
		"reach that address, with no authentication and no TLS · run `af config set network.require_token true` to require "+
		"a bearer token (`af token show` prints it), or `af config set network.listen_addr 127.0.0.1:8443` to serve this "+
		"machine only", cfg.ListenAddr)
}
