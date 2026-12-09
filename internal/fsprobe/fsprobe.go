// Package fsprobe answers one question with real write evidence: can this
// filesystem still complete a write? It has since grown the adjacent bounded
// probes the same callers needed — Stat, ReadDir, the statfs fullness
// verdicts, and Space's free-space reading — on the shared flight machinery
// below.
//
// It exists because a failing subprocess loses errno identity — ENOSPC
// arrives only as text on an *exec.ExitError's stderr, and the lost-restore
// classifier deliberately never reads message text. The probe produces the
// same verdict from THIS process instead: create a file, write a
// representative payload, Sync it into the filesystem's accounting, close,
// and report whatever errno the filesystem actually gave.
//
// The whole probe runs inside a bounded flight (#5295 review): Write, Sync,
// and Close can each block indefinitely on a degraded NFS/FUSE mount, and the
// probe's callers run synchronously inside the daemon's restore poll — an
// unbounded diagnostic must not wedge the loop it is informing. Per-dir
// flights make concurrent probes of the same path join one worker; once a
// flight misses its deadline the timed-out latch refuses retries instead of
// stacking blocked goroutines and OS threads against the same stalled path
// (the BoundedLstat shape, #3278).
package fsprobe

import (
	"context"
	crypto_rand "crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// writeSpaceProbeSize bounds the probe write below. A single byte is not
// enough evidence: a filesystem that can still accept stray bytes but not a
// real worktree write — nearly full, or one whose block accounting git hit
// first — would pass the probe while every retry keeps failing, and the
// failure classifies structural until the budget gives up on an environmental
// outage (#5295 review). The worktree metadata writes this probe stands in
// for (gitdir registration, HEAD, config, index) sit in the tens-to-hundreds
// of KB; a real checkout is unbounded, so no fixed size can reproduce git's
// exact demand. One MiB covers the metadata class while staying noise-level
// transient allocation on any disk that is not already exhausted.
const writeSpaceProbeSize = 1 << 20

// probeTimeout bounds one probe flight. A writable filesystem completes a
// 1 MiB write+sync in milliseconds; a flight still running at the bound is
// the wedge the bound exists to catch. The value mirrors the relocation
// identity probe's deadline — the same "the mount did not answer" class.
var probeTimeout = newBound(2 * time.Second)

// ProbeBound reports the bound every flight here answers or gives up inside:
// the deadline a look beginning now carries. A caller that looks twice — a
// first judgement and a retry of the same seam — may bound the retry by what
// the first look left of that instant, so the pair costs no more than the one
// bound a single look was already allowed (#7602 review).
func ProbeBound() time.Duration { return probeTimeout.load() }

// ErrProbeTimedOut identifies the bounded flight's non-answer: the probe's
// syscall — the write probe's write/sync/close, or the stat probe's
// metadata lookup — did not complete inside probeTimeout. It is always
// paired with context.DeadlineExceeded in the chain — the deadline names
// the non-answer, the sentinel names WHICH bounded probe could not
// establish state — so a classifier that only accepts deadline+sentinel
// pairs (the lost-restore environmental class) can tell this stall from a
// session's own hung operation, which wraps a bare deadline (#5295 review).
var ErrProbeTimedOut = errors.New("filesystem probe did not answer inside its bound")

// writeSpaceProbe is the production probe body (and the test seam): create a
// file in dir and WRITE a representative payload to it, then Sync before
// close so the bytes must reach the filesystem's accounting. The write is
// the point — on a tmpfs filled past its size limit a zero-length create
// still succeeds because dentries and inodes live outside the data budget,
// so only a real data write sees ENOSPC. The Sync is the second half — on a
// delayed-allocation filesystem (ext4, xfs) an unsynced write can land in
// the page cache and report success while the filesystem is already out of
// blocks, so a write that only looked cheap could pass while git's real
// write got the ENOSPC the classifier never saw. The file is removed before
// returning either way.
var writeSpaceProbe = newSeam(func(dir string) error {
	f, err := openProbeFile(dir)
	if err != nil {
		return err
	}
	// From here on the file has no name — either it never had one (O_TMPFILE)
	// or it was unlinked before this point. Nothing stageable can exist no
	// matter how the writes below end.
	var werr error
	buf := make([]byte, 64<<10)
	if _, err := crypto_rand.Read(buf); err != nil {
		// Random content matters: on a filesystem with transparent
		// compression or zero-block elision (ZFS/btrfs compression, APFS
		// clones) an all-zero probe "write" can consume almost no data
		// space — the probe would pass while git's real write still gets
		// the ENOSPC the classifier never sees (#5295 review). A seeded
		// counter pattern is far less compressible than zeros if the CSRNG
		// is somehow unavailable.
		for i := range buf {
			buf[i] = byte(i*31 + 7)
		}
	}
	for written := 0; written < writeSpaceProbeSize; {
		chunk := buf
		if writeSpaceProbeSize-written < len(chunk) {
			chunk = chunk[:writeSpaceProbeSize-written]
		}
		n, wErr := f.Write(chunk)
		written += n
		if wErr != nil {
			werr = wErr
			break
		}
	}
	var serr error
	if werr == nil {
		serr = f.Sync()
	}
	cerr := f.Close()
	// Join, never select: delayed writeback can put the typed resource errno
	// (ENOSPC/EDQUOT) on Close while Write or Sync reported something
	// structural — dropping cerr would hand the classifier only the
	// structural error and let it spend give-up budget during an
	// environmental outage (#5295 review).
	return errors.Join(werr, serr, cerr)
})

// openProbeFile returns a write-capable probe file that can never be staged:
// an O_TMPFILE anonymous inode where the platform offers one (Linux — tmpfs,
// ext4, xfs, btrfs, overlayfs all support it), falling back to a named
// tempfile that is unlinked BEFORE its first byte is written. On the named
// path an unlink failure is fatal to the probe — never write into a file
// whose name could not be dropped, because a surviving .af-add-probe-* inside
// a tracked worktree is exactly what a later `git add -A` would stage as
// workspace content; the leftover's path is surfaced in the error so an
// operator can remove it by hand (#5295 review).
func openProbeFile(dir string) (*os.File, error) {
	if f, err := openAnonymousProbeFile.load()(dir); err == nil {
		return f, nil
	}
	f, err := os.CreateTemp(dir, ".af-add-probe-*")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	if rerr := os.Remove(name); rerr != nil {
		cerr := f.Close()
		// Close releases the only state unlink could have depended on — try
		// once more before reporting.
		rerr2 := os.Remove(name)
		err := fmt.Errorf("cannot unlink probe file %s before writing; writing to a named probe file is unsafe: %w", name, rerr)
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing probe file %s: %w", name, cerr))
		}
		if rerr2 != nil {
			// Leave the file alone and say where it is. It is treated as
			// user content — never deleted on a name match, and snapshotted
			// like any other file: a committed stray is a cosmetic wart,
			// strictly better than deleting a file whose ownership cannot
			// be proven (#5295 review).
			err = errors.Join(err, fmt.Errorf("leftover probe file %s could not be removed (remove it by hand): %w", name, rerr2))
		}
		return nil, err
	}
	return f, nil
}

