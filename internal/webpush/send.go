package webpush

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"syscall"
	"time"
)

// MaxEndpointLength bounds what a client may hand the daemon to call.
const MaxEndpointLength = 2048

// SendTimeout bounds one delivery attempt, dial to response headers.
const SendTimeout = 10 * time.Second

// Subscription is one device's PushSubscription: where to send, and the keys
// to encrypt for. Every field is a secret.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
}

// Label names the device in logs and errors without revealing its endpoint.
func (s Subscription) Label() string {
	sum := sha256.Sum256([]byte(s.Endpoint))
	return "device-" + hex.EncodeToString(sum[:4])
}

// Validate refuses a subscription the daemon must not call: anything but
// https, userinfo, an over-long endpoint, an IP-literal host that is not
// public, or keys of the wrong shape. The dial-time guard still judges the
// resolved address; this only refuses early what is already plain.
func (s Subscription) Validate() error { return s.validate(publicAddress) }

func (s Subscription) validate(allow func(netip.Addr) bool) error {
	if len(s.Endpoint) > MaxEndpointLength {
		return errors.New("endpoint is too long")
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return errors.New("endpoint must be an https URL")
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !allow(addr) {
		return errors.New("endpoint must be a public address")
	}
	if b, err := decodeKey(s.P256dh); err != nil || len(b) != 65 || b[0] != 4 {
		return errors.New("p256dh must be an uncompressed P-256 key")
	}
	if b, err := decodeKey(s.Auth); err != nil || len(b) != 16 {
		return errors.New("auth must be 16 octets")
	}
	return nil
}

// decodeKey accepts base64url with or without padding, as browsers differ.
func decodeKey(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// Result is one delivery attempt's outcome. Err is a fixed class, never a
// transport error that could carry the endpoint.
type Result struct {
	Status     int
	Gone       bool          // 404/410: the subscription is dead; remove it
	Retry      bool          // worth another attempt
	RetryAfter time.Duration // the service's Retry-After, if any
	Err        error
}

// Client sends to push services through the guarded transport.
type Client struct {
	keys  *Keys
	allow func(netip.Addr) bool
	http  *http.Client
	now   func() time.Time
}

// NewClient is the production client: guarded dial, no proxy, no redirects.
func NewClient(keys *Keys) *Client {
	return newClient(keys, publicAddress, guardDial, nil)
}

func newClient(keys *Keys, allow func(netip.Addr) bool, control func(string, string, syscall.RawConn) error, tlsConfig *tls.Config) *Client {
	dialer := &net.Dialer{Timeout: SendTimeout, Control: control}
	transport := &http.Transport{
		Proxy:                 nil, // a proxy would be dialled instead of the endpoint, past the guard
		DialContext:           dialer.DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   SendTimeout,
		ResponseHeaderTimeout: SendTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		keys:  keys,
		allow: allow,
		http: &http.Client{
			Transport: transport,
			Timeout:   SendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: time.Now,
	}
}

var (
	errTimeout   = errors.New("timeout")
	errNetwork   = errors.New("network error")
	errRedirect  = errors.New("redirect refused")
	errEncrypt   = errors.New("could not encrypt for this device")
	errRequest   = errors.New("could not build the request")
	errRejected  = errors.New("rejected by the push service")
	errRateLimit = errors.New("rate limited by the push service")
	errServer    = errors.New("push service error")
)

// Send encrypts payload for sub and delivers it once.
func (c *Client) Send(ctx context.Context, sub Subscription, payload []byte, ttl time.Duration) Result {
	if err := sub.validate(c.allow); err != nil {
		return Result{Err: errRequest}
	}
	p256dh, _ := decodeKey(sub.P256dh)
	auth, _ := decodeKey(sub.Auth)
	body, err := Encrypt(payload, p256dh, auth)
	if err != nil {
		return Result{Err: errEncrypt}
	}
	endpoint, _ := url.Parse(sub.Endpoint)
	authz, err := c.keys.authorization(endpoint, c.now())
	if err != nil {
		return Result{Err: errRequest}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return Result{Err: errRequest}
	}
	req.Header.Set("Authorization", authz)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(int(ttl/time.Second)))
	req.Header.Set("Urgency", "high")

	resp, err := c.http.Do(req)
	if err != nil {
		return Result{Retry: !errors.Is(err, errRefusedAddress), Err: classify(err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return classifyStatus(resp.StatusCode, resp.Header.Get("Retry-After"), c.now())
}

// classify maps a transport error onto a fixed class. The error itself is a
// *url.Error carrying the endpoint, so it is never returned or logged.
func classify(err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, errRefusedAddress):
		return errRefusedAddress
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return errTimeout
	}
	return errNetwork
}

func classifyStatus(status int, retryAfter string, now time.Time) Result {
	r := Result{Status: status}
	switch {
	case status >= 200 && status < 300:
	case status == http.StatusNotFound || status == http.StatusGone:
		r.Gone, r.Err = true, errRejected
	case status >= 300 && status < 400:
		r.Err = errRedirect
	case status == http.StatusTooManyRequests:
		r.Retry, r.Err = true, errRateLimit
	case status >= 500:
		r.Retry, r.Err = true, errServer
	default:
		r.Err = errRejected
	}
	if r.Retry {
		r.RetryAfter = parseRetryAfter(retryAfter, now)
	}
	return r
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
