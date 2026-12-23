package webpush

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// Subject is the VAPID "sub" claim (RFC 8292 §2.1). It travels to the push
// service in the clear, so it names the project and never anything taken from
// the user's git config or system.
const Subject = "https://github.com/sachiniyer/agent-factory"

// tokenLifetime is the JWT "exp" distance; RFC 8292 caps it at 24 hours.
const tokenLifetime = 12 * time.Hour

// Keys is the daemon's VAPID key pair.
type Keys struct {
	priv *ecdsa.PrivateKey
}

// NewKeys generates a fresh P-256 VAPID key pair.
func NewKeys() (*Keys, error) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return ParseKeys(k.Bytes())
}

// ParseKeys rebuilds a key pair from its 32-octet private scalar.
func ParseKeys(raw []byte) (*Keys, error) {
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, errors.New("webpush: bad VAPID key")
	}
	return &Keys{priv: priv}, nil
}

// PrivateBytes is the 32-octet private scalar, for the 0600 state file only.
func (k *Keys) PrivateBytes() []byte {
	b, _ := k.priv.Bytes()
	return b
}

// PublicKey is the uncompressed public key, base64url without padding: the
// applicationServerKey a browser subscribes with, and the header's k=.
func (k *Keys) PublicKey() string {
	b, _ := k.priv.PublicKey.Bytes()
	return base64.RawURLEncoding.EncodeToString(b)
}

// audience is the endpoint's origin, serialized exactly (RFC 6454 §6.2): the
// scheme and host in lower case, the port only when it is not 443.
func audience(endpoint *url.URL) string {
	host := strings.ToLower(endpoint.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := endpoint.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return strings.ToLower(endpoint.Scheme) + "://" + host
}

// authorization is the RFC 8292 §3 header value for one endpoint's origin.
func (k *Keys) authorization(endpoint *url.URL, now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{audience(endpoint), now.Add(tokenLifetime).Unix(), Subject})
	if err != nil {
		return "", err
	}
	signing := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, digest[:])
	if err != nil {
		return "", err
	}
	// JWS ES256 is r || s, each left-padded to 32 octets (RFC 7518 §3.4).
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return "vapid t=" + signing + "." + base64.RawURLEncoding.EncodeToString(sig) + ", k=" + k.PublicKey(), nil
}