// statPath is the test seam under Stat's bounded flight — the metadata
// syscall that decides whether an existing socket-root or destination dir
// gets probed itself rather than the parent that hosts its name.
var statPath = newSeam(os.Stat)

// Write runs the space probe for dir inside a per-dir bounded flight: a
// filesystem that stops completing writes (a degraded mount) must surface as
// a typed non-answer — context.DeadlineExceeded carried in the chain —
// rather than holding the caller's synchronous restore poll hostage. Once a
// flight times out, later callers get the still-running refusal until the
// stuck worker returns and unpublishes itself; a probe that answers inside
// the bound reports the filesystem's own verdict, which on a full or wedged
// mount is the real errno.
func Write(dir string) error {
	probe := writeSpaceProbe.load() // in the caller, as Stat's
	_, err := runBounded(dir, writeFlights, "space probe",
		"the filesystem did not complete the write",
		func() (any, error) { return nil, probe(dir) })
	return err
}

// Full reports whether dir's filesystem is full for a consumer that can
// allocate the root-reserved blocks (a rootful dockerd) — the statfs answer
// for a filesystem the caller cannot write-probe (a root-owned daemon data
// root the process cannot create files in). "Full" means no allocatable
// blocks (Bfree == 0 — or, on a filesystem with no root-usable reserve such
// as btrfs, Bavail == 0) OR an exhausted inode table (Ffree == 0 under real
// inode accounting — inode exhaustion fails metadata creation with the same
// ENOSPC); the same verdict an ENOSPC write would report, derived without
// write access (#5382). The syscall runs inside the same per-dir bounded
// flight shape as Write: a mount that stops answering metadata calls would
// otherwise wedge the synchronous error path it informs (#5295 review).
func Full(dir string) (bool, error) {
	statfs := statfsFn.load() // in the caller, as Stat's
	res, err := runBounded(dir, fullnessFlights, "fullness probe",
		"the filesystem did not answer the statfs",
		func() (any, error) { return fsFull(statfs, dir, false) })
	full, _ := res.(bool)
	return full, err
}

