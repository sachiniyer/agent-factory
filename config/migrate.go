package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/aymanbagabas/go-udiff"

	"github.com/sachiniyer/agent-factory/log"
)

// MigrateGlobalConfig rewrites the deprecated spellings in the global config
// to their current ones, in place (#3624). It is the verb every deprecated-key
// warning now names.
//
// The contract, in the order it matters:
//
//   - It changes SPELLING, never meaning. Every migrated value is carried over
//     byte-for-byte where the source wrote it on one line, and the rewritten
//     file is re-parsed and compared against the original config before
//     anything is written: a migration that would change a single effective
//     value is an internal error, not a write.
//   - It is idempotent. A second run finds no deprecated flat spelling and
//     reports that there was nothing to migrate.
//   - It refuses rather than choose. A key written in BOTH spellings with
//     DIFFERENT values has no migration that does not pick a value for the
//     reader, so the whole run refuses, names the key, and writes nothing.
//   - It leaves what it cannot rewrite, and says so. A deprecated key with no
//     in-file migration is reported with its manual step and left exactly
//     where it is.
//   - It removes what no longer exists. A removed feature's keys — today the
//     root agent's root_agents and [root_agent] (#8247) — have no successor
//     spelling to carry them to and nothing that still reads them, so the
//     migration's job is deletion: the whole table is excised in whatever
//     form it was written and the removal is reported alongside the moves.
//   - The readers of the old spellings stay, so an older config keeps loading and
//     the running configuration is untouched. The reverse is narrower and worth
//     stating plainly: the GROUPED spellings have only been read since #3354
//     (2026-08-14), so an af older than that falls back to the built-in default
//     for a migrated key instead of reading it. For every key in the table that
//     default is the conservative one — a loopback listener, strict host-key
//     verification, no credential mount — so a downgrade past that boundary
//     loses the setting in the safe direction, and the .bak restores it.
//
// A legacy config.json is converted to config.toml on the way in (the ordinary
// LoadConfig conversion), which is what makes the flat JSON spellings — the
// permanent, correct spelling in that format — reachable by this at all.
func MigrateGlobalConfig() (*MigrationResult, error) {
	configDir, err := GetConfigDir()
	if err != nil {
		return nil, err
	}
	tomlPath := filepath.Join(configDir, TomlConfigFileName)

	// Whether the precondition below is about to CONVERT a legacy config.json
	// has to be observed before it runs. Reporting "nothing to migrate" after
	// silently rewriting the user's config into a different file and moving the
	// original aside would be false in the way that matters most — it describes
	// a run that changed nothing when the run changed which file af reads
	// (#3624 review).
	converting := !fileExists(tomlPath) && fileExists(filepath.Join(configDir, ConfigFileName))

	// Precondition, exactly as `af config set` uses it: convert a legacy
	// config.json or materialize first-run defaults so config.toml exists when
	// it should, and prove the current file loads, so a later parse failure is
	// unambiguously this migration's fault. An empty stub stays a stub — the
	// load answers it with defaults and leaves it (#4483) — so the locked body
	// below tolerates a missing or contentless file as an empty document.
	if _, err := LoadConfig(); err != nil {
		return nil, fmt.Errorf("refusing to migrate: the current config does not load: %w", err)
	}

	var result *MigrationResult
	if err := withFollowedFileLock(tomlPath, func(locked lockedTarget) error {
		var err error
		result, err = migrateConfigFile(locked)
		return err
	}); err != nil {
		return nil, err
	}
	result.ConvertedFromJSON = converting && fileExists(tomlPath)
	return result, nil
}

// PersonalConfigMigration is one personal per-project config the run examined:
// either a result from the same machinery the global file gets, or the reason
// that file could not be migrated (its warning — and the load-time notice —
// stays until the cause is repaired and migrate is run again).
type PersonalConfigMigration struct {
	// Result is the file's migration outcome. Nil only when Err is set.
	Result *MigrationResult `json:"result,omitempty"`
	// Err is the per-file failure — a config that does not parse, a lock that
	// could not be taken, a rewrite that refused. Carried rather than fatal so
	// one broken file never blocks the rest of the registry.
	Err string `json:"error,omitempty"`
}

