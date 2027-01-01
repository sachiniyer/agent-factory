package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sachiniyer/agent-factory/log"
)

// RemovedAutoYesMessage is shared by both compatibility warnings and new-input
// rejection for the removed auto_yes feature. Keeping one message prevents
// config, CLI, and HTTP callers from receiving different migration advice.
const RemovedAutoYesMessage = "auto_yes was removed (including --autoyes and --auto-yes); configure approval behavior directly in the agent command via program_overrides (for example, program_overrides.codex = \"codex --ask-for-approval never\")"

// RemovedAutoYesError returns the actionable migration error for a new write,
// removed CLI flag, or removed request field. Existing config files are a
// compatibility input: loaders ignore their stale key with a warning so an
// upgrade cannot prevent af or its daemon from starting.
func RemovedAutoYesError() error {
	return errors.New(RemovedAutoYesMessage)
}

func warnRemovedAutoYes(shape map[string]any, source string) {
	if removedAutoYesInShape(shape) {
		warnRemovedAutoYesAt(source)
	}
}

// warnRemovedAutoYesValue is warnRemovedAutoYes for the loaders that find the
// removed key themselves (in-repo, personal project) because they also have to
// strip it from their presence shape. They pass the decoded value so the same
// #2574 rule decides, rather than each re-deriving "is this worth saying".
func warnRemovedAutoYesValue(value any, source string) {
	if removedAutoYesWarrantsNotice(value) {
		warnRemovedAutoYesAt(source)
	}
}

// removedAutoYesWarrantsNotice reports whether a decoded auto_yes value earns
// the migration notice.
//
// `false` does not (#2574). The warning's job is to tell a user that behavior
// they asked for silently stopped happening: `auto_yes = true` genuinely
// changed meaning on upgrade, but `auto_yes = false` asked for nothing — the
// post-removal default IS "don't auto-approve", so that user already has
// exactly the behavior they configured. Pointing them at
// `program_overrides.codex = "codex --ask-for-approval never"` is advice to
// enable the thing they explicitly turned off. This is the difference between
// "your setting was dropped" and "your setting was redundant", and only the
// first is worth a notice on every af invocation forever.
//
// Anything that is not a boolean still warns: the value is malformed for a key
// that no longer exists, and silence there would hide a typo.
func removedAutoYesWarrantsNotice(value any) bool {
	enabled, isBool := value.(bool)
	return !isBool || enabled
}

// removedAutoYesWarned memoizes which sources have already received the
// auto_yes-removal heads-up. A genuinely removed key deserves ONE migration
// notice per source, not one per config load: the daemon loads config ~10x per
// session-create, which turned this single notice into 1046 lines over two days
// — the largest single source of WARNING noise in agent-factory.log (#2496).
//
// The key is the full source string, which already embeds the config kind and
// its path, so two distinct offending files each still get their own notice
// while a re-read of the same file stays silent. It is process-scoped: for the
// long-lived daemon that is "once per daemon lifetime"; a short-lived CLI
// invocation warns once and exits. sync.Map keeps the check-and-set atomic for
// the concurrent loads a session-create issues.
var removedAutoYesWarned sync.Map

func warnRemovedAutoYesAt(source string) {
	if _, seen := removedAutoYesWarned.LoadOrStore(source, struct{}{}); seen {
		return
	}
	log.WarningLog.Printf("%s: %s; the stale setting is ignored during upgrade", source, RemovedAutoYesMessage)
}

// resetRemovedAutoYesWarnings clears the once-per-source memo. Tests that assert
// the warning fires reset it first, so a source string already seen by an
// earlier test in the same process does not suppress the notice under test; it
// is wired into captureLog so every warning-observing test starts fresh.
func resetRemovedAutoYesWarnings() {
	removedAutoYesWarned.Clear()
}

