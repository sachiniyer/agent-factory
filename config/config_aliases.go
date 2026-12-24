package config

import (
	"fmt"
	"reflect"
	"sync"

	"github.com/pelletier/go-toml/v2"

	"github.com/sachiniyer/agent-factory/log"
)

// configKeyAlias describes one additive TOML spelling for a legacy flat global
// setting. Config deliberately keeps the flat field as its runtime and JSON
// representation: old JSON remains readable forever, and a rolled-back binary
// can still read the old TOML spelling. The canonical dotted name is a TOML-only
// presentation/write surface layered over that same field.
type configKeyAlias struct {
	canonical string
	legacy    string
	section   string
	leaf      string
	// former names earlier grouped leaves of the same setting in the same
	// section, still read and written wherever a file already uses them: a
	// setting renamed after its grouped spelling shipped must not change any
	// existing setup (#8816). Setting a former leaf beside leaf is refused by
	// groupedAliasConflict, since there would be two values for one setting.
	former []string
}

var configKeyAliases = []configKeyAlias{
	{canonical: "ssh.host_key_verification", legacy: "ssh_host_key_verification", section: "ssh", leaf: "host_key_verification"},
	{canonical: "docker.mount_agent_credentials", legacy: "docker_mount_agent_credentials", section: "docker", leaf: "mount_agent_credentials"},
	{canonical: "sandbox.ssh", legacy: "sandbox_ssh", section: "sandbox", leaf: "ssh"},
	{canonical: "sandbox.binary", legacy: "sandbox_binary", section: "sandbox", leaf: "binary"},
	{canonical: "sandbox.push_credentials", legacy: "sandbox_push_credentials", section: "sandbox", leaf: "push_credentials"},
	{canonical: "network.listen_addr", legacy: "listen_addr", section: "network", leaf: "listen_addr"},
	{canonical: "network.preview_listen_addr", legacy: "preview_listen_addr", section: "network", leaf: "preview_listen_addr"},
	// The pool serves web tabs as well as editors since #8816, so its name says
	// tab; network.editor_origin_ports is its earlier grouped name.
	{canonical: "network.tab_origin_ports", legacy: "editor_origin_ports", section: "network", leaf: "tab_origin_ports", former: []string{"editor_origin_ports"}},
	{canonical: "network.require_token", legacy: "require_token", section: "network", leaf: "require_token"},
	{canonical: "network.require_loopback_token", legacy: "require_loopback_token", section: "network", leaf: "require_loopback_token"},
	{canonical: "network.allow_unauthenticated_network", legacy: "allow_unauthenticated_network", section: "network", leaf: "allow_unauthenticated_network"},
	{canonical: "network.cors_allowed_origins", legacy: "cors_allowed_origins", section: "network", leaf: "cors_allowed_origins"},
	{canonical: "network.allowed_hosts", legacy: "allowed_hosts", section: "network", leaf: "allowed_hosts"},
}

// globalSettingsTables is decoded in addition to Config on the TOML path. It
// validates only the new grouped leaves while Config continues to own all
// runtime values and the frozen JSON schema.
type globalSettingsTables struct {
	SSH struct {
		HostKeyVerification string `toml:"host_key_verification"`
	} `toml:"ssh"`
	Docker struct {
		MountAgentCredentials bool `toml:"mount_agent_credentials"`
	} `toml:"docker"`
	Sandbox struct {
		SSH             string `toml:"ssh"`
		Binary          string `toml:"binary"`
		PushCredentials bool   `toml:"push_credentials"`
	} `toml:"sandbox"`
	Network struct {
		ListenAddr                  string   `toml:"listen_addr"`
		PreviewListenAddr           string   `toml:"preview_listen_addr"`
		TabOriginPorts              string   `toml:"tab_origin_ports"`
		EditorOriginPorts           string   `toml:"editor_origin_ports"`
		RequireToken                bool     `toml:"require_token"`
		RequireLoopbackToken        bool     `toml:"require_loopback_token"`
		AllowUnauthenticatedNetwork bool     `toml:"allow_unauthenticated_network"`
		CORSAllowedOrigins          []string `toml:"cors_allowed_origins"`
		AllowedHosts                []string `toml:"allowed_hosts"`
	} `toml:"network"`
}

func canonicalConfigKey(key string) string {
	for _, alias := range configKeyAliases {
		if key == alias.legacy {
			return alias.canonical
		}
		for _, former := range alias.former {
			if key == alias.section+"."+former {
				return alias.canonical
			}
		}
	}
	return key
}

// CanonicalConfigKey maps a permanent flat CLI/storage alias to the dotted
// name shown by the manifest and list surfaces. Unknown keys pass through.
func CanonicalConfigKey(key string) string {
	return canonicalConfigKey(key)
}