// MigrateProjectPersonalConfigs runs the same migration across every reachable
// personal per-project config (#8247): the deprecation warning those files
// emit names `af config migrate` as the remedy, so the verb has to reach the
// file the warning is about — otherwise following it never ends the warning.
//
// Personal configs live one per project under the registry directory. The
// machinery is identical to the global file's — lock, backup, diff, re-parse,
// drift check — with one deliberate difference in the emptied-document rule:
// a personal file must never carry the schema_version stamp migrate uses to
// keep an emptied GLOBAL file loadable (schema_version is not a personal key —
// stamping it would make the file unloadable, which is the louder failure).
// Per the personal loader's own contract — `af config unset` deletes an
// emptied file — a file whose only content was removed keys is deleted
// instead, and the delete is of the config.toml PATH: a symlinked one loses
// only the link, its target left byte-identical, because migrate never
// deletes or empties anything outside the project registry (#8247).
// Registry-level failures (the directory cannot be listed) are the only fatal
// ones.
func MigrateProjectPersonalConfigs() ([]PersonalConfigMigration, error) {
	registryDir, err := ProjectRegistryDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(registryDir)
	switch {
	case os.IsNotExist(err):
		return nil, nil // no registry, no personal configs — nothing to reach
	case err != nil:
		return nil, fmt.Errorf("cannot list the project registry for personal config migration: %w", err)
	}
	var out []PersonalConfigMigration
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(registryDir, entry.Name(), TomlConfigFileName)
		if !fileExists(path) {
			continue
		}
		var result *MigrationResult
		lerr := withFollowedFileLock(path, func(locked lockedTarget) error {
			var err error
			result, err = migrateConfigFileWithPolicy(locked, migrateDocPersonal)
			return err
		})
		if lerr != nil {
			out = append(out, PersonalConfigMigration{Result: &MigrationResult{Path: path}, Err: lerr.Error()})
			continue
		}
		out = append(out, PersonalConfigMigration{Result: result})
	}
	return out, nil
}

// MigrationResult is one `af config migrate` run.
type MigrationResult struct {
	// Path is the file that was examined, whether or not it changed.
	Path string `json:"path"`
	// Backup is the copy of the pre-migration file, empty when nothing was
	// written.
	Backup string `json:"backup,omitempty"`
	// Migrated lists the keys that moved to their current spelling.
	Migrated []MigratedKey `json:"migrated"`
	// Removed lists the removed-feature keys the run deleted outright —
	// there was no successor spelling to move them to (#8247).
	Removed []string `json:"removed,omitempty"`
	// Left lists the deprecated keys that have no in-file migration and so
	// stayed exactly where they were, each with the step that ends it.
	Left []UnmigratedKey `json:"left,omitempty"`
	// Diff is the unified diff of the rewrite, empty when nothing changed.
	Diff string `json:"diff,omitempty"`
	// ConvertedFromJSON records that a legacy config.json was converted to
	// config.toml on the way in — af's ordinary conversion, but it moves the
	// user's original aside, so a run that reports no migrated keys still has
	// something to say for itself.
	ConvertedFromJSON bool `json:"converted_from_json,omitempty"`
	// DeletedFile records that the file was removed rather than rewritten:
	// a personal project config whose only content was removed-feature keys is
	// deleted per the personal loader's own emptied-file rule (#8247) — the
	// schema_version stamp the global file gets is not a valid personal key.
	DeletedFile bool `json:"deleted_file,omitempty"`
	// RemovedLinkTarget names the file a removed LINK resolved to, when the
	// emptied personal config was a symlink: the link is what migrate removes
	// and this is the path it left byte-identical, so the report can say so.
	// Empty when the removed path was a regular file, or nothing was removed.
	RemovedLinkTarget string `json:"removed_link_target,omitempty"`
	// Personal carries the per-project personal-config results when the run
	// reached them — populated by the caller alongside the global result so
	// the --json envelope keeps its top-level shape (#8247).
	Personal []PersonalConfigMigration `json:"personal,omitempty"`
	// Cautions are consequences of THIS migration the reader has to know about,
	// not general advice — today, the one downgrade that costs a security
	// setting rather than a convenience one.
	Cautions []string `json:"cautions,omitempty"`
}

// Changed reports whether the run rewrote (or, for a personal file, deleted)
// the file.
func (r *MigrationResult) Changed() bool {
	return r != nil && (len(r.Migrated) > 0 || len(r.Removed) > 0 || r.DeletedFile)
}

// removedConfigKeys lists the removed features' config keys migrate strips
// outright — they are inert, so the migration's job is deletion rather than a
// spelling move. The load-time notice for each names this verb; removed.go's
// table owns the notice itself. A dotted entry is one leaf of a table; the rest
// are top-level keys or tables.
var removedConfigKeys = []string{LegacyRootAgentsKey, "root_agent", "preview_listen_addr", "network.preview_listen_addr"}

// MigratedKey is one deprecated key rewritten to its current spelling.
type MigratedKey struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Value is the setting's effective value, in the canonical form `af config
	// get` prints — the same string whichever spelling the file happened to use,
	// so a --json caller can compare two migrations of one key. It is reported so
	// a caller can show the migration moved a value rather than changed one; the
	// raw TOML token that was actually relocated is deliberately not exposed.
	Value string `json:"value"`
	// Redundant marks a key that was already written in BOTH spellings with the
	// same value: nothing moved, the stale flat line was simply dropped.
	Redundant bool `json:"redundant,omitempty"`
}

