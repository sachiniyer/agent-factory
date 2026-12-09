//go:build unix

package fsprobe

import "syscall"

// fsSpace reads statfs for the free/total counts and stat for the device id.
// The fields used exist on every unix Statfs_t/Stat_t; their widths differ
// (linux Bsize int64, darwin Bsize uint32; linux Dev uint64, darwin Dev
// int32), so every one is converted to uint64 before the multiply — the same
// reading on both kernels (#6979).
//
// Free is Bavail, not Bfree: the space past Bavail is the root-reserved
// window an unprivileged af process can never allocate, so counting it would
// over-report the headroom af's writes actually have.
func fsSpace(dir string) (SpaceInfo, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return SpaceInfo{}, err
	}
	var fi syscall.Stat_t
	if err := syscall.Stat(dir, &fi); err != nil {
		return SpaceInfo{}, err
	}
	return SpaceInfo{
		Free:   uint64(st.Bavail) * uint64(st.Bsize), //nolint:gosec // non-negative block counts
		Total:  st.Blocks * uint64(st.Bsize),
		Device: uint64(fi.Dev),
	}, nil
}
