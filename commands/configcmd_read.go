package commands

import (
	"fmt"
	"io"
	"reflect"
	"strings"
	"text/tabwriter"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"

	"github.com/spf13/cobra"
)

// The read verbs of the `af config` group: `get`/`list` print the effective
// config for the current repository, including its checked-in and personal
// per-project layers; outside a git repository they fall back to global
// defaults.

var (
	configGetExplainFlag  bool
	configGetRepoFlag     string
	configGetProjectFlag  string
	configListExplainFlag bool
	configListRepoFlag    string
	configListProjectFlag string
)

// configEntry is one config key and its effective value. Value is
// heterogeneous — scalars for simple keys, maps for structural values.
type configEntry struct {
	Key   string `json:"key"`
	Value any    `json:"value"`

	// configured is presentation-only provenance. JSON callers keep receiving
	// the effective typed value above; human `config list` uses this bit to tell
	// a missing value (the compiled default applies) from an explicitly
	// configured empty value.
	configured bool

	// note is presentation-only and stays out of the JSON payload: an inline
	// qualifier appended to the rendered value, currently the "stored but not
	// applied" marker for a personal-project branch_prefix (#4539).
	note string
}

// globalConfigReadOrder preserves the historical `af config list` order. It is
// presentation metadata only: values come from ResolveGlobalConfig, never from
// a parallel key-to-field switch. The reflective coverage test makes adding a
// Config field without placing it here a loud failure.
var globalConfigReadOrder = []string{
	"default_program",
	"program_overrides",
	"default_accounts",
	"session_env_passthrough",
	"remote_env",
	"sandbox_agent_config",
	"auto_update",
	"network.listen_addr",
	"network.require_token",
	"network.require_loopback_token",
	"network.allow_unauthenticated_network",
	"network.preview_listen_addr",
	"network.editor_origin_ports",
	"network.cors_allowed_origins",
	"network.allowed_hosts",
	"daemon_poll_interval",
	"watcher_events_per_minute",
	"debug_pprof",
	"log_max_size_mb",
	"log_max_backups",
	"branch_prefix",
	"on_archive_command",
	"move_cmd",
	"worktree_root",
	"projects_root",
	"detach_keys",
	"update_channel",
	"upgrade_clear_unverifiable_artifacts",
	"vscode_server_binary",
	"appearance",
	"root_agents",
	"root_agent",
	"limit_auto_resume",
	"limit_account_candidates",
	"global_agent_skills",
	"docker.mount_agent_credentials",
	"ssh.host_key_verification",
	"sandbox.ssh",
	"sandbox.binary",
	"sandbox.push_credentials",
	"hosts",
	"default_host",
	"limit_retry_interval",
	"limit_patterns",
	"account_handoff",
	"keys",
	"web",
}

// loadGlobalConfigEntries loads the global config and returns its keys. It
// reads the same file the daemon and TUI read (config.toml, defaults applied);
// it never resolves in-repo overrides, matching the get/set contract of
// operating on the global file.
func loadGlobalConfigEntries() ([]configEntry, error) {
	resolved, err := config.ResolveGlobalConfig()
	if err != nil {
		return nil, err
	}
	entries := make([]configEntry, 0, len(globalConfigReadOrder))
	for _, key := range globalConfigReadOrder {
		value, ok := resolved.ResolvedValue(key)
		if !ok {
			return nil, fmt.Errorf("global config read order contains unknown manifest key %q", key)
		}
		entries = append(entries, configEntryFromResolvedValue(value))
	}
	return entries, nil
}

// formatConfigValue renders a value for human output, delegating to
// config.FormatValueForKey — the key-aware renderer that comma-joins
// cfgStringList leaves (isCommaListKey) and JSON-marshals everything else,
// so `af config get` prints the form `af config set` accepts back.
func formatConfigValue(key string, v any) string {
	return config.FormatValueForKey(key, v)
}

// formatConfigListValue makes absence visible without hiding an explicit
// empty value. Empty built-in values are not configured anywhere, so the human
// list labels them consistently. An explicit empty string/list/table/null is
// rendered literally, preserving the distinction between "use the default"
// and "I configured the empty/off value". `config get` and JSON output keep
// their existing script-facing representations.
func formatConfigListValue(entry configEntry) string {
	rendered := ""
	if !isEmptyConfigValue(entry.Value) {
		rendered = formatConfigValue(entry.Key, entry.Value)
	} else if !entry.configured {
		rendered = "(unset)"
	} else {
		rendered = config.FormatExplainValueForKey(entry.Key, entry.Value)
	}
	if entry.note != "" {
		rendered += " " + entry.note
	}
	return rendered
}

func isEmptyConfigValue(value any) bool {
	if value == nil {
		return true
	}
	if text, ok := value.(string); ok {
		return text == ""
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Map, reflect.Slice:
		return reflected.Len() == 0
	case reflect.Pointer:
		return reflected.IsNil()
	default:
		return false
	}
}

