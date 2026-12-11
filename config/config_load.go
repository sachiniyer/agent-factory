package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sachiniyer/agent-factory/log"
)

// LoadConfig reads the user's config file, validates it, and returns the
// resulting Config.
//
// Format resolution (#1030): config.toml is the canonical global config.
// When it exists it is authoritative and config.json is ignored (with a
// warning naming the shadowed file) — the two are never merged. When only a
// legacy config.json exists it is converted to config.toml once, on this
// load (convertJSONToTOML); from then on config.toml is the file to edit.
// First run, with neither file present, materializes config.toml directly.
//
// Error handling distinguishes "no config yet" from "config present but
// unusable" so a user whose settings are being ignored gets told why instead
// of silently inheriting defaults (#734):
//   - Neither file exists → DefaultConfig() is materialized as config.toml,
//     with no error. This is the first-run path and must keep working.
//   - A contentless config file (zero-byte or, for TOML, an empty document such
//     as whitespace/BOM/comments only)
//     with no other config present is ambiguous: it is either the fingerprint
//     of a failed/partial first-run write (#864, a regression of #838) or a
//     LIVE file whose in-place rewrite is half done (#4483) — shell `>` and
//     in-place editors truncate first, producing exactly this shape, and
//     nothing about the file can tell the two apart. A read must never
//     delete user data, so the load NEVER removes or rewrites the stub: it
//     returns defaults in memory with a warning. The failed-write case
//     still recovers — startup runs on defaults rather than wedging — and
//     the stub heals on the next config write; a writer that was mid-edit
//     keeps its file. A contentless config.toml sitting beside a real
//     config.json is instead a hand-made shadow and stays a loud error, so
//     re-materializing can never silently discard the config.json's
//     settings.
//   - A file exists but cannot be read (permission denied, disk error), or is
//     non-empty yet fails to parse → an error naming the file and the
//     underlying cause is returned. Defaults are NOT substituted, since doing
//     so would hide the user's broken config behind a working-looking app; a
//     config.json that fails to parse is also NOT converted (nothing is
//     renamed), so the user can fix it in place.
//   - A file parses but fails enum validation → an actionable migration error
//     is returned.
//
// This mirrors the error-propagation contract already adopted by
// LoadRepoConfig, where only os.IsNotExist yields defaults.
func LoadConfig() (*Config, error) {
	cfg, _, err := LoadConfigWithDigest()
	return cfg, err
}

// LoadConfigWithDigest is LoadConfig plus the digest of the config.toml bytes it
// parsed, for the one caller that has to prove WHICH file it loaded: a live
// config apply, whose save then compares the digest against the bytes it wrote
// to decide whether it may claim the daemon is serving this save's value (#4247).
//
// The digest is Known only on the canonical path — the single os.ReadFile of
// config.toml in loadConfig below. Every other path (first-run materialization,
// a legacy config.json conversion, an empty stub answered from memory) leaves it
// unknown, because none of them parsed a config.toml a save could have written.
// Unknown never matches, so those loads confirm nothing rather than confirming
// wrongly.
//
// The digest describes what was READ, which is the question a save is asking.
// persistAppearanceMigration below may rewrite the file afterwards; that does not
// change which bytes this load parsed, and so does not change what the running
// daemon is serving.
func LoadConfigWithDigest() (*Config, ConfigDigest, error) {
	if policy := activeAgentPolicy(); policy != nil {
		return policy.globalConfig(), ConfigDigest{}, nil
	}
	var digest ConfigDigest
	cfg, err := loadConfig(&digest)
	if err != nil {
		return nil, ConfigDigest{}, err
	}
	// All successful normal paths converge here after releasing conversion locks,
	// including a concurrent winner adopted by conversion or materialization.
	cfg, err = persistAppearanceMigration(cfg)
	if err != nil {
		return nil, ConfigDigest{}, err
	}
	return cfg, digest, nil
}

