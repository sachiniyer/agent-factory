package session

import "regexp"

// causeLog remembers which failure causes a retry loop has already logged, so a
// loop that fails the same way for days says so once and a new cause is still
// heard (#8381). The zero value is ready to use. It is not safe for concurrent
// use; its owner's lock covers it.
type causeLog struct {
	// seen is oldest first, and bounded: a loop alternating between a few causes
	// stays quiet without the set growing for as long as it runs.
	seen []string
}

const causeLogMax = 16

// volatileCause matches the fragments that differ between two attempts failing
// the same way. A number that could be the answer itself, such as an exit
// status, is deliberately not among them.
var volatileCause = regexp.MustCompile(
	`(?i)af-sandbox-reaped-[0-9a-f]+` + // the reap's per-attempt challenge
		`|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}` + // a provider's request id
		`|\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?` + // a timestamp
		`|\b(?:\d+(?:\.\d+)?(?:ns|us|µs|ms|s|m|h))+\b` + // a duration
		`|:\d+->`) // a connection's local port

// first reports whether cause is new to this log, and remembers it.
func (c *causeLog) first(cause string) bool {
	key := volatileCause.ReplaceAllString(cause, "*")
	for _, seen := range c.seen {
		if seen == key {
			return false
		}
	}
	if len(c.seen) == causeLogMax {
		c.seen = c.seen[1:]
	}
	c.seen = append(c.seen, key)
	return true
}

// reset forgets every cause. A success ends the episode they belonged to.
func (c *causeLog) reset() { c.seen = nil }