func configEntryFromResolvedValue(value config.ResolvedValue) configEntry {
	entry := configEntry{Key: value.Key, Value: value.Value}
	if config.PersonalBranchPrefixIgnored(value) {
		entry.note = "(project override ignored: not supported yet)"
	}
	if value.Winner != nil && value.Winner.Layer != config.SourceBuiltIn.String() {
		entry.configured = true
		return entry
	}

	// Empty composites have no leaf origin or winner. Their candidate result
	// still distinguishes an intentionally empty/replacing value from a
	// nonempty value that validation discarded as "ignored".
	for _, candidate := range value.Candidates {
		if candidate.Layer != config.SourceBuiltIn.String() && candidate.Allowed && candidate.Present &&
			(candidate.Result == "empty" || candidate.Result == "replaced") {
			entry.configured = true
			break
		}
	}
	return entry
}

var configGetCmd = &cobra.Command{
	Use:   "get <key>",
	Short: "Print one global or project-effective config value",
	Long: `Print the effective value of one config key (e.g. default_program,
auto_update, update_channel). By default the current repository's legacy,
checked-in, and personal layers participate; outside git, the command falls back
to global defaults. Run "af config list" to see every key. Scalar values print
bare; comma-list leaves (network.cors_allowed_origins, network.allowed_hosts,
limit_account_candidates, account_handoff.exclude_sessions) print comma-joined
in the form "af config set" accepts back; other composite values
(program_overrides, root_agents, limit_patterns, keys) print as JSON. A comma-list
leaf whose value the comma form cannot represent without loss — an element
containing a comma, surrounding whitespace, or a control character, or an element
the per-key leaf validator rejects (e.g. account_handoff.exclude_sessions titles
containing brackets or quotes) — prints JSON instead. The restore path depends
on the key:
account_handoff.exclude_sessions has a whole-table setter ('af config set
account_handoff {"exclude_sessions":["..."]}'); the other comma-list leaves
(network.cors_allowed_origins, network.allowed_hosts, limit_account_candidates)
have no whole-table setter, so a value their leaf setter rejects must be
corrected by editing config.toml directly — there is no 'af config set' form
that restores it.

Use --repo <repository-path> to inspect another project. The path is a selector
only; this command does not register a project or write identity state.
--project remains accepted as a deprecated alias. --explain prints the same
resolved value with the complete source trace.

Local-only: it answers about the machine it runs on, so --daemon-url/AF_DAEMON_URL
is refused rather than ignored. Run it on the daemon host to ask about that host.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := config.RetiredThemeKeyError(args[0]); err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}

		log.Initialize(false)
		defer log.Close()
		if err := requireLocalTarget("af config get", "resolves the value from this machine's config"); err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		warnDeprecatedConfigProjectAlias(cmd)

		projectSelector, explicitProject, err := configReadProjectSelector(configGetRepoFlag, configGetProjectFlag)
		if err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		canonicalKey := config.CanonicalConfigKey(args[0])
		globalAliasKey := config.LegacyConfigKey(canonicalKey) != canonicalKey
		if configGetExplainFlag || !globalAliasKey && (projectSelector != "" || strings.Contains(args[0], ".")) {
			resolved, err := loadResolvedConfig(projectSelector)
			if err != nil {
				// The layered load fails on exactly the states the specialized
				// root_agent resolution absorbs into a fail-closed explanation
				// (#3264): an unloadable personal config, an unlistable project
				// registry. For root_agent keys, degrade the surrounding
				// explanation context to global scope and let the specialized
				// value below answer; every other key keeps the loud error.
				if !config.IsRootAgentExplainKey(args[0]) {
					return jsonWrapError(cmd, configJSONFlag, err)
				}
				resolved, err = loadResolvedConfig("")
				if err != nil {
					return jsonWrapError(cmd, configJSONFlag, err)
				}
				// Keep the explanation header honest: the value shown below is
				// resolved for the SELECTED repository even though the layered
				// load degraded to global scope — a "global defaults" header
				// would contradict the project-specific fail-closed candidates
				// (#3264 review). projectSelector is non-empty here: a global
				// load cannot fail on a project layer, so the degraded branch is
				// only reachable with a repository in scope.
				if abs, pathErr := config.ResolveUserPath(projectSelector); pathErr == nil {
					if repo, repoErr := config.RepoFromPath(abs); repoErr == nil {
						// selectedProjectDisplayRoot keeps the user-selected
						// spelling, exactly as the normal load path does.
						resolved.ProjectRoot = selectedProjectDisplayRoot(abs, repo.Root)
					} else {
						resolved.ProjectRoot = abs
					}
				}
			}
			value, ok := resolved.ResolvedValuePath(args[0])
			// root_agent resolves through FOUR layers in the daemon
			// (built-in/global/legacy/personal), but the generic resolver only
			// knows its two singleton layers. Use the daemon's real four-layer
			// resolution for both the concise value and --explain, or the two
			// read modes can contradict each other (#2607). The specialized path
			// also OWNS unknown-key detection for these keys: gating on the
			// generic resolution first would reject valid fail-closed leaves —
			// root_agent.program has no generic origin when no global program is
			// configured, so the generic lookup reports it unknown before the
			// fail-closed projector can answer (#3264 review).
			if config.IsRootAgentExplainKey(args[0]) {
				specialized, err := config.RootAgentExplainValue(projectSelector, args[0], explicitProject)
				if err != nil {
					return jsonWrapError(cmd, configJSONFlag, err)
				}
				value = specialized
			} else if !ok {
				return jsonWrapError(cmd, configJSONFlag, config.UnknownConfigKeyError(args[0]))
			}
			if configGetExplainFlag {
				if configJSONFlag {
					output := configGetExplanation{
						Context:       configExplanationContext(resolved),
						ResolvedValue: value,
					}
					return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(output))
				}
				return writeConfigExplanations(cmd.OutOrStdout(), resolved, []config.ResolvedValue{value})
			}
			entry := configEntryFromResolvedValue(value)
			if configJSONFlag {
				return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(entry))
			}
			// Scalar get stays script-friendly: the raw value owns stdout and the
			// advisory lands on stderr, where the user still sees the mark.
			if entry.note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), entry.Key+" "+entry.note)
			}
			fmt.Fprintln(cmd.OutOrStdout(), formatConfigValue(entry.Key, entry.Value))
			return nil
		}

		entries, err := loadGlobalConfigEntries()
		if err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		requestedKey := config.CanonicalConfigKey(args[0])
		for _, e := range entries {
			if e.Key == requestedKey {
				if configJSONFlag {
					return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(e))
				}
				fmt.Fprintln(cmd.OutOrStdout(), formatConfigValue(e.Key, e.Value))
				return nil
			}
		}
		return jsonWrapError(cmd, configJSONFlag, config.UnknownConfigKeyError(args[0]))
	},
}

var configListCmd = &cobra.Command{
	Use:   "list",
	Short: "Print global or project-effective config values",
	Long: `Print every effective config key. By default the current repository's
legacy, checked-in, and personal layers participate; outside git, the command
falls back to global defaults. Pass --repo <repository-path> to inspect another
project. --project remains accepted as a deprecated alias. --explain prints
every source candidate and the reason it won, was shadowed, was absent, or is
disallowed for that key. Human output renders an empty built-in value as
"(unset)"; an explicitly configured empty value remains visible as "", [], {},
or null. JSON output preserves the typed effective values.

Local-only: it answers about the machine it runs on, so --daemon-url/AF_DAEMON_URL
is refused rather than ignored. Run it on the daemon host to ask about that host.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()
		if err := requireLocalTarget("af config list", "resolves values from this machine's config"); err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		warnDeprecatedConfigProjectAlias(cmd)

		projectSelector, explicitProject, err := configReadProjectSelector(configListRepoFlag, configListProjectFlag)
		if err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		if configListExplainFlag || projectSelector != "" {
			resolved, err := loadResolvedConfig(projectSelector)
			if err != nil {
				return jsonWrapError(cmd, configJSONFlag, err)
			}
			values, err := config.RootAgentAwareResolution(resolved, projectSelector, explicitProject)
			if err != nil {
				return jsonWrapError(cmd, configJSONFlag, err)
			}
			if configListExplainFlag {
				if configJSONFlag {
					output := configListExplanation{
						Context: configExplanationContext(resolved),
						Values:  values,
					}
					return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(output))
				}
				if err := writeConfigExplanations(cmd.OutOrStdout(), resolved, values); err != nil {
					return err
				}
				return writeRootAgentShapeLegend(cmd.OutOrStdout())
			}
			entries := configEntriesFromResolution(values)
			if configJSONFlag {
				return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(entries))
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			for _, entry := range entries {
				fmt.Fprintf(tw, "%s\t%s\n", entry.Key, formatConfigListValue(entry))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			return writeRootAgentShapeLegend(cmd.OutOrStdout())
		}

		entries, err := loadGlobalConfigEntries()
		if err != nil {
			return jsonWrapError(cmd, configJSONFlag, err)
		}
		if configJSONFlag {
			return apiproto.WriteEnvelope(cmd.OutOrStdout(), apiproto.Success(entries))
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		for _, e := range entries {
			fmt.Fprintf(tw, "%s\t%s\n", e.Key, formatConfigListValue(e))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		return writeRootAgentShapeLegend(cmd.OutOrStdout())
	},
}

func writeRootAgentShapeLegend(w io.Writer) error {
	_, err := fmt.Fprintln(w, "# root_agents: legacy path map; root_agent: current project profile")
	return err
}
