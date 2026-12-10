//go:build !unix

package fsprobe

import (
	"fmt"
	"syscall"
)

// fsSpace has no portable statfs off unix: report unsupported rather than a
// false clean bill — a platform that cannot answer the free-space question
// provides no evidence either way (the fsFull stance).
func fsSpace(dir string) (SpaceInfo, error) {
	return SpaceInfo{}, fmt.Errorf("filesystem space probe unsupported on this platform for %s: %w",
		dir, syscall.EOPNOTSUPP)
}