// removedAutoYesInShape reports whether a decoded config carries an auto_yes
// worth warning about — at the top level or under any root_agents profile. It
// tests the VALUE, not mere presence: see removedAutoYesWarrantsNotice.
func removedAutoYesInShape(shape map[string]any) bool {
	if shape == nil {
		return false
	}
	if value, present := shape["auto_yes"]; present && removedAutoYesWarrantsNotice(value) {
		return true
	}
	rootAgents, ok := shape["root_agents"].(map[string]any)
	if !ok {
		return false
	}
	for _, rawProfile := range rootAgents {
		profile, ok := rawProfile.(map[string]any)
		if !ok {
			continue
		}
		if value, present := profile["auto_yes"]; present && removedAutoYesWarrantsNotice(value) {
			return true
		}
	}
	return false
}

func removedAutoYesKeyPath(key []string) bool {
	if len(key) == 1 {
		return key[0] == "auto_yes"
	}
	return len(key) >= 3 && key[0] == "root_agents" && key[len(key)-1] == "auto_yes"
}

// RemovedBacklogMessage is shared by the compatibility warning and new-input
// rejection for the removed Backlog feature's [backlog] table (#6662). One
// message keeps config, CLI, and HTTP callers on the same migration advice.
const RemovedBacklogMessage = "the Backlog feature was removed (#6662); the [backlog] table is ignored — existing backlog.json, budget.json and plan/ files are left in place, and session records written by item sessions still load"

// RemovedBacklogError returns the actionable removal error for a new write of
// a backlog.* key. Existing config files are a compatibility input: loaders
// ignore their stale table with at most a one-time warning so an upgrade
// cannot prevent af or its daemon from starting.
func RemovedBacklogError() error {
	return errors.New(RemovedBacklogMessage)
}

// removedBacklogKey reports whether key (a canonical config path like
// "backlog", "backlog.plan_usage" or "backlog.prices.claude-x.input") belongs
// to the removed [backlog] table.
func removedBacklogKey(key string) bool {
	return key == "backlog" || strings.HasPrefix(key, "backlog.")
}

// removedBacklogTableWarrantsNotice reports whether a decoded [backlog] table
// held settings that changed behavior — plan_usage on, or a prices override.
// A table holding only plan_usage=false asked for nothing: the post-removal
// default is the same nothing, so it earns no notice (the #2574 rule).
func removedBacklogTableWarrantsNotice(table map[string]any) bool {
	if enabled, isBool := table["plan_usage"].(bool); isBool && enabled {
		return true
	}
	for key := range table {
		if key != "plan_usage" {
			return true
		}
	}
	return false
}

// removedBacklogInShape reports whether a decoded config carries a [backlog]
// table worth the notice.
func removedBacklogInShape(shape map[string]any) bool {
	table, ok := shape["backlog"].(map[string]any)
	return ok && removedBacklogTableWarrantsNotice(table)
}

// removedBacklogWarned memoizes the once-per-source notice, mirroring
// removedAutoYesWarned: the daemon loads config ~10x per session-create, and a
// removed key deserves one migration notice per daemon lifetime, not one per
// load (#2496).
var removedBacklogWarned sync.Map

// warnRemovedBacklog emits the one-time notice when a global config source's
// shape carries a [backlog] table that did something.
func warnRemovedBacklog(shape map[string]any, source string) {
	if removedBacklogInShape(shape) {
		warnRemovedBacklogAt(source)
	}
}

// warnRemovedBacklogValue is warnRemovedBacklog for the loaders that strip the
// table from their presence shape themselves (in-repo, personal project).
func warnRemovedBacklogValue(value any, source string) {
	if table, ok := value.(map[string]any); ok && removedBacklogTableWarrantsNotice(table) {
		warnRemovedBacklogAt(source)
	}
}

func warnRemovedBacklogAt(source string) {
	if _, seen := removedBacklogWarned.LoadOrStore(source, struct{}{}); seen {
		return
	}
	log.WarningLog.Printf("%s: %s; the stale setting is ignored during upgrade", source, RemovedBacklogMessage)
}

// resetRemovedBacklogWarnings clears the once-per-source memo for tests, the
// same role resetRemovedAutoYesWarnings plays for auto_yes.
func resetRemovedBacklogWarnings() {
	removedBacklogWarned.Clear()
}

