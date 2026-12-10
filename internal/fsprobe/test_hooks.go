package fsprobe

import (
	"os"
	"time"
)

// Test-only seams exposed to external test packages that need to verify a
// caller routes a metadata lookup through the bounded fsprobe.Stat rather
// than a raw os.Stat. These follow the repo's ForTest convention (see e.g.
// config.SetRegisteredProjectProofRaceHookForTest): the underlying package
// vars stay unexported in production, and the helpers restore the prior value
// via the returned closure so no test can permanently change the bound.

// SetStatPathForTest overrides the underlying metadata syscall Stat runs
// inside its bounded flight. Callers must restore the original via the
// returned function. Useful for standing in for a wedged NFS/FUSE mount
// whose stat blocks in an uninterruptible D state, so an integration test
// can prove a caller's stat is bounded by fsprobe rather than hanging.
func SetStatPathForTest(f func(string) (os.FileInfo, error)) func() {
	return statPath.replace(f)
}

// SetProbeTimeoutForTest overrides the per-flight bound. Callers must
// restore the original via the returned function. Useful for keeping an
// integration test that exercises a wedged flight fast.
func SetProbeTimeoutForTest(d time.Duration) func() {
	return probeTimeout.replace(d)
}

// SetReadDirForTest overrides the directory read ReadDir and ReadDirInfo run
// inside their bounded flights, so a test can stand in for a conversation
// store on a wedged mount (#7212). Callers must restore the original via the
// returned function.
func SetReadDirForTest(f func(string) ([]os.DirEntry, error)) func() {
	return readDirPath.replace(f)
}

// SetEvalSymlinksForTest overrides the symlink resolution EvalSymlinks runs
// inside its bounded flight, and that ResolveForCompare's ancestor walk runs
// inside its own, so a test can stand in for a launch directory on a wedged
// mount (#7212, #7272). Callers must restore the original via the returned
// function.
func SetEvalSymlinksForTest(f func(string) (string, error)) func() {
	return evalSymlinksPath.replace(f)
}

// SetLstatForTest overrides the metadata lookup Lstat runs inside its bounded
// flight, so a test can stand in for a worktree on a wedged mount (#7272).
// Callers must restore the original via the returned function.
func SetLstatForTest(f func(string) (os.FileInfo, error)) func() {
	return lstatPath.replace(f)
}

// SetOpenForTest overrides the open ReadFileWith runs inside its bounded
// flight, so a test can stand in for a file on a wedged mount (#7221 review
// R4). Callers must restore the original via the returned function. The
// stand-in replaces open and stat together, so the flight's loaded
// RegularStatFunc is ignored.
func SetOpenForTest(f func(string) (*os.File, error)) func() {
	return openPath.replace(func(path string, _ RegularStatFunc) (*os.File, error) { return f(path) })
}

// SetRegularFileStatForTest overrides the fstat RegularFileInfo runs on the
// descriptor a guarded open produced — OpenRegular and the descriptor-relative
// opens share it — so a test can make a responsive filesystem's stat take
// measurable time and prove each syscall inside a paced open holds its own
// bound step rather than sharing the open's window (#7527 review).
// Callers must restore the original via the returned function.
func SetRegularFileStatForTest(f func(*os.File) (os.FileInfo, error)) func() {
	return regularFileStat.replace(f)
}

// SetSpaceProbeForTest overrides the whole-probe seam Space runs inside its
// bounded flight, so a test can hand a caller any free/total/device reading —
// or a stall — without needing a real full filesystem or a wedged mount
// (#6979). Callers must restore the original via the returned function.
func SetSpaceProbeForTest(f func(string) (SpaceInfo, error)) func() {
	return spaceProbe.replace(f)
}

// SetFlightClockForTest installs the clock every bounded flight's bound runs
// on — Paced's per-step bound and the plain probes' deadlines alike — so a
// test can declare how long each lookup takes on a ManualClock instead of
// racing the runner's scheduler (#7456). Callers must restore the original
// via the returned function.
func SetFlightClockForTest(c *ManualClock) func() {
	return flightClocks.replace(c)
}