// UnmigratedKey is one deprecated key `af config migrate` deliberately left in
// place, with the manual step that ends its warning.
type UnmigratedKey struct {
	Key  string `json:"key"`
	Step string `json:"step"`
	// Why heads the report entry when "has no in-file migration" is not the
	// reason — a root_agents entry CAN move when it names a registered project,
	// so one held back for a cause names that instead (#6957). Empty falls back
	// to the no-migration phrasing.
	Why string `json:"why,omitempty"`
	// Detail names the specific instances the step applies to (the root_agents
	// map's paths), so the reader does not have to open the file to find them.
	Detail []string `json:"detail,omitempty"`
}

// migrateBackupRaceHookForTest, when non-nil, runs after the confirm and before
// the backup is written — the window in which a retarget decides which
// directory the .bak lands in. Tests use it to drive that window; it is the
// backup's counterpart to migrateWriteRaceHookForTest below.
var migrateBackupRaceHookForTest func()

// migrateWriteRaceHookForTest, when non-nil, runs once the backup is on disk
// and before the migrated config is written — the window in which a link
// retarget makes the guarded write refuse with a backup already created. Tests
// use it to drive that window deterministically.
var migrateWriteRaceHookForTest func()

// migrateDeleteRaceHookForTest, when non-nil, runs after the final confirm and
// before the emptied personal config is deleted — the window in which a home
// link repoint made the path-based os.Remove that used to live here unlink
// another home's config. Pinned deletion closes it, but the hook keeps it
// reachable by a test the way migrateWriteRaceHookForTest pins the write window.
// It runs only on the delete branch of migrateConfigFileWithPolicy.
var migrateDeleteRaceHookForTest func()

// migrateDocKind names which parser, rewrite guard and emptied-document rule
// the migrated file answers to.
type migrateDocKind int

const (
	// migrateDocGlobal is ~/.agent-factory/config.toml: validated as a
	// complete global config, and stamped with schema_version when the
	// migration empties it — an effectively empty config.toml is a load
	// error, deleting it leaves a config.toml symlink dangling
	// (RefuseDanglingConfigLink refuses it), and it un-shadows a legacy
	// config.json the TOML was authoritative over.
	migrateDocGlobal migrateDocKind = iota
	// migrateDocPersonal is a per-project config.toml under the project
	// registry: validated with the SAME parser and inheritance the personal
	// loader applies (parseProjectConfig — leaf-level checks only; unwritten
	// leaves inherit the global layer, so global-table ordering rules must
	// not run here, #8247), and deleted when the migration empties it — the
	// personal loader refuses an emptied file by contract, and
	// `af config unset` removes one outright.
	migrateDocPersonal
)

// migrateConfigFile is MigrateGlobalConfig's body, minus the lock and the
// load precondition, so tests can drive it against a file directly.
func migrateConfigFile(locked lockedTarget) (*MigrationResult, error) {
	return migrateConfigFileWithPolicy(locked, migrateDocGlobal)
}