// FullUnprivileged is Full for a consumer that allocates blocks as an
// ordinary user — a ROOTLESS dockerd, which cannot touch the filesystem's
// root-reserved blocks and gets ENOSPC when Bavail hits zero even while
// Bfree still reports space (#5382). It gets its own per-dir flight
// registry: a joined flight computes ONE verdict, and the privileged and
// unprivileged answers legitimately differ on the same filesystem (the
// reserved-blocks window), so the two probe kinds must never share a result.
func FullUnprivileged(dir string) (bool, error) {
	statfs := statfsFn.load() // in the caller, as Stat's
	res, err := runBounded(dir, unprivilegedFullnessFlights, "fullness probe",
		"the filesystem did not answer the statfs",
		func() (any, error) { return fsFull(statfs, dir, true) })
	full, _ := res.(bool)
	return full, err
}

// Stat runs os.Stat for dir inside the same per-dir bounded flight shape as
// Write. A caller deciding WHETHER a path exists — does tmux's tmux-<uid>
// socket root or a worktree's destination dir get probed itself, or the
// parent that hosts its name — cannot afford an unbounded metadata lookup:
// on a degraded mount that never answers, the stat would wedge the
// synchronous restore poll before any probe is reached. The returned
// non-answer carries the same ErrProbeTimedOut + context.DeadlineExceeded
// pair the write probe uses, so the lost-restore classifier reads the
// bounded environmental class rather than charging the structural budget
// (#5295 review).
func Stat(dir string) (os.FileInfo, error) {
	stat := statPath.load() // in the caller: a stuck flight never reads the seam
	res, err := runBounded(dir, statFlights, "stat probe",
		"the filesystem did not answer the stat",
		func() (any, error) { return stat(dir) })
	info, _ := res.(os.FileInfo)
	return info, err
}

type probeFlight struct {
	done     chan struct{}
	res      any
	err      error
	timedOut bool
	// clock is the time source the bound runs on, and started when the
	// flight began on it — both fixed at flight creation, so the bound's
	// deadline is a fixed instant whatever waiter arrives whenever (#7456).
	clock   flightClock
	started time.Time
}

type flightRegistry struct {
	sync.Mutex
	byDir map[string]*probeFlight
}

var writeFlights = &flightRegistry{byDir: map[string]*probeFlight{}}
var statFlights = &flightRegistry{byDir: map[string]*probeFlight{}}
var fullnessFlights = &flightRegistry{byDir: map[string]*probeFlight{}}
var unprivilegedFullnessFlights = &flightRegistry{byDir: map[string]*probeFlight{}}

func runBounded(dir string, flights *flightRegistry, what, detail string,
	run func() (any, error)) (any, error) {
	return runBoundedKeyed(dir, dir, flights, what, detail, run)
}

// runBoundedKeyed is runBounded with the flight keyed apart from the path its
// messages name: a registry that holds more than one question about a path
// keys each flight by its question too, so a caller joins only a flight
// asking what it asks (#7370 review R5).
func runBoundedKeyed(key, dir string, flights *flightRegistry, what, detail string,
	run func() (any, error)) (any, error) {
	flights.Lock()
	if active := flights.byDir[key]; active != nil {
		if active.timedOut {
			flights.Unlock()
			return nil, fmt.Errorf(
				"%s of %s is still running after an earlier deadline: %w: %w",
				what, dir, ErrProbeTimedOut, context.DeadlineExceeded,
			)
		}
		flights.Unlock()
		return waitForFlight(key, dir, flights, what, detail, active)
	}
	flight := &probeFlight{done: make(chan struct{}), clock: flightClocks.load()}
	flight.started = flight.clock.Now()
	flights.byDir[key] = flight
	flights.Unlock()
	go func() {
		flight.res, flight.err = run()
		flights.Lock()
		if flights.byDir[key] == flight {
			delete(flights.byDir, key)
		}
		close(flight.done)
		flights.Unlock()
	}()
	return waitForFlight(key, dir, flights, what, detail, flight)
}

func waitForFlight(key, dir string, flights *flightRegistry, what, detail string,
	flight *probeFlight) (any, error) {
	timeout := probeTimeout.load()
	timer := flight.clock.NewTimer(flight.started.Add(timeout))
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.res, flight.err
	case <-timer.C():
		flights.Lock()
		if flights.byDir[key] == flight {
			flight.timedOut = true
			flights.Unlock()
			return nil, fmt.Errorf(
				"%s of %s did not answer within %s — %s: %w: %w",
				what, dir, timeout, detail, ErrProbeTimedOut, context.DeadlineExceeded,
			)
		}
		flights.Unlock()
		<-flight.done
		return flight.res, flight.err
	}
}
