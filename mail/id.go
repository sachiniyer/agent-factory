package mail

import (
	"crypto/rand"
	"time"
)

// Message ids follow the ULID shape: a 48-bit millisecond timestamp plus 80
// bits of crypto/rand entropy, encoded as 26 Crockford base32 characters.
// The timestamp is the most significant bits, so lexical order is time
// order — which is also append order, which is what "oldest first" sorts
// by. go.mod carries no ULID library and the format is small enough to own;
// ids stay safe for cross-daemon mail later because uniqueness rides on the
// random bits, not on which daemon generated the id.
//
// Crockford's alphabet drops I, L, O and U, so ids are case-insensitive in
// practice and free of ambiguous glyphs. With 128 bits in 26 base32 groups
// the first group holds only the top 2 bits, so the first character is
// always '0'..'7' — the ULID overflow property that keeps 26-char ids
// sortable through the timestamp space.
const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newID returns a fresh id for a message stamped at t.
func newID(t time.Time) (string, error) {
	var b [16]byte
	ms := uint64(t.UnixMilli()) // 48 bits; ids before 1970 wrap to 0, which is fine for ordering within a store
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := rand.Read(b[6:]); err != nil {
		return "", err
	}

	// Encode the 128-bit big-endian stream in 5-bit groups, most
	// significant first, padding the first group with two leading zero
	// bits to reach 26 groups.
	var out [26]byte
	for i := 0; i < len(out); i++ {
		var v byte
		for j := 0; j < 5; j++ {
			p := i*5 + j
			v <<= 1
			if p >= 2 {
				q := p - 2
				v |= (b[q/8] >> (7 - q%8)) & 1
			}
		}
		out[i] = ulidAlphabet[v]
	}
	return string(out[:]), nil
}