// RemovedRootAgentMessage is the human sentence every root-agent refusal and
// warning shares (#8247): the feature is gone, its config keys are inert, and
// `af config migrate` deletes them. Keeping the wording in one constant keeps
// `af config set`'s refusal and the load warning consistent.
const RemovedRootAgentMessage = "the root agent was removed (#8247); the root_agents and [root_agent] config keys are inert — run `af config migrate` to drop them"

// RemovedRootAgentError is the `af config set`/`unset` refusal for both keys.
// SettableConfigKeyError would have reported them as unknown; this names why.
func RemovedRootAgentError() error {
	return errors.New(RemovedRootAgentMessage)
}

// removedRootAgentWarned memoizes the once-per-source warning. A personal
// project layer is loaded per project on daemon start, so each project's file
// is its own source and warns on its own load.
var removedRootAgentWarned sync.Map

// LegacyRootAgentsKey is the removed path-keyed root-agent map's config key.
const LegacyRootAgentsKey = "root_agents"

// removedRootAgentKey reports whether a canonical config key belongs to the
// removed root agent — the whole root_agents map or anything under
// [root_agent]. Dotted spellings (root_agent.enabled) name the same removal.
func removedRootAgentKey(key string) bool {
	switch {
	case key == LegacyRootAgentsKey || strings.HasPrefix(key, LegacyRootAgentsKey+"."):
		return true
	case key == "root_agent" || strings.HasPrefix(key, "root_agent."):
		return true
	}
	return false
}

// warnRemovedRootAgent fires the once-per-source upgrade warning when a decoded
// global config still declares either root-agent key, in any spelling the
// source shape records.
func warnRemovedRootAgent(shape map[string]any, source string) {
	if shapeHoldsRemovedRootAgent(shape) {
		warnRemovedRootAgentAt(source)
	}
}

// shapeHoldsRemovedRootAgent reports whether a decoded source shape still
// declares a removed root-agent key. A [root_agent] table counts on presence
// alone — the file asked for the feature even with defaults — while
// [root_agents] needs a real entry, matching how the legacy feature defined
// "configured".
func shapeHoldsRemovedRootAgent(shape map[string]any) bool {
	if table, ok := shape["root_agent"].(map[string]any); ok && table != nil {
		return true
	}
	if entries, ok := shape[LegacyRootAgentsKey].(map[string]any); ok && len(entries) > 0 {
		return true
	}
	return false
}

// RemovedRootAgentKeyFiles lists every config file on this machine that still
// holds a removed root-agent key — the global config.toml and config.json, and
// each reachable personal project config. The keys are inert: the loader
// ignores them and warns once into the agent-factory log, so a user who never
// edits config never learns af config migrate exists. af doctor and
// af config validate call this to name the files and the remedy where someone
// actually looks. A file that cannot be read or parsed is skipped — the
// loader's own diagnostics own that failure, and a guess here would name a
// file that may not hold the keys at all.
func RemovedRootAgentKeyFiles() ([]string, error) {
	var files []string
	if dir, err := GetConfigDir(); err == nil {
		tomlPath := filepath.Join(dir, TomlConfigFileName)
		files = appendRemovedRootAgentKeyFile(files, tomlPath, FormatTOML)
		// config.json is authoritative only while config.toml is absent: af
		// never reads it otherwise, and af config migrate never rewrites it —
		// so its keys are inert in a way the prescribed remedy cannot end, and
		// naming the file would send the warning round in a circle (#8247).
		if _, err := os.Lstat(tomlPath); errors.Is(err, os.ErrNotExist) {
			files = appendRemovedRootAgentKeyFile(files, filepath.Join(dir, ConfigFileName), FormatJSON)
		}
	}
	registryDir, err := ProjectRegistryDir()
	if err != nil {
		return files, fmt.Errorf("could not sweep the project registry for stale root-agent keys: %w", err)
	}
	entries, err := os.ReadDir(registryDir)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		return files, nil
	default:
		return files, fmt.Errorf("could not sweep the project registry for stale root-agent keys: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		files = appendRemovedRootAgentKeyFile(files, filepath.Join(registryDir, entry.Name(), TomlConfigFileName), FormatTOML)
	}
	return files, nil
}