// loadConfig reports into readDigest, when non-nil, the digest of the canonical
// config.toml read — and only there. Every other return leaves it untouched at
// its unknown zero value, which is the honest answer: no config.toml a save
// wrote was parsed on those paths.
func loadConfig(readDigest *ConfigDigest) (*Config, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get config directory: %w", err)
	}
	// Establish the owner-only boundary before reading or materializing any
	// state. Besides making first-run creation safe, this repairs a default AF
	// home left 0755 by an older version even when config.toml already exists and
	// this load would otherwise perform no write at all (#2197).
	if err := secureAFHomeForPath(filepath.Join(configDir, TomlConfigFileName)); err != nil {
		return nil, fmt.Errorf("failed to secure config directory: %w", err)
	}

	configPath := filepath.Join(configDir, ConfigFileName)
	prettyConfigPath := prettyHomePath(configPath)
	tomlPath := filepath.Join(configDir, TomlConfigFileName)
	prettyTomlPath := prettyHomePath(tomlPath)

	// A DANGLING symlink reads as ENOENT, which would send this straight past
	// the JSON branch into materializeDefaultConfig — whose exclusive create then
	// fails EEXIST on the link itself, and whose failed reread falls through to
	// an in-memory DefaultConfig with no error at all. af would start on defaults
	// while the operator believes it is reading their dotfiles config, silently
	// changing every setting including the listener (#3660 review).
	//
	// It is the same broken link AtomicWriteFileFollowingLink refuses, so it is
	// refused the same way, naming both ends.
	if err := RefuseDanglingConfigLink(tomlPath); err != nil {
		return nil, err
	}

	// 1. config.toml is canonical whenever it exists.
	tomlData, tomlErr := os.ReadFile(tomlPath)
	if tomlErr == nil {
		jsonExists := fileExists(configPath)
		if isEffectivelyEmptyToml(tomlData) {
			// A contentless config.toml is ambiguous now that first run
			// materializes TOML: it is either a failed first-run write (#864)
			// or a hand-made stub. Disambiguate by config.json — with a real
			// config.json beside it, re-materializing would silently discard
			// those settings, so keep the loud shadow error.
			if jsonExists {
				return parseConfigTOML(tomlData, prettyTomlPath)
			}
			// A SYMLINK is never a failed first-run write — that path creates a
			// regular file — so the #864 ambiguity this branch disambiguates does
			// not arise, and removing it would unlink the operator's dotfiles
			// arrangement just for starting af (#3660 review). Contentless through
			// a link is a hand-made stub by construction: report it loudly and
			// leave the link alone.
			if info, lerr := os.Lstat(tomlPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return parseConfigTOML(tomlData, prettyTomlPath)
			}
			// What remains is either a failed first-run stub or a live file
			// whose in-place rewrite is half done — and no property of the
			// file distinguishes them (#4483). Removing it here unlinked the
			// writer's descriptor: its content landed in an unlinked inode
			// and re-materialized defaults won, silently replacing the user's
			// entire config while LoadConfig returned nil. A read must never
			// delete user data, so the stub is left for whoever holds it and
			// the load answers defaults in memory — which is also all #864's
			// failed write ever needed to keep startup from wedging.
			return emptyConfigStubLoad(prettyTomlPath)
		}
		if jsonExists {
			log.WarningLog.Printf("both %s and %s exist; %s is canonical and %s is ignored — delete or rename %s to silence this warning",
				prettyTomlPath, prettyConfigPath, prettyTomlPath, prettyConfigPath, prettyConfigPath)
		}
		// The canonical read, and the only one a save can be compared against:
		// tomlData is the whole file, and parseLoadedConfigTOML parses this
		// buffer rather than reading again. A shadowing config.json changes
		// nothing here — it is ignored, loudly, and config.toml still decides.
		if readDigest != nil {
			*readDigest = digestConfigBytes(tomlData)
		}
		return parseLoadedConfigTOML(tomlData, prettyTomlPath, tomlPath)
	}
	if !os.IsNotExist(tomlErr) {
		return nil, fmt.Errorf("failed to read config file %s: %w", prettyTomlPath, tomlErr)
	}

	// 2. No config.toml. Read the legacy config.json. A DANGLING config.json
	// symlink reads as ENOENT here too, which would fall through to
	// materializeDefaultConfig as if no file existed — af would start on
	// defaults without stopping or naming the link, diverging from the
	// dangling-config.toml behavior the tomlPath guard above guarantees.
	// Refuse it the same way, naming both ends (#3660 review).
	if err := RefuseDanglingConfigLink(configPath); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Neither file exists → first run: materialize config.toml.
			return materializeDefaultConfig(configDir, tomlPath, prettyTomlPath)
		}
		return nil, fmt.Errorf("failed to read config file %s: %w", prettyConfigPath, err)
	}

	// A zero-byte config.json with no config.toml is the same ambiguous shape:
	// a failed first-run write from a pre-TOML af (#864), or a live file whose
	// in-place rewrite is half done (#4483). Same rule — a read never deletes:
	// defaults in memory, the file untouched. If a writer completes it, the
	// next load parses and converts it as usual.
	if len(data) == 0 {
		return emptyConfigStubLoad(prettyConfigPath)
	}

	// 3. A real config.json with no config.toml → one-time conversion.
	return convertJSONToTOML(configPath, tomlPath, prettyConfigPath, prettyTomlPath)
}

// ReadOnlyConfigLoad is a no-write config snapshot for diagnostics.
type ReadOnlyConfigLoad struct {
	Config       *Config
	Path         string
	Missing      bool
	LegacyJSON   bool
	ShadowedJSON bool
	// EmptyStub identifies a contentless config file startup accepts: an
	// effectively-empty, unshadowed config.toml, or a zero-byte legacy
	// config.json with no config.toml. Startup resolves the same state to
	// in-memory defaults without modifying the file (#4483 — a read never
	// deletes user data), and Config contains those defaults for diagnostics.
	EmptyStub bool
}

