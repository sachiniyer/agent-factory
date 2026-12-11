package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// This file holds the LINK-side counterparts to the pinned-directory sibling
// helpers in filelock.go: operations on the LINK path itself (the path the
// caller named) rather than its resolved target.
//
// The followed lock pins the TARGET's directory as dirFD, and existing helpers
// write/read/rename/remove siblings of the target through it. But a personal
// config that is a symlink lives in a SEPARATE directory (the project registry)
// the delete branch must be able to unlink the link from, and the delete-branch
// backup must land beside. Opening that directory once, at acquisition, is what
// makes the delete land through a fd a repointed AGENT_FACTORY_HOME cannot
// redirect the way a path-based os.Remove — which resolves the home afresh at
// call time — would (#8247). linkDirFD holds that fd; for a regular file the
// link's directory IS the file's directory, so the helpers fall back to dirFD.

// linkFD is the directory fd to use for operations on the LINK itself (the
// path the caller named), as distinct from operations on the resolved target.
// For a regular file the link's directory is the file's directory, so dirFD
// already covers it; for a symlink the link lives in a separate directory
// pinned by linkDirFD at acquisition. linkDirFD is zero for a regular file —
// the helper returns dirFD so callers need not branch.
func (t lockedTarget) linkFD() int {
	if t.linkDirFD != 0 {
		return t.linkDirFD
	}
	return t.dirFD
}

// confirmLinkDir is confirmDir's counterpart for the directory holding the LINK
// itself — pinned by linkDirFD when the locked file is a symlink, the directory
// the delete branch unlinks the link from and lands its backup beside. confirm
// and confirmDir cover the TARGET (t.file and its directory, pinned by dirFD);
// a symlink's link lives in a SEPARATE directory neither checks. If the home
// link moved A→B in the window between opening dirFD and opening linkDirFD and
// back to A before the lock was taken, linkDirFD stays pinned to B while dirFD,
// the file check and confirmDir all report A — every confirm passes, yet the
// delete would back A's bytes into B and unlink B's config, silently combining
// directories from different homes (#8247 review). Confirming linkDirFD against
// the directory t.link now reaches refuses that combination loudly. linkDirFD is
// zero for a regular file — the link's directory IS the target's, which
// confirmDir already covers — so this is a no-op then.
func (t lockedTarget) confirmLinkDir() error {
	if t.linkDirFD == 0 {
		return nil
	}
	var pinned unix.Stat_t
	if err := unix.Fstat(t.linkDirFD, &pinned); err != nil {
		return fmt.Errorf("failed to inspect the directory holding %s, the link af pinned for %s: %w", t.link, t.link, err)
	}
	linkDir := filepath.Dir(t.link)
	var now unix.Stat_t
	if err := unix.Stat(linkDir, &now); err != nil {
		return fmt.Errorf("%s no longer reaches the directory af pinned %s's link in: %w", linkDir, t.link, err)
	}
	if sameInode(&pinned, &now) {
		return nil
	}
	moved := linkDir
	if resolved, err := filepath.EvalSymlinks(linkDir); err == nil {
		moved = resolved
	}
	return fmt.Errorf("the directory holding %s moved while af was working on it: %s now reaches %s, "+
		"but the link directory af pinned for the delete covers a different directory — nothing was written, because "+
		"a peer af may be operating in that other directory under its own lock; re-run the command",
		t.link, linkDir, moved)
}

// pinLinkDirRaceHookForTest, when non-nil, runs in pinFollowedTarget between
// opening dirFD (the resolved target's directory) and opening linkDirFD (the
// directory holding the link) — the window in which a home link repoint A→B
// pins linkDirFD to B while dirFD and the target resolution cover A, the
// combination confirmLinkDir exists to refuse. Tests use it to drive that move
// and then return the home before confirm runs.
var pinLinkDirRaceHookForTest func()

// availableLinkBackupPath is availableBackupPath asked of the LINK's directory:
// the .bak the delete branch writes beside the link (in the project registry),
// not beside the symlink's target. A path-based availableBackupPath resolves
// the home link at call time, so a home repointed between the confirm and the
// backup write could land the copy beside another home's config and the cleanup
// below would then delete that one (#3697, #8247 review).
func (t lockedTarget) availableLinkBackupPath() (string, error) {
	return availableBackupPathWith(t.link+".bak", t.linkSiblingOccupied)
}

func (t lockedTarget) linkSiblingOccupied(candidate string) bool {
	var info unix.Stat_t
	// AT_SYMLINK_NOFOLLOW for pathOccupied's reason: a dangling <config>.bak
	// link is a filesystem entry the user made, and a name it holds is taken.
	err := unix.Fstatat(t.linkFD(), filepath.Base(candidate), &info, unix.AT_SYMLINK_NOFOLLOW)
	return err == nil || !errors.Is(err, unix.ENOENT)
}

// writeLinkSibling writes a file beside the LINK (in the link's directory), the
// way the delete-branch backup must: it lands beside the link in the project
// registry rather than beside the symlink's target. See writeSibling for the
// target-side counterpart the rewrite path uses. For a regular file the link's
// directory is the file's directory, so this is the same directory dirFD pins.
func (t lockedTarget) writeLinkSibling(path string, data []byte, perm os.FileMode) error {
	return atomicWriteInOpenDir(t.linkFD(), filepath.Dir(t.link), filepath.Base(path), data, perm)
}

// removeLinkSibling deletes a file beside the LINK — the delete-branch backup —
// inside the same directory writeLinkSibling put it. A caller that wrote a
// backup and then could not finish must take back THAT backup, not whatever now
// sits at the same path in some other directory.
func (t lockedTarget) removeLinkSibling(path string) error {
	if err := unix.Unlinkat(t.linkFD(), filepath.Base(path), 0); err != nil {
		return &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// removeLink unlinks the LINK itself through the pinned directory fd, so a
// repointed AGENT_FACTORY_HOME cannot redirect the delete to another home's
// config the way os.Remove(t.link) — which resolves the path afresh at call
// time — does in the confirm-to-delete window (#8247). For a regular file this
// is dirFD (the file's own directory); for a symlink it is linkDirFD (the
// directory holding the link).
func (t lockedTarget) removeLink() error {
	if err := unix.Unlinkat(t.linkFD(), filepath.Base(t.link), 0); err != nil {
		return &os.PathError{Op: "remove", Path: t.link, Err: err}
	}
	return nil
}