func appendRemovedRootAgentKeyFile(files []string, path string, format ConfigFormat) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return files
	}
	metadata, err := metadataForSource(data, path, format)
	if err != nil || !shapeHoldsRemovedRootAgent(metadata.shape) {
		return files
	}
	return append(files, path)
}

// warnRemovedRootAgentValue is warnRemovedRootAgent for the personal project
// loader, which strips [root_agent] from its own presence shape.
func warnRemovedRootAgentValue(value any, source string) {
	if _, ok := value.(map[string]any); ok {
		warnRemovedRootAgentAt(source)
	}
}

func warnRemovedRootAgentAt(source string) {
	if _, seen := removedRootAgentWarned.LoadOrStore(source, struct{}{}); seen {
		return
	}
	log.WarningLog.Printf("%s: %s; the stale setting is ignored during upgrade", source, RemovedRootAgentMessage)
}

// resetRemovedRootAgentWarnings clears the once-per-source memo for tests.
func resetRemovedRootAgentWarnings() {
	removedRootAgentWarned.Clear()
}

// RemovedPreviewListenAddrMessage is the `af config set`/`unset` refusal and
// the load warning for network.preview_listen_addr (#8972), in either spelling.
// It bound a second listener for VS Code tabs, which now use a port of
// network.tab_origin_ports. A file that still sets it keeps loading.
const RemovedPreviewListenAddrMessage = "network.preview_listen_addr was removed (#8972): VS Code tabs use a port of network.tab_origin_ports; the key is ignored — run `af config migrate` to drop it"

func removedPreviewListenAddrKey(key string) bool {
	return key == "network.preview_listen_addr" || key == "preview_listen_addr"
}

// shapeHoldsRemovedPreviewListenAddr reports whether a decoded source shape
// sets the key flat or under [network].
func shapeHoldsRemovedPreviewListenAddr(shape map[string]any) bool {
	network, _ := shape["network"].(map[string]any)
	_, grouped := network["preview_listen_addr"]
	_, flat := shape["preview_listen_addr"]
	return grouped || flat
}

var removedPreviewListenAddrWarned sync.Map

func warnRemovedPreviewListenAddr(shape map[string]any, source string) {
	if !shapeHoldsRemovedPreviewListenAddr(shape) {
		return
	}
	if _, seen := removedPreviewListenAddrWarned.LoadOrStore(source, struct{}{}); seen {
		return
	}
	log.WarningLog.Printf("%s: %s", source, RemovedPreviewListenAddrMessage)
}

// removedKeyError returns the migration error for a canonical config key a
// removed feature owned — auto_yes, anything under [backlog], either
// root-agent key (#8247), or network.preview_listen_addr (#8972) — or nil when
// the key is live. The set/unset paths
// call it once instead of enumerating tombstones.
func removedKeyError(key string) error {
	if key == "auto_yes" {
		return RemovedAutoYesError()
	}
	if removedBacklogKey(key) {
		return RemovedBacklogError()
	}
	if removedRootAgentKey(key) {
		return RemovedRootAgentError()
	}
	if removedPreviewListenAddrKey(key) {
		return errors.New(RemovedPreviewListenAddrMessage)
	}
	return nil
}

// removedBacklogKeyPath reports whether a TOML strict-decode key path (e.g.
// ["backlog"], ["backlog" "plan_usage"], ["backlog" "prices" "m" "input"])
// is inside the removed table, so the generic unknown-key warning skips it —
// the specific notice above already named it.
func removedBacklogKeyPath(key []string) bool {
	return len(key) > 0 && key[0] == "backlog"
}

// removedPreviewListenAddrKeyPath is removedBacklogKeyPath for the removed
// network.preview_listen_addr, flat or grouped.
func removedPreviewListenAddrKeyPath(key []string) bool {
	return removedPreviewListenAddrKey(strings.Join(key, "."))
}