// LoadConfigReadOnly reads and validates the active global config without
// materializing defaults, converting config.json, removing empty stubs, or
// writing any file. It is intended for diagnostics such as `af doctor`.
func LoadConfigReadOnly() (ReadOnlyConfigLoad, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return ReadOnlyConfigLoad{}, fmt.Errorf("failed to get config directory: %w", err)
	}

	configPath := filepath.Join(configDir, ConfigFileName)
	prettyConfigPath := prettyHomePath(configPath)
	tomlPath := filepath.Join(configDir, TomlConfigFileName)
	prettyTomlPath := prettyHomePath(tomlPath)

	// Predict startup's secureAFHomeForPath refusal WITHOUT performing the chmod
	// it predicts. loadConfig secures the default AF home (chmod 0700) before
	// reading anything and refuses when that cannot be done; this read-only path
	// did not, so `af config validate`/`af doctor` reported success on a home af
	// refused to start on — a state this used to sail past the way a dangling
	// link does, and for the same reason: a diagnostic that disagrees with the
	// thing it diagnoses is worse than no diagnostic (#3660 review). Only the
	// concrete default home is chmod-repaired at startup, so a custom home, a
	// default-name symlink, or a missing home neither diverges nor is refused
	// here — exactly the homes secureAFHomeForPath leaves alone.
	if err := secureAFHomeRefusalForReadOnly(configDir); err != nil {
		return ReadOnlyConfigLoad{Path: tomlPath}, err
	}

	// The same refusal the startup path makes, and for a sharper reason here: a
	// dangling link reads as ENOENT, which this would report as Missing — so
	// `af config validate` would exit 0 and `af doctor` would advise starting af
	// to write defaults, while af itself refuses to start on that very link. A
	// diagnostic that disagrees with the thing it diagnoses is worse than no
	// diagnostic (#3660 review).
	if err := RefuseDanglingConfigLink(tomlPath); err != nil {
		return ReadOnlyConfigLoad{Path: tomlPath}, err
	}

	tomlData, tomlErr := os.ReadFile(tomlPath)
	if tomlErr == nil {
		// Recognize the same empty-stub candidate startup resolves to defaults.
		// A shadowed config.json or a hand-made symlink stays a loud parse error.
		jsonExists := fileExists(configPath)
		if isEffectivelyEmptyToml(tomlData) && !jsonExists {
			if info, lerr := os.Lstat(tomlPath); lerr != nil || info.Mode()&os.ModeSymlink == 0 {
				cfg := DefaultConfig()
				// Diagnostics agree with startup: the stub resolves to these
				// same in-memory defaults via emptyConfigStubLoad, which owes
				// the missing-claude advice validateConfig owns (#5588).
				warnMissingClaudeOverride(cfg.ProgramOverrides)
				return ReadOnlyConfigLoad{
					Path:      tomlPath,
					EmptyStub: true,
					Config:    cfg,
				}, nil
			}
		}
		cfg, err := parseLoadedConfigTOML(tomlData, prettyTomlPath, tomlPath)
		return ReadOnlyConfigLoad{
			Config:       cfg,
			Path:         tomlPath,
			ShadowedJSON: jsonExists,
		}, err
	}
	if !os.IsNotExist(tomlErr) {
		return ReadOnlyConfigLoad{Path: tomlPath}, fmt.Errorf("failed to read config file %s: %w", prettyTomlPath, tomlErr)
	}

	// The same refusal the config.json read below needs: a dangling
	// config.json symlink reads as ENOENT, which would otherwise report
	// Missing — the exact diagnostic/startup divergence the tomlPath guard
	// above was written to close, reproduced on the legacy path. Refuse it
	// the same way, naming both ends (#3660 review).
	if err := RefuseDanglingConfigLink(configPath); err != nil {
		return ReadOnlyConfigLoad{Path: configPath}, err
	}

	data, err := os.ReadFile(configPath)
	if err == nil {
		// A zero-byte config.json is the same empty stub startup resolves to
		// defaults: leaving it for the parser would report "invalid" for a
		// state af accepts and runs past (#4483 review — diagnostics must agree
		// with startup or they diagnose a file af does not have).
		if len(data) == 0 {
			cfg := DefaultConfig()
			warnMissingClaudeOverride(cfg.ProgramOverrides)
			return ReadOnlyConfigLoad{
				Path:      configPath,
				EmptyStub: true,
				Config:    cfg,
			}, nil
		}
		cfg, parseErr := parseLoadedConfigJSON(data, prettyConfigPath, configPath)
		return ReadOnlyConfigLoad{
			Config:     cfg,
			Path:       configPath,
			LegacyJSON: true,
		}, parseErr
	}
	if !os.IsNotExist(err) {
		return ReadOnlyConfigLoad{Path: configPath}, fmt.Errorf("failed to read config file %s: %w", prettyConfigPath, err)
	}

	return ReadOnlyConfigLoad{Path: tomlPath, Missing: true}, nil
}