// migrateConfigFileWithPolicy is migrateConfigFile with the document's
// semantics chosen by the caller — see migrateDocKind.
func migrateConfigFileWithPolicy(locked lockedTarget, doc migrateDocKind) (*MigrationResult, error) {
	// Read the file the caller's lock covers, not the path it was reached
	// through: a path re-opened by name is resolved again by the kernel, so a
	// config.toml link — or an AF home link above an ordinary one — that moved
	// after acquisition would have this migration compute a rewrite from one
	// file and land it on another (#3688, #3697).
	prettyPath := prettyHomePath(locked.link)
	raw, err := locked.read()
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to read %s: %w", prettyPath, err)
	}
	// A missing or contentless config.toml under the lock is an empty document.
	// It gets here when a zero-byte
	// config.json satisfied the pre-lock LoadConfig with in-memory defaults
	// (#4483 review), when the file is the empty stub that load now leaves
	// untouched, or when it was removed in the gap before acquisition. Every
	// one of those has no deprecated keys to move: "nothing migrated" is the
	// honest result, and writing a fresh file to say so would touch a file a
	// mid-flight rewrite may be holding open.
	if len(raw) == 0 || isEffectivelyEmptyToml(raw) {
		// "Nothing to migrate" is a claim about a file, so it has to be about
		// the right one — the same obligation the no-migrations path below
		// carries. A config.toml link or symlinked AF home retargeted after
		// the entry confirmation could now name a config that DOES have
		// deprecated keys; returning here without the confirm would report a
		// stale pinned target as a confident empty result (#4485 review).
		if err := locked.confirm(); err != nil {
			return nil, err
		}
		return &MigrationResult{Path: locked.link, Migrated: []MigratedKey{}}, nil
	}
	// The loader supports a leading BOM, so a migration must not quietly strip
	// one. Edits run on the stripped text — every surgical helper expects that —
	// and the prefix goes back on at the write (#3624 review).
	stripped := stripUTF8BOM(raw)
	bom := string(raw[:len(raw)-len(stripped)])
	before := string(stripped)
	metadata, err := metadataForSource(raw, locked.link, FormatTOML)
	if err != nil {
		return nil, tomlParseError("config file "+prettyPath, err)
	}
	// The before-parse doubles as the load check: a file that does not parse
	// under its own layer's rules is left exactly where it is, because a
	// rewrite can no longer prove it changed nothing the user meant. Personal
	// files take the personal parser — with its leaf-level validation and
	// global-layer inheritance — so anything that loads also migrates (#8247).
	var beforeCfg *Config
	var beforePersonal *ProjectConfig
	if doc == migrateDocPersonal {
		beforePersonal, err = parseProjectConfig([]byte(before), locked.link)
	} else {
		beforeCfg, err = parseLoadedConfigTOML([]byte(before), prettyPath, locked.link)
	}
	if err != nil {
		return nil, fmt.Errorf("refusing to migrate: the current config does not load: %w", err)
	}

	result := &MigrationResult{Path: locked.link, Migrated: []MigratedKey{}}
	content := before
	var exempt []string
	for _, deprecation := range configDeprecations() {
		if !deprecation.migratable() {
			if left, ok := unmigratedKey(deprecation, metadata.shape); ok {
				result.Left = append(result.Left, left)
			}
			continue
		}
		alias := *deprecation.alias
		flat, present := metadata.shape[alias.legacy]
		if !present {
			continue
		}
		grouped, groupedPresent := aliasGroupedValue(metadata.shape, alias)
		if groupedPresent {
			if !reflect.DeepEqual(flat, grouped) {
				return nil, ambiguousSpellingError(prettyPath, alias, beforeCfg)
			}
			// Same value in both spellings: the flat line carries no information
			// the grouped one does not, so dropping it changes nothing at all.
			// The dropped line's comment associations go with it — left in
			// place they would read as notes about an unrelated key (#4872).
			updated, _, _, removed := deleteTOMLScalarForMove(content, "", alias.legacy)
			if !removed {
				// The decoded shape says the key is there, so a delete that finds
				// no line means the two disagree about the file. Reporting success
				// here would tell the reader the warning is over while the key —
				// and the warning — are still in the file.
				return nil, unremovableKeyError(alias.legacy, prettyPath)
			}
			content = updated
			value, _ := CurrentValue(beforeCfg, alias.canonical)
			result.Migrated = append(result.Migrated, MigratedKey{
				From: alias.legacy, To: alias.canonical, Value: value, Redundant: true,
			})
			continue
		}
		encoded, ok := tomlRootScalarRawValue(content, alias.legacy)
		if !ok {
			// A value spread over several lines (an array) is re-encoded from the
			// decoded config rather than relocated as raw bytes.
			if encoded, err = encodeAliasValue(beforeCfg, alias); err != nil {
				return nil, err
			}
		}
		// REMOVE BEFORE INSERT, and the order is the fix rather than a preference.
		// Both surgical helpers find a section by scanning for [header] lines, and
		// neither tracks TOML multiline-string state — so a deprecated value that
		// happens to CONTAIN its own destination header, as a free-form
		// `sandbox_ssh = '''…\n[sandbox]\n…'''` command legitimately can, makes
		// the insert believe that section is already open and place the leaf inside
		// the string. Deleting the source first takes that text out of the document
		// before anything scans it. The value was lifted above, so nothing is lost
		// by removing the line early (#3624 review).
		// The key's comment associations move with it (#4872): the contiguous
		// leading block goes above the moved line, its own trailing comment
		// stays on it — anything left at the site reads as a note about
		// whatever line the delete exposes next, including as the NEXT
		// migrated key's leading block.
		updated, comments, trailing, removed := deleteTOMLScalarForMove(content, "", alias.legacy)
		if !removed {
			return nil, unremovableKeyError(alias.legacy, prettyPath)
		}
		content = updated
		if tomlRootDottedTable(content, alias.section) {
			// The destination table is already open as a dotted key, and TOML will
			// not let a [header] re-open it. Join it in the same form.
			content = setTOMLScalarWithLeadingComments(content, "", alias.section+"."+alias.leaf, encoded+trailing, comments)
		} else {
			content = setTOMLScalarWithLeadingComments(content, alias.section, alias.leaf, encoded+trailing, comments)
		}
		// Value is the EFFECTIVE value, never the raw TOML token: a --json caller
		// comparing two migrations of the same setting must not get "0.0.0.0:8443"
		// from one and "'0.0.0.0:8443'" from the other purely because one file
		// happened to write the redundant spelling (#3624 review). The source's
		// own bytes are what got written to the file; they are not the report.
		effective, _ := CurrentValue(beforeCfg, alias.canonical)
		result.Migrated = append(result.Migrated, MigratedKey{From: alias.legacy, To: alias.canonical, Value: effective})
	}
	// A removed feature's keys are stripped outright, in whatever spelling the
	// file happens to carry — [table] headers, sub-tables, root-level dotted
	// keys and inline assignments all define the same table. They name
	// themselves as exemptions for the rewrite guard, since the values they
	// held are inert by definition and their decode is expected to change.
	for _, key := range removedConfigKeys {
		section, leaf, dotted := strings.Cut(key, ".")
		var (
			updated string
			removed bool
		)
		if dotted {
			table, _ := metadata.shape[section].(map[string]any)
			if _, present := table[leaf]; !present {
				continue
			}
			updated, removed = deleteTOMLScalar(content, section, leaf)
		} else {
			if _, present := metadata.shape[key]; !present {
				continue
			}
			if updated, removed, err = removeTOMLTopLevelTable(content, key); err != nil {
				return nil, err
			}
		}
		if !removed {
			return nil, unremovableKeyError(key, prettyPath)
		}
		content = updated
		result.Removed = append(result.Removed, key)
		if !removedPreviewListenAddrKey(key) {
			// Config does not decode preview_listen_addr, so there is nothing to exempt.
			exempt = append(exempt, key)
		}
	}
	if !result.Changed() {
		// "Nothing to migrate" is a claim about a file, so it has to be about
		// the right one. Only the write confirms otherwise, and this path never
		// reaches it (#3696 review).
		if err := locked.confirm(); err != nil {
			return nil, err
		}
		return result, nil
	}

	// The rewritten file must load, and must load to the SAME configuration.
	// This is the whole safety claim of a spelling migration, so it is asserted
	// against the parsed result rather than argued from the edit. The removed
	// keys are named as the intended changes — their values were inert.
	//
	// A rewrite can also empty the document outright: a config that held only
	// removed keys has nothing left once they are excised. What an emptied
	// document becomes is the document's rule (migrateDocKind): the global
	// file gets the schema_version stamp every other writer leaves — deleting
	// it is NOT the answer, an effectively empty config.toml is a load error,
	// a deletion leaves a config.toml symlink dangling (RefuseDanglingConfigLink
	// refuses it), and it un-shadows a legacy config.json the TOML was
	// authoritative over. A personal file is deleted instead — its loader
	// rejects a stamped file (schema_version is not a personal key) — and the
	// delete unlinks the config.toml path itself: a link loses the link and
	// its target keeps every byte, because nothing outside the project's own
	// registry directory is ever deleted or emptied (#8247).
	deleteFile := false
	if isEffectivelyEmptyToml([]byte(content)) {
		switch doc {
		case migrateDocPersonal:
			deleteFile = true
		default:
			content = setTOMLScalar(strings.TrimRight(content, "\n")+"\n", "", SchemaVersionField, strconv.Itoa(GlobalConfigSchemaVersion))
		}
	}
	// The re-parse-before-write gate validates the rewritten bytes under the
	// same rules a LOAD applies to this file — global semantics for the global
	// config, personal semantics for a per-project one, so a file that loads
	// cannot be refused by a rule its own loader never runs (#8247).
	var afterCfg *Config
	var afterPersonal *ProjectConfig
	switch {
	case deleteFile:
		// The emptied personal document is being deleted, not rewritten — the
		// drift check compares against the absent layer it leaves behind. (The
		// empty content would not parse; the file-level rule rejects it.) That
		// layer carries the same decode seed parseProjectConfig plants — an
		// absent [account_handoff] resolves to the compiled table either way.
		afterPersonal = &ProjectConfig{
			AccountHandoff:  defaultAccountHandoffConfig(),
			HookCredentials: defaultHookCredentialsConfig(),
		}
	case doc == migrateDocPersonal:
		if afterPersonal, err = parseProjectConfig([]byte(content), locked.link); err != nil {
			return nil, fmt.Errorf("internal error: the migrated config would not load (no changes written): %w", err)
		}
	default:
		if afterCfg, err = parseConfigTOML([]byte(content), prettyPath); err != nil {
			return nil, fmt.Errorf("internal error: the migrated config would not load (no changes written): %w", err)
		}
	}
	if doc == migrateDocPersonal {
		if diff := projectRewriteDrift(beforePersonal, afterPersonal, exempt...); diff != "" {
			return nil, fmt.Errorf("internal error: migrating %s would change %s (no changes written)", prettyPath, diff)
		}
	} else if diff := configRewriteDrift(beforeCfg, afterCfg, exempt...); diff != "" {
		return nil, fmt.Errorf("internal error: migrating %s would change %s (no changes written)", prettyPath, diff)
	}

	// Both writes carry the ORIGINAL file's mode rather than a fresh default.
	// An operator who deliberately made config.toml owner-only must not find it
	// world-readable because they took a migration — widening a live file's
	// permissions is not something a spelling rewrite gets to do — and the
	// backup exists to be copied back over it, so a restore must not change
	// them either (#3624 review).
	mode := os.FileMode(0644)
	if existing, statErr := locked.perm(); statErr == nil {
		mode = existing
	}
	// Confirm BEFORE putting the backup on disk, not only inside the guarded
	// write below. A refusal after the backup exists contradicts its own error
	// — which says nothing was written — and burns a backup slot, and
	// availableBackupPath keeps those so the OLDEST copy, the one most likely
	// to hold real settings, survives (#3696 review).
	if err := locked.confirm(); err != nil {
		return nil, err
	}
	if migrateBackupRaceHookForTest != nil {
		migrateBackupRaceHookForTest()
	}
	if deleteFile {
		// The emptied personal file's last act removes the config.toml PATH
		// ITSELF — the same path `af config unset --project` removes for an
		// emptied file, because the only file migrate may delete or empty lives
		// in <AF home>/projects/<id>/ and nowhere else (#8247). A regular file
		// loses its only name; a LINK loses itself while its target —
		// dotfiles/profile.toml, say — keeps every byte, stale [root_agent]
		// included: af no longer reads that file, and emptying it would be
		// rewriting the user's own dotfiles to answer a warning about ours.
		// (The rewrite path is the other way a link survives this: the
		// followed write strips the table IN the target, link preserved.)
		//
		// The backup lands beside the link for the same rule — inside the
		// project registry, never next to a file the link merely pointed at.
		//
		// Both the backup and the delete go through the pinned directory fd, not
		// a path the home link can redirect. os.Remove, AtomicWriteFile and
		// availableBackupPath each resolve the AF-home path afresh at call time,
		// so a symlinked AGENT_FACTORY_HOME repointed in the confirm-to-delete
		// window would send the unlink and the backup into another home — the
		// same lost-update shape the rest of this lock's body pins itself
		// against (#3697, #8247). The link-side helpers land beside the link
		// through linkFD, which is dirFD for a regular file and the separately
		// pinned linkDirFD for a symlink; linkWasSymlink is the acquisition's
		// pinned classification rather than a post-confirm Lstat that can stat
		// a file the link moved to.
		backupPath, berr := locked.availableLinkBackupPath()
		if berr != nil {
			return nil, berr
		}
		if berr := locked.writeLinkSibling(backupPath, raw, mode); berr != nil {
			return nil, fmt.Errorf("failed to write the backup %s (no changes written): %w", prettyHomePath(backupPath), berr)
		}
		if migrateWriteRaceHookForTest != nil {
			migrateWriteRaceHookForTest()
		}
		if err := locked.confirm(); err != nil {
			if rmErr := locked.removeLinkSibling(backupPath); rmErr != nil && !os.IsNotExist(rmErr) {
				log.WarningLog.Printf("migrate: could not remove the backup %s after the file delete was refused: %v", prettyHomePath(backupPath), rmErr)
			}
			return nil, err
		}
		if migrateDeleteRaceHookForTest != nil {
			migrateDeleteRaceHookForTest()
		}
		linkWasSymlink := locked.file != locked.link
		if err := locked.removeLink(); err != nil {
			if rmErr := locked.removeLinkSibling(backupPath); rmErr != nil && !os.IsNotExist(rmErr) {
				log.WarningLog.Printf("migrate: could not remove the backup %s after the file delete failed: %v", prettyHomePath(backupPath), rmErr)
			}
			return nil, fmt.Errorf("failed to remove the emptied personal config %s (no changes written): %w", prettyPath, err)
		}
		if linkWasSymlink && !locked.lockFileExisted {
			// The followed lock created <target>.lock in the user's own
			// directory for a write that never came — this delete touched only
			// the link. Take the lock file back out through the pinned dir so a
			// migrate that writes nothing beside a file leaves nothing beside
			// it (#8247). A lock that pre-existed is somebody else's and stays.
			if rmErr := locked.removeSibling(locked.file + ".lock"); rmErr != nil && !os.IsNotExist(rmErr) {
				log.WarningLog.Printf("migrate: could not remove the lock file %s it created beside a deleted link: %v", prettyHomePath(locked.file+".lock"), rmErr)
			}
		}
		result.Backup = backupPath
		result.DeletedFile = true
		if linkWasSymlink {
			result.RemovedLinkTarget = locked.file
		}
		result.Diff = udiff.Unified(prettyPath, prettyPath, before, "")
		return result, nil
	}
	// The backup belongs beside the file actually being rewritten. When
	// config.toml is a symlink that is the target, not the link's directory:
	// it is the copy a dotfiles `git status` will show, and putting it next to
	// the link would scatter the two halves across two repositories (#3660).
	// That target is the caller's pinned one, and both the availability check
	// and the write below go through the directory the lock holds open —
	// resolving a path again here could check one directory and write into
	// another, over a backup somebody still needs (#3688, #3697).
	backup, err := locked.availableBackupPath()
	if err != nil {
		return nil, err
	}
	// Into the directory the lock covers, by name. AtomicWriteFile would resolve
	// the path afresh, so a home link repointed in the window between the
	// confirm above and this line would put the backup in an unlocked directory
	// — over an existing .bak there — and the cleanup below would then delete
	// that one instead of ours (#3697 review).
	if err := locked.writeSibling(backup, raw, mode); err != nil {
		return nil, fmt.Errorf("failed to write the backup %s (no changes written): %w", prettyHomePath(backup), err)
	}
	if migrateWriteRaceHookForTest != nil {
		migrateWriteRaceHookForTest()
	}
	if err := locked.write([]byte(bom+content), mode); err != nil {
		// Confirming above narrows that window; it cannot close it, and the
		// write can fail for its own reasons besides. The rename is the only
		// step in it that mutates anything, so an error means the config is
		// untouched and this backup copies a file nobody rewrote. Take it back
		// out rather than leave a .bak the error says does not exist.
		if rmErr := locked.removeSibling(backup); rmErr != nil && !os.IsNotExist(rmErr) {
			log.WarningLog.Printf("migrate: could not remove the backup %s after the migration write failed: %v", prettyHomePath(backup), rmErr)
		}
		return nil, err
	}
	result.Backup = backup
	// go-udiff is x/tools' diff implementation, already in this module's graph.
	// The reader is being shown a rewrite of their own file, so the rendering
	// should be the ordinary unified diff they already know how to read — and one
	// this repo does not have to own a differ to produce.
	result.Diff = udiff.Unified(prettyPath, prettyPath, before, content)
	if doc == migrateDocGlobal {
		result.Cautions = downgradeCautions(result.Migrated, beforeCfg, prettyHomePath(backup))
	}
	return result, nil
}

