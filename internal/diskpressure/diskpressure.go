// Package diskpressure holds the free-space watermarks `af doctor` and the
// daemon's disk-pressure watch share (#6979). It is a leaf: the probe that
// produces a reading lives in internal/fsprobe, the reporting lives in
// doctor and daemon, and this package owns only the question they must not
// answer differently — when "free space" means "getting tight" or "nearly
// full".
//
// The watermarks are percent-AND-absolute pairs. Percent scales the warning
// to the disk — the sighting that filed #6979 read 93% used on a 2T volume
// as pressure, and on that volume 15% free is still 300 GiB. The absolute
// floor is what percent misses on small filesystems: 15% of a 50 GiB volume
// is 7.5 GiB, already too little for one worktree checkout plus an archive,
// so the byte floor warns where the fraction stays silent.
package diskpressure

import "fmt"

const (
	// WarnFreePercent is the low watermark as a free fraction: under 15%
	// free (85% used) a filesystem is getting tight — comfortably ahead of
	// the 93% "tight" reading in #6979's sighting, early enough to act
	// before the first ENOSPC.
	WarnFreePercent = 15.0
	// WarnFreeBytes is the low watermark's absolute floor: under 20 GiB free
	// a filesystem is tight for af's actual writes (a checkout plus an
	// archived copy can run to tens of GiB) whatever its capacity is.
	WarnFreeBytes = 20 << 30
	// FailFreePercent is the nearly-full line: under 5% free (95% used)
	// writes are about to hit ENOSPC — the "~95% = nearly full" line the
	// #6979 sighting comment suggested.
	FailFreePercent = 5.0
	// FailFreeBytes is the nearly-full line's absolute floor: under 5 GiB a
	// single checkout or state-write burst can ENOSPC even on a volume too
	// small for the percent to mean much.
	FailFreeBytes = 5 << 30
	// RecoverFreePercent / RecoverFreeBytes bound the recovery edge a band
	// ABOVE the warn watermark. Without the band a reading hovering exactly
	// on the line would flap WARNING/INFO on every poll tick; recovered is
	// declared only once free space sits comfortably back above it.
	RecoverFreePercent = 17.0
	RecoverFreeBytes   = 22 << 30
)

// Level is one filesystem's pressure classification.
type Level int

const (
	LevelOK Level = iota
	// LevelWarn is under the low watermark — advisory capacity signal.
	LevelWarn
	// LevelFail is under the nearly-full line — imminent ENOSPC.
	LevelFail
)

// FreePercent is free as a percentage of total; a zero-capacity reading
// answers 0 rather than dividing by zero.
func FreePercent(free, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(free) * 100 / float64(total)
}

// Classify rates one reading against the watermarks.
func Classify(free, total uint64) Level {
	switch pct := FreePercent(free, total); {
	case free < FailFreeBytes || pct < FailFreePercent:
		return LevelFail
	case free < WarnFreeBytes || pct < WarnFreePercent:
		return LevelWarn
	default:
		return LevelOK
	}
}

// BelowWarn reports whether a reading is under the low watermark — the edge
// the daemon logs a WARNING on.
func BelowWarn(free, total uint64) bool { return Classify(free, total) != LevelOK }

// Recovered reports whether a reading is back comfortably above the warn
// watermark — the edge the daemon logs its recovery INFO on. Both arms must
// clear (AND, where BelowWarn is OR), so hysteresis holds the low state
// through the band on either axis.
func Recovered(free, total uint64) bool {
	return free >= RecoverFreeBytes && FreePercent(free, total) >= RecoverFreePercent
}

// FormatBytes renders a byte count for the report and the daemon log:
// "153.6 GiB", "512 MiB", "900 B".
func FormatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