// LegacyConfigKey maps either spelling of a migrated setting to the permanent
// flat spelling understood by older daemons and JSON readers. Unknown keys pass
// through unchanged.
func LegacyConfigKey(key string) string {
	canonical := canonicalConfigKey(key)
	if alias, ok := configAliasForCanonical(canonical); ok {
		return alias.legacy
	}
	return key
}

func configAliasForCanonical(key string) (configKeyAlias, bool) {
	for _, alias := range configKeyAliases {
		if key == alias.canonical {
			return alias, true
		}
	}
	return configKeyAlias{}, false
}

func aliasGroupedValue(shape map[string]any, alias configKeyAlias) (any, bool) {
	_, value, present := aliasGroupedLeaf(shape, alias)
	return value, present
}

// aliasGroupedLeaf reports which grouped leaf of alias shape spells, and its
// value: the current leaf first, else a former one. A file that names both is
// refused at load (groupedAliasConflict), so the order only matters to callers
// that run before that check.
func aliasGroupedLeaf(shape map[string]any, alias configKeyAlias) (string, any, bool) {
	table, ok := shape[alias.section].(map[string]any)
	if !ok {
		return "", nil, false
	}
	if value, present := table[alias.leaf]; present {
		return alias.leaf, value, true
	}
	for _, former := range alias.former {
		if value, present := table[former]; present {
			return former, value, true
		}
	}
	return "", nil, false
}

// aliasWriteLeaf is the grouped leaf a write of alias should land on in a file
// whose shape is given: the former leaf when the file already spells the
// setting that way, so `af config set` under either name keeps the file's own
// spelling (and a rolled-back binary keeps reading it), else the current leaf.
func aliasWriteLeaf(shape map[string]any, alias configKeyAlias) string {
	if leaf, _, present := aliasGroupedLeaf(shape, alias); present {
		return leaf
	}
	return alias.leaf
}

// groupedAliasConflict refuses a file that sets one setting under both its
// current and a former grouped name. Neither can quietly win: the operator
// wrote two values, and the one they edit last might not be the one af reads.
func groupedAliasConflict(shape map[string]any, prettyPath string) error {
	for _, alias := range configKeyAliases {
		table, ok := shape[alias.section].(map[string]any)
		if !ok {
			continue
		}
		if _, present := table[alias.leaf]; !present {
			continue
		}
		for _, former := range alias.former {
			if _, present := table[former]; present {
				return fmt.Errorf("config file %s sets both %s.%s and %s.%s, which are two names for one setting; remove %s.%s and keep %s",
					prettyPath, alias.section, alias.leaf, alias.section, former, alias.section, former, alias.canonical)
			}
		}
	}
	return nil
}

// applyGroupedConfigAliases copies explicitly present grouped TOML leaves onto
// the legacy runtime fields. Presence comes from the shapeless decode, never a
// Go zero value, so false, empty strings, and (for later list aliases) empty
// lists remain authoritative.
func applyGroupedConfigAliases(cfg *Config, tables *globalSettingsTables, shape map[string]any) {
	if cfg == nil || tables == nil {
		return
	}
	for _, alias := range configKeyAliases {
		leaf, _, present := aliasGroupedLeaf(shape, alias)
		if !present {
			continue
		}
		table, ok := taggedFieldByKey(reflect.ValueOf(tables), alias.section)
		if !ok {
			continue
		}
		grouped, ok := taggedFieldByKey(table, leaf)
		if !ok {
			continue
		}
		target, ok := taggedFieldByKey(reflect.ValueOf(cfg), alias.legacy)
		if ok && target.CanSet() && grouped.Type().AssignableTo(target.Type()) {
			target.Set(grouped)
		}
	}
}

func decodeGlobalSettingsTables(data []byte) (*globalSettingsTables, error) {
	var tables globalSettingsTables
	if err := toml.Unmarshal(data, &tables); err != nil {
		return nil, err
	}
	return &tables, nil
}

