//go:build !linux && !darwin

package config

// afHomeReadOnlyFSProbe cannot identify a read-only mount on this platform, so
// it reports "not read-only": the EROFS refusal is not predicted here and the uid
// comparison stands as the only predictor. Conservative — it never refuses a
// state startup might accept on read-only grounds — mirroring the
// singleton_lock_fs_other pattern of refusing to make claims about an unknown
// filesystem rather than risk a fabricated positive.
func afHomeReadOnlyFSProbe(string) (bool, error) { return false, nil }
