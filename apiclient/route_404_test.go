package apiclient

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// A 404 is ambiguous on the wire: the mux catch-all answers it for a route
// no table serves, and a handler answers it for a refusal that names its own
// status (a --parent miss on CreateSession, mail's unknown project). Only the
// catch-all's own `unknown route "<path>"` envelope means "the route is
// absent" — daemon_rejected alone cannot classify, because writeHTTPEnvelope
// stamps it on every refusal envelope too (#8253 play-test F1).

// envelopeStatusServer is routeServer with a status: it answers /v1/<method>
// with the given envelope at the given status through the same
// WriteEnvelope primitive the daemon uses, and leaves the catch-all
// answering the mux's own `unknown route` 404 so the two cases differ only
// in which of them the client called.
func envelopeStatusServer(t *testing.T, method string, status int, env apiproto.Envelope) *Client {
	t.Helper()
	sockPath := testguard.SocketPath(t, "daemon-http.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/"+method, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = apiproto.WriteEnvelope(w, env)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		e := apiproto.Failure(fmt.Sprintf("unknown route %q", r.URL.Path))
		e.Error.DaemonRejected = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, e)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return NewWithSocket(sockPath)
}

func markedRefusal(msg string) apiproto.Envelope {
	env := apiproto.Failure(msg)
	env.Error.DaemonRejected = true
	return env
}

// On the socket a refusal's 404 surfaces the refusal — never "daemon does
// not serve", which would send the operator to upgrade a healthy daemon.
func TestCall404_HandlerRefusalSurfacesVerbatim_LocalSocket(t *testing.T) {
	const refusal = "--parent names no session in this project: ghost"
	c := envelopeStatusServer(t, "CreateSession", http.StatusNotFound, markedRefusal(refusal))

	_, err := c.CreateSession(daemon.CreateSessionRequest{Title: "child", Parent: "ghost"})
	if err == nil || err.Error() != refusal {
		t.Fatalf("want the refusal verbatim, got %T: %v", err, err)
	}
	var notServed *RouteNotServedError
	if errors.As(err, &notServed) {
		t.Fatalf("a handler refusal must not classify as a missing route: %v", err)
	}
}

// The same socket's catch-all still proves route absence — a call to a path
// the daemon never registered keeps the "older than this client" answer.
func TestCall404_CatchAllStillMeansNotServed_LocalSocket(t *testing.T) {
	c := envelopeStatusServer(t, "CreateSession", http.StatusOK, apiproto.Success(daemon.CreateSessionResponse{}))

	// CreateSession is served; calling a method the mux never registered
	// lands on the catch-all — the genuine "route absent" case.
	err := c.call("INeverExisted", map[string]string{}, &struct{}{})
	var notServed *RouteNotServedError
	if !errors.As(err, &notServed) {
		t.Fatalf("want RouteNotServedError for an unregistered route, got %T: %v", err, err)
	}
}

// Remote, the same pair: the catch-all sentence is route absence, any other
// marked refusal envelope is the handler's own answer.
func TestCall404_RemoteClassifiesByTheCatchAllSentence(t *testing.T) {
	const refusal = "--parent names no session in this project: ghost"
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/CreateSession", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, markedRefusal(refusal))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		env := apiproto.Failure(fmt.Sprintf("unknown route %q", r.URL.Path))
		env.Error.DaemonRejected = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, env)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewRemote(srv.URL, "tok")
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	_, err = c.CreateSession(daemon.CreateSessionRequest{Title: "child", Parent: "ghost"})
	if err == nil || err.Error() != refusal {
		t.Fatalf("want the refusal verbatim, got %T: %v", err, err)
	}

	err = c.call("INeverExisted", map[string]string{}, &struct{}{})
	var notServed *RouteNotServedError
	if !errors.As(err, &notServed) {
		t.Fatalf("want RouteNotServedError for the catch-all answer, got %T: %v", err, err)
	}
}

// Remote, a 404 envelope WITHOUT the daemon_rejected marker cannot be told
// from an intermediary's imitation of one — the outcome stays unconfirmed
// rather than surfacing unverified text as the daemon's refusal.
func TestCall404_RemoteUnmarkedRefusalStaysUnconfirmed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/CreateSession", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = apiproto.WriteEnvelope(w, apiproto.Failure("--parent names no session in this project: ghost"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewRemote(srv.URL, "tok")
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	_, err = c.CreateSession(daemon.CreateSessionRequest{Title: "child", Parent: "ghost"})
	var unconfirmed *UnconfirmedHTTPResponseError
	if !errors.As(err, &unconfirmed) {
		t.Fatalf("an unmarked remote 404 must stay unconfirmed, got %T: %v", err, err)
	}
	var notServed *RouteNotServedError
	if errors.As(err, &notServed) {
		t.Fatal("an unmarked envelope is not the catch-all's provable answer")
	}
}

// Remote, a non-envelope 404 page is an intermediary's answer — unconfirmed,
// never "the daemon is older".
func TestCall404_RemoteNonEnvelopeStaysUnconfirmed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/CreateSession", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<html><body>nginx 404</body></html>"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewRemote(srv.URL, "tok")
	if err != nil {
		t.Fatalf("NewRemote: %v", err)
	}

	_, err = c.CreateSession(daemon.CreateSessionRequest{Title: "child"})
	var unconfirmed *UnconfirmedHTTPResponseError
	if !errors.As(err, &unconfirmed) {
		t.Fatalf("a proxy 404 page must stay unconfirmed, got %T: %v", err, err)
	}
}
