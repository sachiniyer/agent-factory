package webpush

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakePushService is an httptest TLS server standing in for a push service:
// it records each request and decrypts the body with the device's key.
type fakePushService struct {
	*httptest.Server
	mu       sync.Mutex
	status   int
	header   http.Header
	bodies   [][]byte
	requests []*http.Request
}

func newFakePushService(t *testing.T) *fakePushService {
	f := &fakePushService{status: http.StatusCreated, header: http.Header{}}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.requests = append(f.requests, r)
		status := f.status
		for k, v := range f.header {
			w.Header()[k] = v
		}
		f.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(f.Close)
	return f
}

// device is a browser's side of a subscription.
type device struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func newDevice(t *testing.T) device {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return device{key: k, auth: auth}
}

func (d device) subscription(endpoint string) Subscription {
	return Subscription{
		Endpoint: endpoint,
		P256dh:   base64.RawURLEncoding.EncodeToString(d.key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(d.auth),
	}
}

// testClient trusts the fake service and lets it be reached on loopback: the
// guard is replaced here only, and TestGuardRefusesLoopbackEndpoint proves the
// production client refuses the same server.
func testClient(t *testing.T, f *fakePushService) *Client {
	t.Helper()
	keys, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(f.Certificate())
	return newClient(keys, func(netip.Addr) bool { return true },
		func(string, string, syscall.RawConn) error { return nil }, &tls.Config{RootCAs: pool})
}

func TestSendDeliversAnEncryptedMessage(t *testing.T) {
	f := newFakePushService(t)
	c := testClient(t, f)
	d := newDevice(t)
	res := c.Send(context.Background(), d.subscription(f.URL+"/push/abc"), []byte(`{"title":"hi"}`), 4*time.Hour)
	if res.Err != nil || res.Status != http.StatusCreated {
		t.Fatalf("send = %+v", res)
	}
	r := f.requests[0]
	for k, want := range map[string]string{"Content-Encoding": "aes128gcm", "TTL": "14400", "Urgency": "high"} {
		if got := r.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	authz := r.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "vapid t=") || !strings.Contains(authz, ", k="+c.keys.PublicKey()) {
		t.Fatalf("authorization = %q", authz)
	}
	jwt := strings.TrimPrefix(strings.SplitN(authz, ",", 2)[0], "vapid t=")
	claims, err := base64.RawURLEncoding.DecodeString(strings.Split(jwt, ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(claims), `"sub":"https://github.com/sachiniyer/agent-factory"`) ||
		!strings.Contains(string(claims), `"aud":"`+f.URL+`"`) {
		t.Fatalf("claims = %s", claims)
	}
	if got := decryptForTest(t, f.bodies[0], d.key, d.auth); string(got) != `{"title":"hi"}` {
		t.Fatalf("decrypted = %q", got)
	}
}

func TestSendClassifiesResponses(t *testing.T) {
	f := newFakePushService(t)
	c := testClient(t, f)
	sub := newDevice(t).subscription(f.URL + "/push/abc")
	for _, tc := range []struct {
		status            int
		retryAfter        string
		gone, retry, fail bool
		wait              time.Duration
	}{
		{status: 201},
		{status: 410, gone: true, fail: true},
		{status: 404, gone: true, fail: true},
		{status: 429, retryAfter: "7", retry: true, fail: true, wait: 7 * time.Second},
		{status: 503, retry: true, fail: true},
		{status: 302, fail: true},
		{status: 400, fail: true},
	} {
		f.mu.Lock()
		f.status = tc.status
		f.header = http.Header{}
		if tc.retryAfter != "" {
			f.header.Set("Retry-After", tc.retryAfter)
		}
		if tc.status == 302 {
			f.header.Set("Location", "https://127.0.0.1/elsewhere")
		}
		f.mu.Unlock()
		res := c.Send(context.Background(), sub, []byte("x"), time.Hour)
		if res.Gone != tc.gone || res.Retry != tc.retry || (res.Err != nil) != tc.fail || res.RetryAfter != tc.wait {
			t.Errorf("status %d: %+v", tc.status, res)
		}
		if res.Err != nil && strings.Contains(res.Err.Error(), f.URL) {
			t.Errorf("status %d: the error names the endpoint: %v", tc.status, res.Err)
		}
	}
	if n := len(f.requests); n != 7 {
		t.Fatalf("%d requests: a redirect must not be followed", n)
	}
}

// TestGuardRefusesLoopbackEndpoint: the production client will not dial the
// fake service, which listens on 127.0.0.1, and its error says only that.
func TestGuardRefusesLoopbackEndpoint(t *testing.T) {
	f := newFakePushService(t)
	keys, _ := NewKeys()
	c := NewClient(keys)
	sub := newDevice(t).subscription("https://localhost.test.invalid/push")
	sub.Endpoint = strings.Replace(f.URL, "127.0.0.1", "localhost", 1) + "/push/secret-token"
	res := c.Send(context.Background(), sub, []byte("x"), time.Hour)
	if res.Err != errRefusedAddress || res.Retry {
		t.Fatalf("send to loopback = %+v", res)
	}
	if strings.Contains(res.Err.Error(), "secret-token") || len(f.requests) != 0 {
		t.Fatal("the refusal must not reach the service or name the endpoint")
	}
}

func TestPublicAddress(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":             true,
		"2606:4700::1111":     true,
		"127.0.0.1":           false,
		"10.1.2.3":            false,
		"172.16.0.1":          false,
		"192.168.1.1":         false,
		"169.254.169.254":     false,
		"100.100.100.100":     false, // tailnet
		"0.0.0.0":             false,
		"224.0.0.1":           false,
		"::1":                 false,
		"::":                  false,
		"fe80::1":             false,
		"fe80::1%eth0":        false,
		"fec0::1":             false, // site-local
		"fd7a:115c:a1e0::1":   false, // tailnet IPv6
		"ff02::1":             false,
		"::ffff:127.0.0.1":    false,
		"::ffff:8.8.8.8":      true,
		"::ffff:0:a9fe:a9fe":  false, // SIIT of 169.254.169.254
		"::ffff:0:808:808":    false, // SIIT is never global
		"64:ff9b::a9fe:a9fe":  false, // NAT64 of 169.254.169.254
		"64:ff9b::808:808":    true,  // NAT64 of 8.8.8.8: IPv6-only networks
		"64:ff9b:1::808:808":  false, // local-use NAT64
		"2002:7f00:1::":       false, // 6to4 of 127.0.0.1
		"2002:a00:1::":        false, // 6to4 of 10.0.0.1
		"2002:808:808::":      true,
		"2001:0:4136:e378::1": false, // Teredo
		"2001:db8::1":         false, // documentation
		"2001:20::1":          false, // ORCHIDv2
		"::7f00:1":            false, // IPv4-compatible 127.0.0.1
		"::808:808":           false, // IPv4-compatible, never global
		"4000::1":             false, // outside 2000::/3
	} {
		if got := publicAddress(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddress(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestValidate(t *testing.T) {
	good := newDevice(t).subscription("https://push.example.net/push/abc")
	if err := good.Validate(); err != nil {
		t.Fatalf("good subscription: %v", err)
	}
	for name, mutate := range map[string]func(*Subscription){
		"http":     func(s *Subscription) { s.Endpoint = "http://push.example.net/p" },
		"userinfo": func(s *Subscription) { s.Endpoint = "https://u:p@push.example.net/p" },
		"loopback": func(s *Subscription) { s.Endpoint = "https://127.0.0.1/p" },
		"metadata": func(s *Subscription) { s.Endpoint = "https://[::ffff:169.254.169.254]/p" },
		"long": func(s *Subscription) {
			s.Endpoint = "https://push.example.net/" + strings.Repeat("a", MaxEndpointLength)
		},
		"short key":   func(s *Subscription) { s.P256dh = "AAAA" },
		"short auth":  func(s *Subscription) { s.Auth = "AAAA" },
		"not a url":   func(s *Subscription) { s.Endpoint = "push.example.net" },
		"file scheme": func(s *Subscription) { s.Endpoint = "file:///etc/passwd" },
	} {
		s := good
		mutate(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "push.example.net") {
			t.Errorf("%s: error names the endpoint: %v", name, err)
		}
	}
}

func TestAudienceIsTheExactOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://Push.Example.NET/p/abc":     "https://push.example.net",
		"https://push.example.net:443/p":     "https://push.example.net",
		"https://push.example.net:8443/p":    "https://push.example.net:8443",
		"https://[2606:4700::1111]/p":        "https://[2606:4700::1111]",
		"https://[2606:4700::1111]:8443/p?q": "https://[2606:4700::1111]:8443",
	} {
		u, err := url.Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := audience(u); got != want {
			t.Errorf("audience(%s) = %s, want %s", in, got, want)
		}
	}
}
