package webpush

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// recordSize is the aes128gcm "rs" field. A push message is one record, so it
// only has to exceed the plaintext plus the delimiter and the tag (RFC 8291 §4).
const recordSize = 4096

// MaxPlaintext keeps a message inside one record and under the 4 KiB every
// push service accepts.
const MaxPlaintext = 3000

var errPlaintextTooLong = errors.New("webpush: message too long")

// encrypt is RFC 8291 §3.4 with the sender key and salt supplied, so the RFC's
// Appendix A example can pin it. uaPublic is the device's p256dh key in
// uncompressed form; auth is its 16-octet authentication secret.
func encrypt(plaintext, uaPublic, auth []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, errPlaintextTooLong
	}
	if len(auth) != 16 || len(salt) != 16 {
		return nil, errors.New("webpush: bad key material")
	}
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, errors.New("webpush: bad device key")
	}
	secret, err := as.ECDH(ua)
	if err != nil {
		return nil, errors.New("webpush: bad device key")
	}
	asPublic := as.PublicKey().Bytes()

	keyInfo := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	ikm, err := hkdf.Key(sha256.New, secret, auth, string(keyInfo), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// Header: salt(16) || rs(4) || idlen(1) || keyid(65), then the one record:
	// the plaintext with the last-record delimiter 0x02 appended.
	out := make([]byte, 0, 16+4+1+len(asPublic)+len(plaintext)+1+gcm.Overhead())
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(asPublic)))
	out = append(out, asPublic...)
	record := append(append([]byte{}, plaintext...), 0x02)
	return gcm.Seal(out, nonce, record, nil), nil
}

// Encrypt encrypts plaintext for one device with a fresh sender key and salt.
func Encrypt(plaintext, uaPublic, auth []byte) ([]byte, error) {
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encrypt(plaintext, uaPublic, auth, as, salt)
}
