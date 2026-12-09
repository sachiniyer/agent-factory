package fsprobe

// SpaceInfo is one filesystem's free-space reading: how much room is left,
// how big the filesystem is, and which device it is so callers can count a
// shared mount once when several paths land on it.
type SpaceInfo struct {
	// Free is the bytes an unprivileged writer can still allocate
	// (Bavail × block size): the headroom af's own writes actually have,
	// since the daemon does not run as root.
	Free uint64
	// Total is the filesystem's capacity in bytes (Blocks × block size).
	Total uint64
	// Device is the filesystem's st_dev, for deduplicating paths that share
	// one mount (the AF home and the worktree parent usually do).
	Device uint64
}

// spaceProbe is the production probe body (and the test seam): a statfs plus
// the stat that carries the device id. It is the whole-probe seam — not a
// syscall seam — because Space has no verdict logic of its own to test below
// it (unlike fsFull, whose Bfree/Bavail/Ffree rules are why statfsFn exists);
// the classification of a reading lives in the caller.
var spaceProbe = newSeam(fsSpace)

// Space measures the filesystem hosting dir inside a per-dir bounded flight,
// on the same deadline and timed-out latch as Write/Full/Stat: a stalled
// FUSE/NFS mount must surface as the typed non-answer
// (ErrProbeTimedOut + context.DeadlineExceeded) rather than holding a
// synchronous caller — `af doctor`'s scan or the daemon's 1 Hz poll —
// hostage to a syscall that cannot be interrupted (#6979). Its registry is
// its own because a joined flight computes ONE result: a space reading and
// a fullness verdict about the same dir answer different questions, and
// neither may hand the other its shape.
func Space(dir string) (SpaceInfo, error) {
	probe := spaceProbe.load() // in the caller, as Stat's
	res, err := runBounded(dir, spaceFlights, "free-space probe",
		"the filesystem did not answer the statfs",
		func() (any, error) { return probe(dir) })
	info, _ := res.(SpaceInfo)
	return info, err
}

var spaceFlights = &flightRegistry{byDir: map[string]*probeFlight{}}
