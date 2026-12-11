package config

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The LINK-side pinned helpers, split out of filelock.go when it crossed the
// 1000-line limit. They exist for the one operation that touches the link's
// side of the arrangement rather than the locked file's: the migration's
// emptied-personal-config delete, which removes the config.toml PATH itself
// and leaves its .bak beside it (#8247).
//
// The file the lock covers may live in a different directory than the path the
// user named — whenever link's last component is a symlink into another
// directory — so the link's parent gets its own pin (linkDirFD) taken at
// acquisition beside dirFD. Every helper below lands through it for the same
// reason the file side lands through dirFD: a home link repointed in the
// confirm-to-delete window must not redirect the unlink, the backup write, or
// its take-back into another home's registry (#8300).

// linkParentFD is the directory fd the LINK's own directory entries are reached
// through. When link's last component is a symlink into another directory, the
// link lives in a directory dirFD does not cover, and linkDirFD pins it;
// otherwise the link's parent is the pinned directory itself.
func (t lockedTarget) linkParentFD() int {
	if t.linkDirFD >= 0 {
		return t.linkDirFD
	}
	return t.dirFD
}

// linkSiblingOccupied is siblingOccupied asked of the link's pinned parent: is
// a name BESIDE the link — the delete's config.toml.bak — already taken? The
// never-overwrite rule is decided about the directory the backup will be
// written into, not the one the path happens to resolve to when asked.
func (t lockedTarget) linkSiblingOccupied(candidate string) bool {
	var info unix.Stat_t
	err := unix.Fstatat(t.linkParentFD(), filepath.Base(candidate), &info, unix.AT_SYMLINK_NOFOLLOW)
	return err == nil || !errors.Is(err, unix.ENOENT)
}

// writeLinkSibling is writeSibling on the link's pinned parent: the migration
// backup that must land beside the link being deleted — inside the project
// registry, never next to a file the link merely pointed at.
func (t lockedTarget) writeLinkSibling(path string, data []byte, perm os.FileMode) error {
	return atomicWriteInOpenDir(t.linkParentFD(), filepath.Dir(t.link), filepath.Base(path), data, perm)
}

// removeLinkSibling is removeSibling on the link's pinned parent — taking back
// the backup above on a refused or failed delete, in the directory the write
// actually reached.
func (t lockedTarget) removeLinkSibling(path string) error {
	if err := unix.Unlinkat(t.linkParentFD(), filepath.Base(path), 0); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// linkIsSymlink reports whether the link's own directory entry is currently a
// symlink, asked of its pinned parent. The delete branch derives its
// bookkeeping from pinned state rather than a post-confirm Lstat of the path —
// one that can already be answering about another home's config.toml.
func (t lockedTarget) linkIsSymlink() bool {
	var info unix.Stat_t
	err := unix.Fstatat(t.linkParentFD(), filepath.Base(t.link), &info, unix.AT_SYMLINK_NOFOLLOW)
	return err == nil && info.Mode&unix.S_IFMT == unix.S_IFLNK
}

// removeLink unlinks the LINK itself through its pinned parent directory.
// unlinkat removes the link, never its target; the fd is what keeps a home
// repointed after the last confirm from redirecting the unlink to another
// home's config.toml (#8300).
func (t lockedTarget) removeLink() error {
	if err := unix.Unlinkat(t.linkParentFD(), filepath.Base(t.link), 0); err != nil {
		return &os.PathError{Op: "remove", Path: t.link, Err: err}
	}
	return nil
}