// emptyConfigStubLoad resolves a contentless, regular, unshadowed config file
// to in-memory defaults (#4483). It performs NO filesystem mutation — the
// file may be an in-place rewrite mid-flight, and deleting or rewriting it
// would destroy whatever its writer is about to land. The returned config
// carries the same source bookkeeping materializeDefaultConfig gives a
// create-race loser, so provenance and the appearance-migration no-op check
// see an identical shape. The warning names the file and the remedy; a stub
// left by a crashed first-run write heals on the next config write.
func emptyConfigStubLoad(prettyPath string) (*Config, error) {
	log.WarningLog.Printf("%s is empty — af is running on built-in defaults; the file was left untouched because it may be an edit in progress. Write your settings to it, or delete it and restart af to regenerate defaults", prettyPath)
	cfg := DefaultConfig()
	cfg.source.builtIn = snapshotConfig(cfg)
	// The same probed-shell-value notice materializeDefaultConfig gives the
	// defaults it writes: the values being returned are identical, so the
	// alias-carrying-`exec --` case is reported here too (#3566 parity). The
	// missing-claude advice validateConfig owns is owed here for the same
	// reason: these defaults carry no configured override to gate it (#5588).
	warnGlobalShellValues(cfg, prettyPath)
	warnMissingClaudeOverride(cfg.ProgramOverrides)
	return cfg, nil
}

// fileExists reports whether path exists (any stat error other than
// not-exist — e.g. permission denied — counts as "exists" so a shadowed
// config.json is still flagged rather than silently assumed gone).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !os.IsNotExist(err)
}

// pathOccupied is fileExists for choosing a name NOBODY else holds. It uses
// Lstat, so a symlink counts as occupied even when it dangles.
//
// fileExists follows links, which is right where the question is "can af read a
// config here" but wrong where the question is "is this name free". A dangling
// <config>.bak link reports ENOENT through Stat, so the backup would be written
// straight over the link — destroying a filesystem entry the user made, and
// breaking the one promise this function exists to keep (#3660 review).
func pathOccupied(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || !os.IsNotExist(err)
}

// availableBackupPath returns the first backup path that does not yet exist:
// base, then base.1, base.2, … so an existing backup is never overwritten.
// The original backup (base) is left untouched, preserving the oldest — and
// most likely real-settings — copy across repeated conversions. Returns an
// error only if an absurd number of backups already exist, in which case the
// caller leaves config.json in place with a warning rather than clobbering.
func availableBackupPath(base string) (string, error) {
	return availableBackupPathWith(base, pathOccupied)
}

// availableBackupPathWith is availableBackupPath with the occupancy question
// injected, so a caller holding a directory open can ask IT rather than ask a
// path that something else can repoint between the question and the write
// (#3697). The naming rule, the ordering rule and the error are one
// implementation either way; only who answers "is this name taken" differs.
func availableBackupPathWith(base string, occupied func(string) bool) (string, error) {
	if !occupied(base) {
		return base, nil
	}
	for i := 1; i < 1000; i++ {
		candidate := fmt.Sprintf("%s.%d", base, i)
		if !occupied(candidate) {
			return candidate, nil
		}
	}
	// Name the remedy, not just the obstruction (#2917). This refuses a write the
	// user asked for and keeps refusing every subsequent one, so an error that
	// only lists the files in the way leaves them stuck: say which directory
	// holds them and that clearing some unblocks the write.
	//
	// What it must NOT say is that removing them is safe. This helper is shared:
	// config conversion passes `<config>.bak`, but writeSchemaMigrationBackup
	// passes `<store>.bak.schema-v<N>`, whose files are the PRE-MIGRATION
	// rollback copies for that store. A blanket "removing them loses nothing"
	// would talk a user into deleting their only way back from a schema
	// migration, and the helper cannot tell the two callers apart (Codex on
	// #2941). Actionable and true beats reassuring and wrong.
	// No ordering advice. "Oldest first" is the natural thing to say and is
	// exactly backwards here: the unsuffixed base is the FIRST backup ever
	// written, so on a repeated convert/downgrade it holds the user's original
	// real settings — which is why this helper never overwrites it. Telling them
	// to clear the oldest points at the one file the code works hardest to keep
	// (Codex on #2941).
	return "", fmt.Errorf("every backup slot is taken: %s and %s.1..999 all exist in %s, so this write "+
		"would have to overwrite one; move or delete backups you have checked you no longer need, then "+
		"retry (%s, with no number, is the earliest one and most likely to hold your original settings)",
		filepath.Base(base), filepath.Base(base), filepath.Dir(base), filepath.Base(base))
}

// GlobalConfigPath returns the path of the global config file that LoadConfig
// reads: config.toml when it exists, otherwise the legacy config.json when
// that exists, otherwise the config.toml path (the file first run creates).
// For display in `af debug` and diagnostics, so they name the real file
// rather than a hardcoded one (#1030).
func GlobalConfigPath() (string, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return "", err
	}
	tomlPath := filepath.Join(configDir, TomlConfigFileName)
	if fileExists(tomlPath) {
		return tomlPath, nil
	}
	jsonPath := filepath.Join(configDir, ConfigFileName)
	if fileExists(jsonPath) {
		return jsonPath, nil
	}
	return tomlPath, nil
}

// convertRenameFailForTest, when non-nil, replaces the config.json → .bak
// rename in convertJSONToTOML with the returned error. Tests use it to
// simulate a crash after the config.toml write but before the rename, and to
// assert the next load treats config.toml as canonical (both files present).
var convertRenameFailForTest func() error