// marshalGlobalConfigTOML writes canonical grouped leaves while optionally
// retaining only the flat aliases present in legacyShape. Whole-document writes
// are limited to existing authoritative paths (first-run materialization,
// JSON conversion, and SaveConfig); ordinary edits remain surgical.
func marshalGlobalConfigTOML(cfg *Config, legacyShape map[string]any) ([]byte, error) {
	data, err := marshalConfigTOML(cfg)
	if err != nil {
		return nil, err
	}
	content := string(data)
	marshaled, _ := metadataForSource(data, "generated config", FormatTOML)
	for _, alias := range configKeyAliases {
		spec, ok := settableKeySpecs[alias.canonical]
		if !ok {
			return nil, fmt.Errorf("config alias %q has no settable encoding", alias.canonical)
		}
		value, ok := CurrentValue(cfg, alias.canonical)
		if !ok {
			return nil, fmt.Errorf("config alias %q has no runtime field", alias.canonical)
		}
		_, encoded, err := canonicalizeScalar(spec.kind, value)
		if err != nil {
			return nil, fmt.Errorf("encode config alias %q: %w", alias.canonical, err)
		}
		_, marshaledFlat := marshaled.shape[alias.legacy]
		_, sourceFlat := legacyShape[alias.legacy]
		_, sourceGrouped := aliasGroupedValue(legacyShape, alias)
		leaf := aliasWriteLeaf(legacyShape, alias)
		// Deliberately UNGUARDED, unlike the identical-looking calls in
		// configset.go and migrate.go, which first test tomlRootDottedTable
		// because a [section] header cannot re-open a table a root dotted key
		// already opened. That hazard cannot reach here: `content` is
		// marshalConfigTOML's canonical output, never the user's file, and the
		// Config struct spells these fields flat (`toml:"listen_addr"`), so the
		// document this edits contains no `network.x = ...` root dotted key for
		// a header to collide with. Verified by probe on 2026-09-10 (#4159):
		// marshalConfigTOML emits zero root-dotted alias-section keys.
		//
		// If a grouped/dotted spelling is ever added to the struct tags, or if
		// this loop is repointed at file bytes, add the tomlRootDottedTable
		// guard the other two call sites use.
		if marshaledFlat || sourceFlat || sourceGrouped {
			content = setTOMLScalar(content, alias.section, leaf, encoded)
		}
		if _, preserve := legacyShape[alias.legacy]; preserve {
			content = setTOMLScalar(content, "", alias.legacy, encoded)
		} else {
			content, _ = deleteTOMLScalar(content, "", alias.legacy)
		}
	}
	return []byte(content), nil
}

var configAliasWarnings sync.Map

// warnLegacyConfigAliases names the deprecated flat spellings present in shape.
// Every remedy clause comes from the shared deprecation table (deprecations.go),
// so the warning can never point at a command that would not do what it says
// (#3624).
func warnLegacyConfigAliases(shape map[string]any, prettyPath string, format ConfigFormat) {
	for _, deprecation := range configDeprecations() {
		alias := deprecation.alias
		if alias == nil {
			// A key with no in-file spelling move carries a manual step instead;
			// its own warning machinery names it.
			continue
		}
		if _, present := shape[alias.legacy]; !present {
			continue
		}
		memoKey := prettyPath + "\x00" + format.String() + "\x00" + alias.legacy
		if _, seen := configAliasWarnings.LoadOrStore(memoKey, struct{}{}); seen {
			continue
		}
		if format == FormatJSON {
			// The flat key is the PERMANENT JSON spelling, not a deprecated one,
			// so the remedy here is the format conversion rather than a rewrite.
			// `af config migrate` performs that conversion on its way in, which
			// is why it is still the verb to name.
			log.WarningLog.Printf("config %s: JSON config key %q remains supported; %q is TOML-only; retain the flat JSON spelling until the file is converted to %s; run `af config migrate` to convert it now", prettyPath, alias.legacy, alias.canonical, TomlConfigFileName)
			continue
		}
		_, grouped := aliasGroupedValue(shape, *alias)
		if grouped {
			log.WarningLog.Printf("config %s: deprecated config key %q; use %q; both are present, so the grouped value won; %s", prettyPath, alias.legacy, alias.canonical, deprecation.tomlRemedy(true))
			continue
		}
		log.WarningLog.Printf("config %s: deprecated config key %q; use %q; the flat alias remains supported; %s", prettyPath, alias.legacy, alias.canonical, deprecation.tomlRemedy(false))
	}
}

func resetConfigAliasWarnings() {
	configAliasWarnings.Clear()
}

func configAliasSection(section string) bool {
	for _, alias := range configKeyAliases {
		if alias.section == section {
			return true
		}
	}
	return false
}

func configAliasLeaf(section, leaf string) bool {
	for _, alias := range configKeyAliases {
		if alias.section != section {
			continue
		}
		if alias.leaf == leaf {
			return true
		}
		for _, former := range alias.former {
			if former == leaf {
				return true
			}
		}
	}
	return false
}

func globalOnlyGroupedAliasInShape(shape map[string]any) (string, bool) {
	for _, alias := range configKeyAliases {
		if _, present := aliasGroupedValue(shape, alias); present {
			return alias.canonical, true
		}
	}
	return "", false
}

// marshalConfigTOML encodes the canonical config before grouped aliases are applied.
func marshalConfigTOML(cfg *Config) ([]byte, error) { return toml.Marshal(cfg) }
