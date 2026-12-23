// Package hashutil owns the canonical sha256-hex rendering.
//
// It exists because the same two-line helper — sha256.Sum256 over the input,
// hex-encode the full sum — was copy-pasted into four packages
// (internal/upgradetxn's digest, internal/credbroker's digest, config's
// InRepoConfigHash, session's accountVersion) and inlined at four more sites
// across daemon and internal/. The full-sum hex digest has exactly one right
// spelling; a shared leaf keeps the next caller from growing a ninth copy.
// Truncated renderings stay with their callers — their lengths are
// format choices, not duplicates.
package hashutil

import (
	"crypto/sha256"
	"encoding/hex"
)

// SHA256Hex returns the sha256 digest of data as a lowercase hex string —
// the full 32-byte sum, no truncation.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