// downgradePosture is what a pre-#3354 af — one that reads no grouped spelling
// at all — sees for the three keys that decide whether af's control plane is
// reachable and whether reaching it needs a token.
type downgradePosture struct {
	listen               string
	requireToken         bool
	requireLoopbackToken bool
}

// reachable reports whether this posture serves the control plane. An empty
// listen address is the documented way to turn the web server off.
func (p downgradePosture) reachable() bool { return p.listen != "" }

// authenticated reports whether reaching that control plane actually costs a
// token. It mirrors daemon.webListenerPolicy rather than restating
// require_token: that key gates NON-loopback peers, and a loopback bind exempts
// its peers — which are then the only reachable ones — unless
// require_loopback_token withdraws the exemption.
//
// Without this, `require_token = true` on the default loopback listener looks
// like authentication when nothing is authenticated, and migrating it would
// warn about losing a protection that was never in effect (#3624 review).
func (p downgradePosture) authenticated() bool {
	if !p.reachable() || !p.requireToken {
		return false
	}
	return !IsLoopbackListenAddr(p.listen) || p.requireLoopbackToken
}

// downgradeCautions reports what THIS migration costs a reader who later runs an
// af predating the grouped spellings (#3354, 2026-08-14).
//
// It compares postures rather than testing keys one at a time, because two
// rounds of review found cases a per-key rule missed — an already-grouped
// require_token that made the advised restore useless, and a deliberately empty
// listen_addr whose loss turns the web server ON. Both fall out of the same
// question: what did an older binary see before this run, and what does it see
// after? A key this run migrated was FLAT, so that binary read the configured
// value then and reads the built-in default now. A key it did not migrate was
// already grouped or absent, so the default applied in both worlds and nothing
// changed for that binary.
//
// The values come from the PARSED config, never from MigratedKey.Value: that
// field is presentation, and a security decision must not match TOML source text.
func downgradeCautions(migrated []MigratedKey, cfg *Config, backup string) []string {
	moved := make(map[string]bool, len(migrated))
	for _, key := range migrated {
		moved[key.To] = true
	}

	defaults := DefaultConfig()
	// After the migration every one of these is grouped, so an older binary reads
	// the built-in defaults for all of them.
	after := downgradePosture{
		listen:               defaults.ListenAddr,
		requireToken:         defaults.RequireToken,
		requireLoopbackToken: defaults.RequireLoopbackToken,
	}
	before := after
	if moved["network.listen_addr"] {
		before.listen = cfg.ListenAddr
	}
	if moved["network.require_token"] {
		before.requireToken = cfg.RequireToken
	}
	if moved["network.require_loopback_token"] {
		before.requireLoopbackToken = cfg.RequireLoopbackToken
	}

	switch {
	case !before.reachable() && after.reachable():
		// The operator turned the web server OFF, in the one spelling an older
		// binary can read. Migrating hides that from it, and its default is a
		// LIVE listener — so the downgrade does not weaken the control plane, it
		// creates one where there was none.
		return []string{fmt.Sprintf(
			"network.listen_addr is empty — the web server is off — and moving it to the grouped spelling hides that from "+
				"an af older than 2026-08-14 (#3354) · such a binary would fall back to the default %s listener and serve "+
				"the control plane to every local user with no token · restore %s before downgrading past that release",
			after.listen, backup)}

	case before.authenticated() && !after.authenticated():
		// Reaching the control plane cost a token before and does not after.
		// network.require_loopback_token is only named when it travelled too: on
		// its own it is inert, since it tightens a token that require_token must
		// first turn on.
		lost := []string{"network.require_token"}
		if before.requireLoopbackToken {
			lost = append(lost, "network.require_loopback_token")
		}
		return []string{fmt.Sprintf(
			"%s moved to the grouped spelling, which af only began reading on 2026-08-14 (#3354) · an older af reads "+
				"neither spelling, falls back to false, and keeps serving the control plane on the default %s listener "+
				"with no token — restore %s before downgrading past that release",
			strings.Join(lost, " and "), after.listen, backup)}
	}
	return nil
}

