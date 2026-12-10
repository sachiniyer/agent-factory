package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// globalConfigTomlPath returns the absolute path of the canonical global
// config.toml (#1030). It is also the lock target every config.toml writer
// shares, so they serialize against each other.
func globalConfigTomlPath() (string, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to get config directory: %w", err)
	}
	return filepath.Join(configDir, TomlConfigFileName), nil
}

// loadConfigLocked re-reads config.toml from inside the config file lock
// without taking it, mirroring the raw read SetGlobalConfigValue does under the
// same lock. Callers MUST already hold the lock (withFollowedFileLock is the
// only intended way in); the re-read is what lets a load-modify-persist
// sequence see the writes that landed before it won the lock.
//
// A config.toml that is missing or contentless here is either an empty stub
// the load deliberately left untouched (#4483 — a zero-byte config.json
// satisfies the load with defaults while this file stays absent) or a file
// removed in the window between the two — the same case LoadConfig answers
// with defaults, answered the same way.
//
// The read goes through the LOCKED handle, not through the path it was reached
// through. Reopening the link by name lets the kernel resolve it again, so a
// link that moved after acquisition would feed this sequence bytes from a file
// the lock does not cover (#3688) — and a symlinked AF home does that to an
// ORDINARY config.toml, whose path never changes spelling (#3697). What the
// user is shown stays the link.
func loadConfigLocked(locked lockedTarget) (*Config, error) {
	data, err := locked.read()
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return nil, fmt.Errorf("failed to read config file %s: %w", prettyHomePath(locked.link), err)
	}
	if isEffectivelyEmptyToml(data) {
		return DefaultConfig(), nil
	}
	return parseLoadedConfigTOML(data, prettyHomePath(locked.link), locked.link)
}

// saveConfigLocked saves the configuration to disk as config.toml WITHOUT
// taking the config file lock. Callers must already hold it — use SaveConfig
// for a standalone write; it takes withFollowedFileLock itself. Re-locking
// from the same process deadlocks rather than recursing.
//
// It writes only the TOML file — the canonical global config since #1030:
// writing config.json would resurrect the "both files exist" shadow state that
// conversion exists to retire.
func saveConfigLocked(locked lockedTarget, config *Config) error {
	config.SchemaVersion = GlobalConfigSchemaVersion
	data, err := marshalGlobalConfigTOML(config, config.source.shape)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	// The write goes to the file the caller's lock covers, and the writer
	// creates (and hardens) the config directory on the way — the MkdirAll this
	// function used to do itself, now that it no longer derives a path.
	return locked.write(data, 0644)
}

// SaveConfig persists the whole global config under the config file lock, so a
// standalone write serializes against `af config set` instead of racing it
// (#1838).
//
// This is a blind whole-file write: it clobbers whatever another writer changed
// since the caller's snapshot. Only use it when the config being written is
// authoritative (first-run seeding, tests). Note that SetGlobalConfigValue is
// NOT the model: it writes the one key surgically and deliberately does not
// carry a loaded snapshot into the write (#2412), so it has no read to
// serialize against the write in the first place.
//
// Must NOT be called from inside a withFollowedFileLock body over the same
// file: the lock is not reentrant, so the nested acquisition would deadlock.
// Use saveConfigLocked there.
func SaveConfig(config *Config) error {
	tomlPath, err := globalConfigTomlPath()
	if err != nil {
		return err
	}
	return withFollowedFileLock(tomlPath, func(locked lockedTarget) error {
		return saveConfigLocked(locked, config)
	})
}