// convertRenameRaceHookForTest, when non-nil, runs after the pre-rename
// confirm passes and before the renameSibling call — the check-then-act
// window a home link retarget slips into (the source is concurrently
// removed, or the link repointed). Tests use it to drive a retarget INTO
// that window and pin the re-confirm the recheck below catches.
var convertRenameRaceHookForTest func()

// convertRaceHookForTest, when non-nil, runs at the top of the conversion
// file-lock body — the point at which a concurrent process that won the lock
// first would already have written config.toml (and renamed config.json).
// Tests use it to materialize that winner state and pin the lost-race
// behavior: this process must adopt the winner's config.toml, not re-convert.
var convertRaceHookForTest func()

// convertJSONToTOML performs the one-time json→toml migration (#1030): it
// parses and validates the legacy config.json with the frozen JSON reader,
// writes an equivalent config.toml atomically, then moves config.json aside to
// config.json.bak (or the first free config.json.bak.N — an existing backup is
// never overwritten) so config.toml becomes the single canonical file. The
// whole sequence runs under the config file lock so a CLI and the daemon
// racing the first post-upgrade load produce exactly one conversion; the lock
// body re-checks for a config.toml the winner already wrote and simply loads it.
//
// A config.json that fails to parse or validate is NOT converted and NOT
// renamed: the error is returned so the user can fix the file in place.
//
// The write-then-rename order makes a crash mid-conversion safe: a crash
// before the toml write changes nothing (config.json is still canonical next
// run); a crash after it leaves both files, and LoadConfig's canonical-toml
// rule resolves that to config.toml with a warning. The rename is therefore
// best-effort — a failure is logged, not fatal.
func convertJSONToTOML(configPath, tomlPath, prettyConfigPath, prettyTomlPath string) (*Config, error) {
	var result *Config
	lockErr := withFollowedFileLock(tomlPath, func(locked lockedTarget) error {
		if convertRaceHookForTest != nil {
			convertRaceHookForTest()
		}
		// The winner of a concurrent conversion already wrote config.toml.
		// (Our writes are atomic, so a non-empty config.toml here is complete.)
		// Read the LOCKED file: reopening the link would resolve it again, and a
		// link that moved since acquisition would answer this question about a
		// file the lock does not cover (#3688).
		//
		// Unlike the writers, this branch deliberately does NOT re-confirm and
		// refuse. It is a LOAD — the value it produces is the config af starts
		// on — and the rest of the load path reads through the link outside any
		// lock, so refusing here would make a moved link the one arrangement
		// that stops af from starting at all, over a window that opens once per
		// install (#3696 review).
		if td, err := locked.read(); err == nil {
			if !isEffectivelyEmptyToml(td) {
				cfg, perr := parseLoadedConfigTOML(td, prettyTomlPath, tomlPath)
				if perr != nil {
					return perr
				}
				result = cfg
				return nil
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("failed to read config file %s: %w", prettyTomlPath, err)
		}

		// The pinned directory is the conversion's premise: config.toml is
		// created beside the legacy config.json, so the lock this body holds
		// covers the directory config.json lives in. A config.toml installed
		// as a symlink to ANOTHER directory after LoadConfig observed it
		// missing but before this lock pinned it points dirFD at the symlink
		// target's directory instead, so readSibling and renameSibling below
		// would act on an unrelated file (or, absent one there, leave the real
		// legacy configuration unconverted) — the sibling hazard the pinned
		// directory exists to close, reopened at the file instead of the home.
		// Refuse that one-shot race up front rather than read the wrong file;
		// the home link itself moving mid-operation is confirm's to name.
		if err := locked.confirmSiblingDir(configPath); err != nil {
			return err
		}

		// Re-read config.json under the lock: a racer may have renamed it to
		// .bak, or it may have changed since our pre-lock read. Read it through
		// the pinned directory, not by name: the lock covers config.toml, so
		// os.ReadFile(configPath) resolves the home link afresh at open time, and
		// a home that moved since the lock's confirm would feed this parse bytes
		// from a directory this lock does not cover — the read half of the same
		// sibling hazard migrate.go pins its body against, left path-based here
		// when the conversion was first written and never converted (#3688,
		// #3697).
		data, err := locked.readSibling(configPath)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to read config file %s: %w", prettyConfigPath, err)
		}
		if os.IsNotExist(err) || len(data) == 0 {
			// config.json vanished/was truncated under the lock. A concurrent
			// af converter that won already wrote config.toml and was adopted by
			// locked.read() above — and even if that read missed,
			// materializeDefaultConfig's O_CREATE|O_EXCL create fails EEXIST on
			// the winner's config.toml — so this branch is only reached when an
			// external process (in-place editor, rm, mv) made config.json
			// empty/gone in the inter-read window. The conversion lock
			// serializes af converters, not external editors, so this window is
			// not closed by acquiring the lock.
			//
			// An in-place rewrite may be mid-flight (#4483): the writer
			// truncated config.json first and has not written its content yet.
			// Installing a canonical config.toml of built-in defaults here
			// shadows the user's config.json on the next load — the same
			// in-place-rewrite threat loadConfig's pre-lock zero-byte path
			// declines to write for. A read never deletes user data, and a read
			// never installs a canonical file that shadows an in-flight one
			// either: answer defaults in memory and write nothing, leaving
			// config.json for whoever holds it. If a writer completes it, the
			// next load parses and converts it as usual. (Mirrors loadConfig's
			// pre-lock path.)
			cfg, mErr := emptyConfigStubLoad(prettyConfigPath)
			if mErr != nil {
				return mErr
			}
			result = cfg
			return nil
		}

		cfg, err := parseConfigForConversion(data, prettyConfigPath)
		if err != nil {
			return err // invalid config.json: do not convert or rename it.
		}

		legacyMetadata, _ := metadataForSource(data, prettyConfigPath, FormatJSON)
		tomlBytes, err := marshalGlobalConfigTOML(cfg, legacyMetadata.shape)
		if err == nil && len(appearanceMigrationKeys(legacyMetadata.shape)) > 0 {
			tomlBytes, err = preserveJSONUnknownTOML(tomlBytes, legacyMetadata.shape)
		}
		if err != nil {
			return fmt.Errorf("failed to marshal config %s as TOML: %w", prettyConfigPath, err)
		}
		if err := locked.write(tomlBytes, 0644); err != nil {
			return fmt.Errorf("failed to write %s during conversion: %w", prettyTomlPath, err)
		}

		warnAppearanceMigration(prettyConfigPath, appearanceMigrationKeys(legacyMetadata.shape), cfg.Appearance)

		// Never overwrite an existing backup: a downgrade can regenerate a
		// defaults config.json that a *second* conversion would otherwise
		// rename onto config.json.bak, clobbering the user's ORIGINAL
		// real-settings backup from the first conversion (Greptile on #1148).
		// Pick the first free config.json.bak / .bak.1 / .bak.2 … so the
		// oldest backup — the one most likely to hold real settings — is
		// preserved and each later conversion lands beside it.
		//
		// The slot is chosen, and the move is made, against the pinned
		// directory, the way migrate.go chooses and writes its own backup: the
		// conversion locks config.toml and renames its sibling config.json, so
		// a path-based availableBackupPath / os.Rename pair resolves the home
		// link at each call and can act on a directory this lock does not cover
		// after a mid-conversion retarget — silently renaming another home's
		// active config.json to a .bak slot it never earned. The pinned
		// availableBackupPathWith asks the fd the lock holds open whether a
		// backup name is free, and renameSibling renames within that fd, so a
		// link that moves mid-conversion is followed nowhere rather than
		// somewhere the lock never reached (#3688, #3697).
		bakPath, bakErr := availableBackupPathWith(configPath+".bak", locked.siblingOccupied)
		renameErr := bakErr
		retargetRefused := false
		if renameErr == nil {
			// A retarget since the locked write has already been answered for the
			// bytes — config.toml landed in the pinned directory whatever the
			// link did — but the rename still mutates a sibling, and acting on it
			// while the link names another home leaves the legacy config.json in
			// place in the locked directory and reports a clean conversion of a
			// home that is no longer this one. Confirm, the way migrate.go does
			// before its backup, so a moved link is refused loudly. The move is
			// best-effort — config.toml is canonical next load — so the refusal
			// is logged, not fatal, the same as any other rename failure.
			if cErr := locked.confirm(); cErr != nil {
				renameErr = cErr
				retargetRefused = true
			} else {
				renameErr = func() error {
					if convertRenameFailForTest != nil {
						return convertRenameFailForTest()
					}
					if convertRenameRaceHookForTest != nil {
						convertRenameRaceHookForTest()
					}
					return locked.renameSibling(configPath, bakPath)
				}()
			}
		}
		if renameErr != nil {
			// config.toml is already written and will be canonical next load;
			// leaving config.json in place only costs a "both files" warning.
			// Re-check the link: confirm() passed before the rename, but the
			// rename can still fail because the home link moved between confirm
			// and renameSibling (the source was concurrently removed, or the
			// link retargeted). In that case prettyConfigPath now names another
			// home's active config.json, so a "delete it yourself" instruction
			// aimed at it would delete the wrong file. Re-confirm to distinguish
			// a retarget from an ordinary rename failure; on a retarget, name
			// the pinned source the lock still covers and omit the deletion
			// instruction, the same as a confirm failure up front.
			if !retargetRefused {
				if cErr := locked.confirm(); cErr != nil {
					retargetRefused = true
				}
			}
			pinnedToml := filepath.Join(locked.dirResolved, filepath.Base(tomlPath))
			if retargetRefused {
				// The link moved after the write, so prettyConfigPath and
				// prettyTomlPath — the link — no longer reach the files this
				// conversion touched: a "delete it yourself" instruction aimed
				// at prettyConfigPath could remove another home's only config,
				// and naming prettyTomlPath as canonical points the user at a
				// file in the new home this conversion never wrote. Name the
				// pinned locations the lock still covers instead, and let the
				// next run move the original aside once the home is stable.
				// Classify ENOENT independently of the retarget: a rename that
				// returned ENOENT means the source was removed during
				// conversion, so the original may no longer exist at the pinned
				// source — do not assert it remains and recommend a rerun that
				// has nothing to move.
				pinnedSource := filepath.Join(locked.dirResolved, filepath.Base(configPath))
				if os.IsNotExist(renameErr) {
					log.WarningLog.Printf("migrated config to %s, but could not move the original %s aside: %v — %s is now canonical; the original may no longer exist at %s (it was removed during conversion; the home moved, so %s no longer reaches it)",
						pinnedToml, prettyConfigPath, renameErr, pinnedToml, pinnedSource, prettyConfigPath)
				} else {
					log.WarningLog.Printf("migrated config to %s, but could not move the original %s aside: %v — %s is now canonical; the original remains at %s (the home moved, so %s no longer reaches it); re-run to move it aside once the home symlink is stable",
						pinnedToml, prettyConfigPath, renameErr, pinnedToml, pinnedSource, prettyConfigPath)
				}
			} else {
				// The link can move again between this recheck and the user
				// acting on the message, so prettyConfigPath — the link — is
				// not a safe target for a deletion instruction: by the time the
				// user follows it, it could reach another home's active
				// config. Name the pinned source the lock still covers, the
				// same as a retarget refusal, and let the next run move it
				// aside. An editor that removed config.json between the locked
				// write and renameSibling surfaces here as an ENOENT rename
				// with a stable home; the original no longer sits at the
				// pinned source, so say it may remain rather than asserting it
				// does and recommending a rerun that has nothing to move.
				pinnedSource := filepath.Join(locked.dirResolved, filepath.Base(configPath))
				if os.IsNotExist(renameErr) {
					log.WarningLog.Printf("migrated config to %s, but could not move the original %s aside: %v — %s is now canonical; the original may no longer exist at %s (it was removed during conversion), so there is nothing to move aside",
						prettyTomlPath, prettyConfigPath, renameErr, prettyTomlPath, pinnedSource)
				} else {
					log.WarningLog.Printf("migrated config to %s, but could not move the original %s aside: %v — %s is now canonical; the original remains at %s; re-run to move it aside",
						prettyTomlPath, prettyConfigPath, renameErr, prettyTomlPath, pinnedSource)
				}
			}
		} else {
			// Re-confirm after a successful rename: renameSibling goes through
			// the pinned fd, so a home link that retargeted between the
			// pre-rename confirm and the rename still succeeds — the move
			// landed in the locked directory whatever the link did. But
			// prettyTomlPath and prettyHomePath(bakPath) resolve the link
			// afresh, so after a retarget they name the NEW home, and the
			// unqualified success below would report a clean move of paths
			// that no longer reach the files this conversion touched. Confirm
			// again and report the retarget (naming the pinned locations)
			// rather than logging an unqualified success through the moved
			// link.
			if cErr := locked.confirm(); cErr != nil {
				pinnedToml := filepath.Join(locked.dirResolved, filepath.Base(tomlPath))
				pinnedBak := filepath.Join(locked.dirResolved, filepath.Base(bakPath))
				log.WarningLog.Printf("migrated config to TOML in the locked directory (wrote %s and moved the original to %s), but the home symlink moved during the conversion: %s and %s now reach another home — %s is now canonical; re-run once the home symlink is stable to point it at %s",
					pinnedToml, pinnedBak, prettyTomlPath, prettyHomePath(bakPath), pinnedToml, pinnedToml)
			} else {
				log.InfoLog.Printf("migrated config to TOML: wrote %s and moved the original to %s — edit %s from now on",
					prettyTomlPath, prettyHomePath(bakPath), prettyTomlPath)
			}
		}
		result, err = parseLoadedConfigTOML(tomlBytes, prettyTomlPath, tomlPath)
		if err != nil {
			return fmt.Errorf("failed to reload converted config %s: %w", prettyTomlPath, err)
		}
		return nil
	})
	if lockErr != nil {
		return nil, lockErr
	}
	return result, nil
}