// unmigratedKey builds the report for a deprecation with no in-file migration,
// or reports false when the file does not carry it. The presence test comes off
// the table entry, so it is by construction the same test the warning uses —
// migrate cannot stay silent about a key the loader just warned on.
func unmigratedKey(deprecation configDeprecation, shape map[string]any) (UnmigratedKey, bool) {
	if deprecation.present == nil {
		return UnmigratedKey{}, false
	}
	detail, ok := deprecation.present(shape)
	if !ok {
		return UnmigratedKey{}, false
	}
	return UnmigratedKey{Key: deprecation.key, Step: deprecation.migrationRemedy(), Detail: detail}, true
}

// ambiguousSpellingError refuses a run whose file writes one setting twice with
// two different values. Choosing between them is the reader's call — af has a
// documented winner at LOAD time (the grouped value), but silently making that
// tie-break permanent is exactly the sort of thing a migration must not do to a
// file it also backs up and rewrites.
func ambiguousSpellingError(prettyPath string, alias configKeyAlias, cfg *Config) error {
	effective, _ := CurrentValue(cfg, alias.canonical)
	return fmt.Errorf("refusing to migrate %s: %q and %q are both set, to different values — "+
		"af currently uses the grouped value (%s), and no migration should make that tie-break permanent for you; "+
		"delete whichever line is wrong, then run `af config migrate` again. Nothing was rewritten",
		prettyPath, alias.legacy, alias.canonical, EchoValue(effective))
}

