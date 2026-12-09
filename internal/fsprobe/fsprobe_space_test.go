//go:build unix

package fsprobe

import (
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSpace_RealRead: the production probe against a real directory answers
// with a coherent reading — free no greater than total, and the device id a
// caller dedups filesystems by.
func TestSpace_RealRead(t *testing.T) {
	dir := t.TempDir()
	info, err := Space(dir)
	require.NoError(t, err)
	require.Positive(t, info.Total, "a real filesystem reports a nonzero capacity")
	require.LessOrEqual(t, info.Free, info.Total)
	require.NotZero(t, info.Device, "st_dev is how callers count a shared mount once")
}

// TestSpace_PassesTheReadingThrough: the whole-probe seam's answer reaches
// the caller untouched — including the device field the dedup keys on.
func TestSpace_PassesTheReadingThrough(t *testing.T) {
	defer spaceProbe.replace(fsSpace)()
	want := SpaceInfo{Free: 42, Total: 100, Device: 7}
	spaceProbe.replace(func(string) (SpaceInfo, error) { return want, nil })
	got, err := Space(t.TempDir())
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// TestSpace_Bounded is the #6979 stall property: a statfs that never answers —
// a wedged NFS/FUSE mount — must surface as the typed non-answer inside the
// bound, not hold the caller. The flight refuses the deadline's verdict while
// the abandoned worker is still parked in the syscall.
func TestSpace_Bounded(t *testing.T) {
	defer spaceProbe.replace(fsSpace)()
	defer SetProbeTimeoutForTest(50 * time.Millisecond)()

	release := make(chan struct{})
	defer close(release)
	spaceProbe.replace(func(string) (SpaceInfo, error) {
		<-release
		return SpaceInfo{}, nil
	})

	_, err := Space(t.TempDir())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrProbeTimedOut), "the stall must read as the probe's typed non-answer, got %v", err)
}

// TestSpace_ProbeError verifies the filesystem's own verdict — ENOENT on a
// path that is not there — reaches the caller rather than a fake reading.
func TestSpace_ProbeError(t *testing.T) {
	_, err := Space(t.TempDir() + "/does-not-exist")
	require.Error(t, err)
	require.True(t, errors.Is(err, syscall.ENOENT), "statfs ENOENT should reach the caller, got %v", err)
}
