//go:build darwin

package config

import "golang.org/x/sys/unix"

// afHomeReadOnlyFSProbe reports whether dir is on a read-only-mounted filesystem
// via statfs — the no-write way to predict the EROFS refusal secureAFHomeForPath's
// os.Chmod produces on the AF home. MNT_RDONLY is the kernel's mounted-read-only
// flag; an owner on such a mount cannot chmod either, so this catches the case the
// uid comparison cannot.
func afHomeReadOnlyFSProbe(dir string) (bool, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false, err
	}
	return st.Flags&unix.MNT_RDONLY != 0, nil
}