// materializeRaceHookForTest, when non-nil, runs between LoadConfig observing
// no config file and the exclusive create below. Tests use it to recreate the
// file in that window and pin the lost-race behavior.
var materializeRaceHookForTest func()

// materializeDefaultConfig handles the no-config-file branch of LoadConfig,
// writing DefaultConfig() to config.toml (#1030). A missing config is only
// expected on first run; when the config dir visibly already carries state,
// the user's settings file was deleted out from under us, and regenerating
// defaults silently would disguise the loss as normal operation (#837) — so
// that case logs at ERROR level before materializing (the app still needs a
// config to run). The write itself is create-exclusive: if another process
// writes config.toml between our read and our create, that file wins and is
// returned instead of being clobbered.
func materializeDefaultConfig(configDir, tomlPath, prettyTomlPath string) (*Config, error) {
	if configDirInitialized(configDir) {
		log.ErrorLog.Printf("no config file (config.toml/config.json) in an initialized config dir (%s) — materializing defaults; previous settings are lost", prettyHomePath(configDir))
	}
	if materializeRaceHookForTest != nil {
		materializeRaceHookForTest()
	}

	defaultCfg := DefaultConfig()
	defaultCfg.source.builtIn = snapshotConfig(defaultCfg)
	// This path writes the defaults and returns them WITHOUT going through
	// validateConfig, so the first load after a first run is the one load that
	// would otherwise say nothing about a probed claude alias carrying `exec --`
	// (#3566 review). Everything here came from the defaults, so the value also
	// matches af's probe and the warning carries its "check that alias too" note
	// alongside the path of the file it is about to create. The missing-claude
	// advice is owed for the same reason — these defaults have a claude override
	// only when the probe found one (#5588).
	warnGlobalShellValues(defaultCfg, prettyTomlPath)
	warnMissingClaudeOverride(defaultCfg.ProgramOverrides)
	created, saveErr := writeConfigIfMissing(tomlPath, defaultCfg)
	if saveErr != nil {
		log.WarningLog.Printf("failed to save default config: %v", saveErr)
		return defaultCfg, nil
	}
	if !created {
		// Lost the create race: a concurrent process wrote config.toml after
		// our read. Treat its file as authoritative.
		if data, err := os.ReadFile(tomlPath); err == nil {
			if !isEffectivelyEmptyToml(data) {
				return parseLoadedConfigTOML(data, prettyTomlPath, tomlPath)
			}
			// The winner's file is contentless. Through a SYMLINK that is the
			// hand-made-stub case the steady-state path reports loudly, and the
			// verdict must not depend on whether the link was installed before
			// startup or during it — the same arrangement cannot mean "loud
			// error" one moment and "silent defaults" the next (#3660 review).
			if info, lerr := os.Lstat(tomlPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return parseConfigTOML(data, prettyTomlPath)
			}
		}
		// The concurrent file vanished or is empty; fall back to in-memory
		// defaults without another write attempt — UNLESS what actually
		// occupies the path is a broken link. The earlier check cannot cover
		// this: check-then-act is not atomic, and materializeRaceHookForTest
		// exists because another process really can install one in this window.
		// The exclusive create then reports EEXIST on the link and the reread
		// fails, which would land right back on silent defaults — the exact
		// outcome RefuseDanglingConfigLink was added to stop (#3660 review).
		if err := RefuseDanglingConfigLink(tomlPath); err != nil {
			return nil, err
		}
	}
	if created {
		data, err := marshalGlobalConfigTOML(defaultCfg, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal materialized config metadata: %w", err)
		}
		if err := attachConfigSource(defaultCfg, data, tomlPath, FormatTOML); err != nil {
			return nil, fmt.Errorf("failed to record materialized config presence: %w", err)
		}
	}
	return defaultCfg, nil
}