// unremovableKeyError reports a key the decoder found but the surgical edit
// could not locate. Both callers use it: an unusual spelling must never be
// reported as migrated, and must never be silently skipped either.
func unremovableKeyError(key, prettyPath string) error {
	return fmt.Errorf("internal error: %q is present in %s but could not be removed from the root block, "+
		"so nothing was rewritten; move it under its current spelling by hand, or open an issue with the file's shape", key, prettyPath)
}

// EchoValue renders a just-set or just-migrated value for a `<key> = <value>`
// echo. An empty string renders as `""` rather than as nothing: `set
// listen_addr =  in …` is ambiguous (did it clear the value, or did the echo
// break?), and the manifest already renders an unset value as `""`, so the
// surfaces agree. The config agent is told to mirror the `set` echo, which is
// another reason it must be unambiguous.
func EchoValue(v string) string {
	if v == "" {
		return `""`
	}
	return v
}

// encodeAliasValue renders an alias's current value in TOML, for the values
// tomlRootScalarRawValue declines to relocate as raw bytes.
func encodeAliasValue(cfg *Config, alias configKeyAlias) (string, error) {
	spec, ok := settableKeySpecs[alias.canonical]
	if !ok {
		return "", fmt.Errorf("config alias %q has no settable encoding", alias.canonical)
	}
	value, ok := CurrentValue(cfg, alias.canonical)
	if !ok {
		return "", fmt.Errorf("config alias %q has no runtime field", alias.canonical)
	}
	_, encoded, err := canonicalizeScalar(spec.kind, value)
	if err != nil {
		return "", fmt.Errorf("encode config alias %q: %w", alias.canonical, err)
	}
	return encoded, nil
}