// configDirInitialized reports whether configDir already carries application
// state — an instances/ or repos/ subdirectory, or a daemon.pid — meaning a
// missing config file there is a settings loss, not a first run.
func configDirInitialized(configDir string) bool {
	for _, marker := range []string{"instances", "repos"} {
		if fi, err := os.Stat(filepath.Join(configDir, marker)); err == nil && fi.IsDir() {
			return true
		}
	}
	_, err := os.Stat(filepath.Join(configDir, "daemon.pid"))
	return err == nil
}

// writeConfigForceFailForTest, when non-nil, replaces the f.Write call in
// writeConfigIfMissing with the returned error. Tests use it to exercise the
// "write failed after O_EXCL created the file" path and assert the zero-byte
// stub is cleaned up (#864) — a failure the real os.File.Write cannot be
// induced to produce deterministically.
var writeConfigForceFailForTest func() error

// writeConfigIfMissing persists config to configPath (a config.toml path,
// #1030) with O_CREATE|O_EXCL semantics. Returns created=false (and no error)
// when the file already exists, so a concurrently written config is never
// overwritten.
func writeConfigIfMissing(configPath string, config *Config) (bool, error) {
	if err := ensureStorageParent(configPath); err != nil {
		return false, fmt.Errorf("failed to create config directory: %w", err)
	}
	data, err := marshalGlobalConfigTOML(config, config.source.shape)
	if err != nil {
		return false, fmt.Errorf("failed to marshal config: %w", err)
	}

	f, err := os.OpenFile(configPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to create config file: %w", err)
	}
	writeErr := func() error {
		if writeConfigForceFailForTest != nil {
			return writeConfigForceFailForTest()
		}
		_, err := f.Write(data)
		return err
	}()
	if writeErr != nil {
		_ = f.Close()
		// Remove the freshly created stub so a failed write never leaves a
		// zero-byte (or partial) config.toml behind to wedge the next startup
		// (#864). Only the write path cleans up: a Close error means the bytes
		// already reached the file, so it may be a complete config worth
		// keeping rather than discarding.
		_ = os.Remove(configPath)
		return true, fmt.Errorf("failed to write config file: %w", writeErr)
	}
	if err := f.Close(); err != nil {
		return true, fmt.Errorf("failed to close config file: %w", err)
	}
	return true, nil
}
