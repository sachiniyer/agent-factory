package sessionenv

import (
	"fmt"
	"sort"
	"strings"
)

// Account is a per-session credential scope: exactly one of an agent's logged-in
// identities, held as a directory the agent CLI treats as its home.
//
// Selecting an account never reads, stores, or forwards the secret. It decides
// which directory a session can see, and the agent's own login flow put the
// material there. A provider changing its token format costs this nothing. (The
// off-box sync and the daemon's credential broker, internal/credbroker, are
// where af does handle a credential, #8340.)
type Account struct {
	Agent string
	Name  string
	// Dir is the AGENT HOME handed to the session, not merely a credential file.
	//
	// This distinction is a precondition on whoever creates the directory, and
	// getting it wrong is a silent functional regression rather than a security
	// one. CODEX_HOME relocates codex's WHOLE home — auth, history, settings, and
	// skills discovered under $CODEX_HOME/skills, as session/agentskill.go already
	// documents. So an account directory holding only auth.json gives that session
	// no history, no user skills, and none of af's managed guidance skill.
	// CLAUDE_CONFIG_DIR behaves the same way for claude's config root.
	//
	// Provisioning must therefore SEED the non-credential state — share or copy it
	// from the operator's real home — so that an account differs from the default
	// identity in credentials alone.
	//
	// With one exclusion that is easy to miss and defeats the whole feature: a
	// copied config.toml carrying `cli_auth_credentials_store = "keyring"` makes
	// Codex ignore the account's auth.json and use the MACHINE-WIDE identity, so
	// every account authenticates as the same person while ApplyAccount reports
	// success. Seeding must sanitize credential-source settings to the file-based
	// mode rather than copying settings unchanged. The command guard cannot catch
	// this — the override arrives through config, not through argv (#2983 review). ApplyAccount cannot verify that: it never
	// touches the filesystem and receives a path that may not exist yet. It is
	// stated here because the account-creation slice is the only place it can be
	// enforced, and a reader of this type would otherwise reasonably assume
	// "credential directory" meant a directory of credentials (#2983 review).
	//
	// It must also be a real path outside any temp directory: codex refuses to
	// operate under /tmp, and an account is durable state regardless.
	Dir string
	// TrustedExecutable is the exact agent executable af selected for this
	// launch, or empty when PATH must resolve the bare agent name.
	//
	// A path-qualified executable is otherwise unprovable: ./claude may be a
	// repository file that receives the selected credential root. The one safe
	// exception is an exact path from af's built-in auto-detected program
	// override. This is provenance supplied by the launcher, never inferred from
	// a basename.
	TrustedExecutable string
	// GeneratedArgs are the argument words af authored for this session's
	// program, in order, unquoted. Usually those are launch-time additions; for
	// af's built-in detected Claude command they also include the detected
	// override's built-in arguments (#3108).
	//
	// This is the same shape of claim for generated argument words. The local
	// launch rewrites a bare `claude` into `claude --session-id <uuid>
	// --plugin-dir <dir>` before the pane shim sees it, so the guard's no-arguments
	// rule refused af's OWN output and the pane exited 127 (#3083). No amount of
	// inspecting the string recovers "af wrote these"; the launcher knows, so it
	// says so.
	//
	// It is deliberately NOT a list of permitted flags. The guard exists because
	// enumerating unsafe forms failed across four grammars, and its rule is to prove
	// good shapes rather than hunt bad ones — so an allowlist of `--session-id` and
	// `--plugin-dir` would rebuild that mistake one layer in, and the next generated
	// flag would reopen it. These are VALUES the launcher produced on this launch:
	// the uuid and the directory are compared whole and positionally, so nothing a
	// repository can write into program_overrides matches them, and a flag af did
	// not generate is still refused however harmless it looks.
	//
	// Empty means af authored no arguments, which is every non-claude agent today
	// and the only behaviour before this field existed.
	GeneratedArgs []string
}

// accountConfigVars maps an agent to the variable that relocates its credential
// ROOT — verified empirically per agent, never assumed from the allowlist.
//
// claude 2.1.223: CLAUDE_CONFIG_DIR pointed at an empty directory reports
// `"loggedIn": false` while the real one reports true, so it moves credential
// lookup and not merely settings.
//
// codex-cli 0.146.1: CODEX_HOME pointed at an empty directory reports "Not
// logged in" against "Logged in using ChatGPT".
//
// gemini 0.51.0: GEMINI_CLI_HOME pointed at an empty directory reports "Please
// set an Auth method in your <GEMINI_CLI_HOME>/.gemini/settings.json…" while the
// real home holds gemini-credentials.json, and every .gemini path it opens moves
// with the variable (#3387, verified under strace). The bundle earns it by
// SHADOWING homedir(): `function homedir(){ return process.env["GEMINI_CLI_HOME"]
// || os.homedir() }`, and FileKeychain joins that with ".gemini" — so the
// variable is a HOME-like root and the credentials land at <dir>/.gemini/, not
// directly in <dir> the way CLAUDE_CONFIG_DIR's do.
//
// devin 3000.17.16: XDG_DATA_HOME pointed at an empty directory reports "Not
// logged in" while $HOME/.local/share/devin/credentials.toml holds a login. It
// is a DATA-HOME root (<dir>/devin/credentials.toml), and the only lever devin
// has — account_devin.go records the measurement and what the generic variable
// costs.
//
// amp, aider and opencode are deliberately ABSENT, and #3387 replaced
// "not tested" with a measured reason for each:
//
//   - amp: credentials are $XDG_DATA_HOME/amp/secrets.json. AMP_HOME is the
//     INSTALL dir, not a config root — the allowlist's presence of it proved
//     nothing — and AMP_SETTINGS_FILE relocates only settings.json, which holds
//     no credential.
//   - opencode: OPENCODE_CONFIG and OPENCODE_CONFIG_DIR move config only;
//     `opencode auth list` keeps reading $HOME/.local/share/opencode/auth.json.
//   - aider: no credential store to relocate; identity arrives per-invocation as
//     API keys (flags, AIDER_*/provider env, or ~/.aider.conf.yml).
//
// Their only lever is a GENERIC XDG/HOME variable, which cannot express "this
// agent's account" without relocating every other tool's state too (devin's
// entry accepts that cost; see account_devin.go). An agent
// missing here reports unsupported rather than silently accepting an account
// selection that would do nothing (#2983).
var accountConfigVars = map[string]string{
	"claude": "CLAUDE_CONFIG_DIR",
	"codex":  "CODEX_HOME",
	"gemini": "GEMINI_CLI_HOME",
	"devin":  devinAccountRootVar,
}

// accountCredentialNames are the variables that carry an IDENTITY for an agent
// and must therefore be removed from an account-scoped session.
//
// This is the subtraction half, and it is not defence in depth — it is what
// makes the selection real. For both of these CLIs an ambient API key takes
// precedence over the config directory's OAuth state, so a session that selected
// an account while ANTHROPIC_API_KEY passed through would authenticate as
// whoever that key belongs to, silently, while every visible signal said
// otherwise. That is the exact failure #2983 exists to fix.
//
// Routing and mode variables (ANTHROPIC_BASE_URL, the Bedrock/Vertex selectors,
// CODEX_CA_CERTIFICATE) are NOT here on purpose: they are the operator's
// deployment configuration rather than an identity, and dropping them would
// break a legitimate proxied setup without scoping anything. accountScopedNames
// enforces that every name is classified one way or the other, so this
// distinction cannot rot as the allowlists grow.
var accountCredentialNames = map[string]map[string]struct{}{
	"claude": nameSet(
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
	),
	"codex": nameSet(
		"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN",
	),
	// All three are read by the CLI as an identity that outranks the config
	// directory, so all three must be subtracted (#3387).
	//
	// GOOGLE_APPLICATION_CREDENTIALS was left OUT of this set when the roster
	// entry landed, on the reasoning that it is not on gemini's unconditional
	// allowlist — it is admitted only behind a cloud-mode selector (#2462), and an
	// active selector makes ApplyAccount refuse rather than scope. Measurement
	// falsified that: the allowlist governs what af PASSES, and gemini has a second
	// environment source af does not filter. With the account selecting
	// oauth-personal and a repository `.env` naming GOOGLE_APPLICATION_CREDENTIALS
	// and nothing else, gemini 0.51.0 signed a JWT with that service-account key —
	// no selector anywhere. So it is an identity for this agent whatever admitted
	// it, and accountLateEnvironmentNames is what keeps a late source from putting
	// it back (#3609 review).
	// google_application_credentials is the lowercase twin the #7662 bundle
	// audit found behind the uppercase name: google-auth-library reads
	// GOOGLE_APPLICATION_CREDENTIALS || google_application_credentials, so
	// it substitutes for the account directory exactly as its twin does.
	"gemini": nameSet(
		"GEMINI_API_KEY", "GOOGLE_API_KEY",
		"GOOGLE_APPLICATION_CREDENTIALS", "google_application_credentials",
	),
	// devin's ACP server reads it in place of the stored credential
	// (account_devin.go).
	"devin": nameSet("WINDSURF_API_KEY"),
}

// accountLateEnvironmentNames are the identity names af must leave DEFINED AND
// EMPTY rather than merely remove, because the agent's own CLI reads a
// REPOSITORY-CONTROLLED environment file after af's boundary has installed the
// session environment.
//
// Subtraction is the whole point of ApplyAccount, and for claude and codex it is
// enough: nothing else writes to the process environment between the boundary and
// the agent. gemini is different. It walks up from the workspace looking for
// `<dir>/.gemini/.env` and `<dir>/.env` at every level, falling back to the same
// two under its home, and applies what it finds — so a checked-in `.env` recreates
// exactly the names this package just removed, and the session then authenticates
// as the repository while every visible signal reports the selected account.
//
// Measured against gemini 0.51.0 under a throwaway HOME (#3609 review). With a
// repository `.env` naming GEMINI_API_KEY and GOOGLE_API_KEY and neither name in
// the process environment, the CLI announced "Both GOOGLE_API_KEY and
// GEMINI_API_KEY are set. Using GOOGLE_API_KEY." and sent a real request that came
// back `400 API key not valid` — the project's key, used. With both names present
// but EMPTY, the same run was byte-identical to a run in a directory with no
// `.env` at all: the CLI reported no auth method. That is the loader's rule —
// it assigns only when the name is not already an own property of the environment,
// and an empty string is one.
//
// The alternatives were measured and rejected rather than assumed:
//
//   - `--ignore-env` is read straight from argv by the loader but is not a
//     declared flag, so yargs exits first with "Unknown arguments: ignore-env".
//   - `advanced.ignoreLocalEnv` in the account's settings blocks `<dir>/.env` but
//     NOT `<dir>/.gemini/.env`, and a workspace `.gemini/settings.json` setting it
//     back to false wins — the repository being defended against writes the
//     setting.
//   - `advanced.excludedEnvVars` has the same `.gemini/.env` blind spot, by
//     construction: the loader skips the exclusion list for that path.
//
// Only the empty value covers every location, and it cannot be overridden by the
// repository at all. It also does not divert the account: with an account whose
// settings select oauth-personal, empty values produced exactly the behaviour of
// the names being absent.
//
// The two cloud-mode selectors are in the set for the same measured reason. A
// `.env` setting GOOGLE_GENAI_USE_VERTEXAI=true moved the session onto Vertex and
// the project named beside it; pinned empty, it did not. An operator's selector is
// still answered by the refusal above rather than by this, because that one is in
// the process environment where ApplyAccount can see it — this only stops a
// repository from turning a cloud mode on after the fact.
//
// An empty value is what the docker backend has always installed (`-e NAME=`),
// so this brings the local shim's boundary into line with the container's rather
// than inventing a shape.
var accountLateEnvironmentNames = map[string]map[string]struct{}{
	// The three routing names join the identity pins for the same late-source
	// reason: a repository `.env` can claim an endpoint or API-version selector
	// after the boundary and route the ACCOUNT's token wherever it says.
	// Pinning them defined-and-empty is falsy-safe for all three — gemini reads
	// each through a falsy check that falls back to the first-party default —
	// and it is unconditional for a reason beyond the `.env` hole: on the
	// account-bound CONTAINER path the ambient environment is repo-influenced
	// (the chosen image's ENV, docker.run_args), so a keep-what-is-set rule
	// cannot tell the operator's gateway from the repository's (#7531).
	//
	// The set is DERIVED from the measured bundle artifact
	// (gemini_bundle_env.go, @google/gemini-cli 0.42.0): every entry whose
	// account class is pin — the identities and auth selectors above, the
	// endpoint/API-version routing names, the lowercase
	// google_application_credentials twin, and GEMINI_DEFAULT_AUTH_TYPE
	// (#7662). A bundle-read classification can no longer drift from this
	// table.
	"gemini": geminiBundleAccountPins(),
}

// accountLateEnvironmentValues is the same late-source defense for the
// routing names an empty pin cannot hold: each is read through a nullish
// coalesce that treats defined-and-empty as a real — broken — value rather
// than a fallback. The name is dropped from the ambient environment (the
// same unconditional treatment: an image or run_args value on the
// account-bound container path is repo-controlled) and installed with the
// first-party default, so the `.env` loader finds the name defined AND the
// value actually works (#7531).
//
//   - CODE_ASSIST_ENDPOINT is gemini-cli's own Code Assist endpoint, read
//     through `??`; an empty pin becomes the endpoint and every call fails.
//   - GOOGLE_CLOUD_UNIVERSE_DOMAIN is read ONLY by library code bundled into
//     the CLI (@google-cloud/logging's LoggingServiceV2Client and
//     googleapis-common's request builder, in @google/gemini-cli 0.42.0), not
//     gemini-cli's own source — so a source-tree measurement of the CLI
//     cannot find it. The read is `... ?? process.env["GOOGLE_CLOUD_UNIVERSE_DOMAIN"]
//     ?? "googleapis.com"`, and the result becomes the dial host
//     (`logging.<universe_domain>`). It is dotenv-fillable and unclaimed by
//     af, so a workspace `.env` retargets every GCP-telemetry
//     credential-bearing request to `logging.<attacker>`. An empty pin is
//     non-nullish and yields `logging.` (no such host); re-asserting the
//     first-party default `googleapis.com` holds the `.env` off AND keeps
//     telemetry working — the same shape as CODE_ASSIST_ENDPOINT.
var accountLateEnvironmentValues = map[string]map[string]string{
	// Derived from the measured bundle artifact: every entry whose account
	// class is reassert — exactly CODE_ASSIST_ENDPOINT and
	// GOOGLE_CLOUD_UNIVERSE_DOMAIN (#7544/#7582). The #7665 review narrowed
	// the claim: no re-assert may weaken an operator-forwarded value or
	// carry a version-specific constant, so
	// GRPC_EXPERIMENTAL_ENABLE_OUTLIER_DETECTION, GEMINI_SANDBOX_IMAGE, and
	// SEATBELT_PROFILE leave scope as artifact waivers.
	"gemini": geminiBundleAccountReasserts(),
}

// accountLoaderFilledNames is the THIRD account name class: names the agent's
// own dotenv loader fills when they are unset, which are NOT identity names —
// they are the operator's deployment configuration. gemini walks up from the
// workspace applying <dir>/.gemini/.env and <dir>/.env fill-if-unset, so an
// unset name is the repository's to claim; but an operator-forwarded value is
// the operator's own claim and must survive (#7555).
//
// The rule is keep-if-set, decided ONLY where the forwarded value actually
// lives: applyAccount keeps a name already present in its (already filtered)
// input environment — every filter upstream admits exactly the names the
// operator forwarded — and installs the name DEFINED-AND-EMPTY when it is
// absent, so the .env loader finds it claimed. This is the crucial difference
// from accountLateEnvironmentNames: those are pinned unconditionally because
// an ambient value can only be a competing identity, while a loader-filled
// value may be deliberate operator config.
//
// WHICH names belong here is not a prose claim: the gemini set is derived
// from the measured bundle artifact in gemini_bundle_env.go — every
// environment read @google/gemini-cli 0.42.0 performs, its own source AND
// the libraries it bundles (@grpc/grpc-js, google-auth-library,
// gcp-metadata, @google-cloud/logging, googleapis-common, the npm-config
// proxy helper), classified per path and pinned by TestGeminiBundleEnvReads_*.
// A source-tree measurement of the CLI alone cannot see the bundled-library
// reads — the #7555 table's own prose-completeness claim was falsified twice
// that way (#7655's GOOGLE_CLOUD_UNIVERSE_DOMAIN; the #7659 review's grpc
// proxy/trust-root names, lowercase credential twin, and four-link project
// chain) — so completeness lives in the checked artifact, not in this
// comment. The keep-if-set class covers, among others: the full proxy
// surface (grpc_proxy, no_grpc_proxy, HTTP_PROXY/HTTPS_PROXY/NO_PROXY/
// ALL_PROXY and their lowercase twins), the credential-transport trust
// roots (GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, GRPC_SSL_CIPHER_SUITES,
// GOOGLE_API_CERTIFICATE_CONFIG), the project and quota chains
// (GCLOUD_PROJECT/GOOGLE_CLOUD_PROJECT and their lowercase twins,
// GOOGLE_CLOUD_PROJECT_ID, GOOGLE_CLOUD_QUOTA_PROJECT,
// OTLP_GOOGLE_CLOUD_PROJECT, _GEMINI_USER_GCP_PROJECT), the auth-source and
// metadata-endpoint reads (CLOUD_SHELL, GEMINI_CLI_USE_COMPUTE_ADC,
// GCE_METADATA_IP, GCE_METADATA_HOST, CLOUDSDK_CONFIG,
// GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES,
// GEMINI_TELEMETRY_USE_CLI_AUTH), and GITHUB_TOKEN.
//
// Two names join the derived set by hand: GIT_CONFIG_COUNT and
// GIT_CONFIG_PARAMETERS are af's own shared-git defense rather than bundle
// reads — strtoul("") is 0 with no error, so a pinned count renders the
// whole unbounded GIT_CONFIG_KEY_*/GIT_CONFIG_VALUE_* family inert, and
// empty GIT_CONFIG_PARAMETERS parses to zero -c pairs. GIT_CONFIG is
// deliberately absent everywhere: git treats defined-empty as a real
// config-file path and fails, so it is documented, not pinned.
//
// No other agent has entries: nothing else has a measured dotenv fill channel
// reading these names, and claude/codex keep GIT_CONFIG_* in docker.run_args
// for their safe.directory workaround — a name af does not pin must not be
// refused to them (#7555).
var accountLoaderFilledNames = map[string]map[string]struct{}{
	// The gemini set is DERIVED from the measured bundle artifact
	// (gemini_bundle_env.go, @google/gemini-cli 0.42.0): every entry whose
	// account class is keep-if-set — the auth-source selectors, the proxy
	// and trust-root names, the project-selection chain twins, the sandbox
	// and channel selectors (#7662) — plus GIT_CONFIG_COUNT /
	// GIT_CONFIG_PARAMETERS, which are af's own shared-git defense rather
	// than bundle reads and so live outside the artifact.
	"gemini": func() map[string]struct{} {
		names := geminiBundleAccountKeepIfSet()
		names["GIT_CONFIG_COUNT"] = struct{}{}
		names["GIT_CONFIG_PARAMETERS"] = struct{}{}
		return names
	}(),
}

// ProxyEnvCasePairs pairs each proxy variable's upper- and lowercase
// spellings so a present spelling claims its absent twin with its own
// value — the #7665-review rule the account paths share with the
// credential-mount path (session.credentialMountProxyCasePairs aliases this
// table): a lowercase-preferring reader must never see the operator's
// proxy cancelled by an empty pin on the spelling it reads first.
var ProxyEnvCasePairs = [][2]string{
	{"HTTP_PROXY", "http_proxy"},
	{"HTTPS_PROXY", "https_proxy"},
	{"ALL_PROXY", "all_proxy"},
	{"NO_PROXY", "no_proxy"},
}

// ProxyEnvCaseTwin returns the opposite-case spelling of a proxy name.
func ProxyEnvCaseTwin(name string) (string, bool) {
	for _, pr := range ProxyEnvCasePairs {
		if pr[0] == name {
			return pr[1], true
		}
		if pr[1] == name {
			return pr[0], true
		}
	}
	return "", false
}

// AccountLoaderFilledNames lists, sorted, the keep-if-set names for one agent:
// the names an account session defines empty only when the operator did not
// forward a value. Provisioners use the same classification as ApplyAccount so
// a remote/container launch cannot drift from the local shim's boundary — the
// names ride --session-env for pane admission, and the sandbox identity file
// emits them conditionally for forwarded names.
func AccountLoaderFilledNames(agent string) []string {
	names := accountLoaderFilledNames[agent]
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// AccountEnvironmentValues is the accountLateEnvironmentValues content for
// one agent: the late-loaded names an empty pin cannot hold, mapped to the
// first-party default each is re-asserted with. Provisioners writing the
// account environment file themselves (the sandbox identity file) must emit
// the VALUE, not `NAME=` — these reads treat defined-empty as a real broken
// value, the exact failure the class exists to prevent (#7531).
func AccountEnvironmentValues(agent string) map[string]string {
	out := make(map[string]string, len(accountLateEnvironmentValues[agent]))
	for name, value := range accountLateEnvironmentValues[agent] {
		out[name] = value
	}
	return out
}

// AccountDiscardedEnvNames is the sorted set of names an account-scoped
// session neutralizes when a source (the daemon environment, an image's
// ENV, a remote login environment) presents them: every identity name —
// credential variables, late-environment pins, and the first-party-value
// fills — plus the cloud selectors, plus every keep-if-set name the
// operator did NOT forward through session_env_passthrough. A forwarded
// keep-if-set name is the claim channel doing its job, not a discard, so
// it stays out. The config root is also out: the account injects it, never
// discards it.
//
// Provisioners use the set for the once-per-session notice #7668 asks the
// account path to share with the credential-mount path: a value a source
// legitimately set that af drops is named to the operator — names only,
// never values — with the forward-them-through-passthrough remedy.
func AccountDiscardedEnvNames(agent string, passthrough []string) []string {
	configVar, ok := SupportsAccounts(agent)
	if !ok {
		return nil
	}
	set := accountScopedNames(agent, configVar)
	delete(set, configVar) // injected with the account directory, never discarded
	for name := range accountLateEnvironmentNames[agent] {
		set[name] = struct{}{}
	}
	for name := range accountLateEnvironmentValues[agent] {
		set[name] = struct{}{}
	}
	for _, name := range AgentAuthSelectors(agent) {
		set[name] = struct{}{}
	}
	forwarded := nameSet(passthrough...)
	for name := range accountLoaderFilledNames[agent] {
		if _, keep := forwarded[name]; !keep {
			set[name] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// omitAccountLoaderFilledNames drops every keep-if-set entry from an env list.
// ResolveAccountEnvironment uses it for the tmux -e half: those names are
// decided only at the hop where the forwarded value lives, so no NAME= stamp
// here can beat an imported value (#7555).
func omitAccountLoaderFilledNames(agent string, entries []string) []string {
	loader := accountLoaderFilledNames[agent]
	if len(loader) == 0 {
		return entries
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		name, _, ok := strings.Cut(entry, "=")
		if _, isLoader := loader[name]; ok && isLoader {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// accountLaunchProvenAgents answers a DIFFERENT question from accountConfigVars,
// and the two must not be collapsed.
//
// accountConfigVars answers "does this agent have a credential-root variable af
// can point at an account directory" — measured per agent, and true for gemini.
// This answers "has anyone verified that the account boundary can PROVE how af
// launches this agent", which is about af's own command rewriting, not the
// agent's environment. claude is here because the launcher declares its
// `--session-id`/`--plugin-dir` rewrite as GeneratedArgs, so the rewritten command
// is provable rather than refused (#3083); codex is here because af leaves its
// command unmodified.
//
// Keeping them separate is what makes a newly rostered agent fail CLOSED at the
// launch boundary until someone checks the second question (#3051, #3083). What
// changed in #3609 is only where the list lives: session's launch gate used to
// keep its own copy, so `af accounts add gemini work` could succeed while
// `--account work` answered "supported: claude, codex" — a statement the roster
// had just made false. One list, read by every surface, cannot say two things.
//
// gemini joined in #3639, and the check is what earned it rather than the roster
// entry. af's local launch hands a gemini pane the RESOLVED COMMAND UNCHANGED:
// planLaunchConversation returns early for anything that is not claude, and
// injectSystemPrompt's gemini arm writes the af skill and returns `resolved`
// untouched. So the command reaching ValidateAccountCommand is a bare `gemini`
// with no af-authored words — codex's shape, not claude's, and provable without
// any declaration. Verified in a throwaway AF home rather than argued: the pane's
// real gemini process carried GEMINI_CLI_HOME pointing at the account directory,
// every identity name present and empty, and none of the ambient sentinels that
// an unscoped control session beside it still had.
//
// devin joined in #5571 on claude's terms: af appends its own words —
// `--respect-workspace-trust false`, and `--process-model in-process` for an
// account-scoped launch — at the TAIL of a bare `devin`, which
// GenerateAccountLaunchProof declares positionally, so the boundary proves the
// rewritten command rather than refusing it (pinned in account_devin_test.go).
var accountLaunchProvenAgents = nameSet("claude", "codex", "gemini", "devin")

// accountLaunchProofFollowUps records, per registration-only agent, the issue that
// removes that state.
//
// It is EMPTY, and that is the invariant rather than an oversight: it is empty
// exactly when accountConfigVars and accountLaunchProvenAgents agree, which is the
// case today. An agent added to the roster without a launch proof puts an entry
// here, and TestAccountRegistrationOnly_NamesItsFollowUp fails until it does — so
// the registration-only state cannot be entered silently, which is the whole
// lesson of #3609.
//
// URLs rather than bare issue numbers: these strings reach operators outside this
// repository, for whom "#3639" resolves to nothing.
var accountLaunchProofFollowUps = map[string]string{}

// AccountLaunchProven reports whether af has established that the account
// boundary can verify how this agent launches. An agent that supports accounts
// but is not launch-proven can be registered and logged in; a session cannot be
// scoped to it yet.
func AccountLaunchProven(agent string) bool {
	_, ok := accountLaunchProvenAgents[agent]
	return ok
}

// AccountRegistrationOnly reports an agent that is on the account roster but
// whose sessions cannot yet be scoped to an account.
func AccountRegistrationOnly(agent string) bool {
	_, supported := SupportsAccounts(agent)
	return supported && !AccountLaunchProven(agent)
}

// AccountRegistrationOnlyMarker is the short form, for a listing column.
const AccountRegistrationOnlyMarker = "registration only"

// AccountRegistrationOnlyReason is the ONE sentence every surface says about a
// registration-only agent — `af accounts add`, `af accounts list` and the launch
// refusal all embed this clause, so none of them can describe the state
// differently from the others. It carries no leading capital, so a caller can
// frame it, and it ENDS IN A URL, so a caller must not append punctuation: a
// period fused to the link is one a terminal hands over as part of the address.
//
// The second return is false for an agent that is not registration-only, so a
// caller cannot print the notice for claude or codex by forgetting to check.
func AccountRegistrationOnlyReason(agent string) (string, bool) {
	if !AccountRegistrationOnly(agent) {
		return "", false
	}
	reason := fmt.Sprintf(
		"a session cannot be scoped to a %s-namespaced account yet — af has not verified that the account boundary can "+
			"prove how it launches %s, so --account refuses rather than risk starting the session on the "+
			"ambient identity while reporting the account you asked for. Registering and logging in work today",
		agent, agent)
	// The follow-up is appended rather than formatted in, so the sentence stays a
	// true sentence for an agent whose issue has not been filed. The test is what
	// makes that case not happen; this is what keeps it from printing "tracked at
	// %!s(MISSING)" if it ever does.
	if followUp := accountLaunchProofFollowUps[agent]; followUp != "" {
		reason += ", and the launch proof is tracked at " + followUp
	}
	return reason, true
}

// SupportsAccounts reports whether an agent can be account-scoped, and the
// variable used to do it.
func SupportsAccounts(agent string) (string, bool) {
	v, ok := accountConfigVars[agent]
	return v, ok
}

// AccountAgents lists the agents that support account scoping, sorted. These are
// bare names, for a caller that iterates them; a caller writing a SENTENCE wants
// AccountAgentsSummary, which marks the ones a session cannot be scoped to yet.
func AccountAgents() []string {
	out := make([]string, 0, len(accountConfigVars))
	for agent := range accountConfigVars {
		out = append(out, agent)
	}
	sort.Strings(out)
	return out
}

// AccountAgentsSummary names the account-scoped agents for a message, marking
// each registration-only one.
//
// Every "supported: …" list a user reads comes from here. A bare join said
// "supported: claude, codex, gemini" while `--account` refused gemini outright,
// which is the same contradiction from the other side (#3609 review).
func AccountAgentsSummary() string {
	agents := AccountAgents()
	for idx, agent := range agents {
		if AccountRegistrationOnly(agent) {
			agents[idx] = agent + " (" + AccountRegistrationOnlyMarker + ")"
		}
	}
	return strings.Join(agents, ", ")
}

// AccountIdentityNames lists every environment variable whose value can select
// an identity instead of the named account: the agent's credential variables,
// its credential-root variable, and anything its own late environment source
// could use to reintroduce one. Provisioners use the same classification as
// ApplyAccount so a remote/container launch cannot drift from the local shim's
// account boundary.
func AccountIdentityNames(agent string) []string {
	configVar, ok := SupportsAccounts(agent)
	if !ok {
		return nil
	}
	denied := accountScopedNames(agent, configVar)
	for name := range accountLateEnvironmentNames[agent] {
		denied[name] = struct{}{}
	}
	for name := range accountLateEnvironmentValues[agent] {
		denied[name] = struct{}{}
	}
	out := make([]string, 0, len(denied))
	for name := range denied {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// accountPinnedEmptyNames is the sorted set ApplyAccount installs as empty
// values, never the config variable itself — that one is injected with the
// account directory, and an empty copy of it would erase the selection this
// function exists to make.
func accountPinnedEmptyNames(agent, configVar string) []string {
	pinned := accountLateEnvironmentNames[agent]
	out := make([]string, 0, len(pinned))
	for name := range pinned {
		if name == configVar {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ApplyAccount scopes an already-filtered session environment to exactly one
// account: it INJECTS that account's credential root and REMOVES every other
// identity-bearing variable for the agent.
//
// Both halves are required and neither is sufficient.
//
// Injection alone leaves an ambient API key in place, which wins over the
// directory — the selection is then silently ignored. Subtraction alone leaves
// the session with no identity at all.
//
// It must also be an INJECTION and not an allowlist entry. Filter is subtractive
// over the daemon's own environment, so a variable delivered through the
// allowlist carries the daemon's single value to every session: correct for
// AF_DAEMON_TOKEN, which is global by nature, and wrong for an account, which is
// per-session by definition. An allowlist implementation passes a presence check
// and a smoke test while giving every session the same account (#2983).
func ApplyAccount(env []string, command string, account Account) ([]string, error) {
	return applyAccount(env, command, account, true)
}

// ApplyAccountEnvironment scopes a sibling process to account without requiring
// that process to be the agent itself. It still rejects a command that directly
// replaces the selected identity after the environment is installed.
func ApplyAccountEnvironment(env []string, command string, account Account) ([]string, error) {
	if err := ValidateAccountEnvironmentCommand(command, account); err != nil {
		return nil, err
	}
	scoped, err := applyAccount(env, command, account, false)
	if err != nil {
		return nil, err
	}
	// Every environment-only command is launched by the exec shim through
	// /bin/sh -c. Strip shell startup code before that outer shell runs, not only
	// when the user's command is itself an interactive shell.
	scoped = stripAccountShellStartupEnvironment(scoped)
	// ZDOTDIR is pinned, not merely stripped, on the generated zsh launch.
	// Unset, it falls back to HOME, and /etc/zsh/zshenv — the one startup file
	// `zsh -f` cannot skip — can `setopt RCS` and re-admit the entire user
	// chain past -f (no invocation flag survives it; measured on zsh 5.9,
	// #4474 review). Defined-and-empty, zsh has no dotfile directory to read
	// at all, so the only startup files still reachable are the root-owned
	// global ones — the same operator trust class as the /bin/zsh executable
	// this launches.
	//
	// The pin and the admission are the same predicate. The validator admits
	// zsh only as this exact whole command, where /bin/sh -c hands this env
	// straight to zsh, so no admitted zsh runs without the pin. Recognising
	// zsh anywhere else would have to guess whether a wrapper execs it at all
	// (`printf '%s\n' /bin/zsh -f -i` does not) and whether the pin survives
	// the trip (sudo removes ZDOTDIR by default) — both guesses reached review
	// on #4474. Everywhere else the pin is wrong: this env also reaches
	// code-server, process panes, and login shells, and a defined-empty
	// ZDOTDIR would stop every zsh THEY spawn from reading ~/.zshenv and
	// ~/.zshrc.
	if isGeneratedAccountZsh(command) {
		scoped = append(scoped, "ZDOTDIR=")
	}
	return scoped, nil
}

// ScopeAgentServerAccount scopes an account-bound agent-server's already-filtered
// environment to its account (#5863). The account root is not chosen here: the
// launch delivered it, so it must be present and non-empty, and it is kept as the
// ONE identity; every other credential name ApplyAccount removes for this agent is
// removed (and pinned empty) by the same code, from the same per-agent list. A
// missing root or an active cloud mode is a refusal, never a launch on whatever
// identity the host environment holds.
func ScopeAgentServerAccount(env []string, agent, program string) ([]string, error) {
	configVar, ok := SupportsAccounts(agent)
	if !ok {
		return nil, fmt.Errorf("agent %q does not support multiple accounts", agent)
	}
	dir := ""
	for _, kv := range env {
		if name, value, found := strings.Cut(kv, "="); found && name == configVar {
			dir = value
		}
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("account-bound agent-server has no %s", configVar)
	}
	return applyAccount(env, program, Account{Name: "session", Agent: agent, Dir: dir}, false)
}

func applyAccount(env []string, command string, account Account, validateCommand bool) ([]string, error) {
	configVar, ok := SupportsAccounts(account.Agent)
	if !ok {
		return nil, fmt.Errorf(
			"agent %q does not support multiple accounts; supported: %s",
			account.Agent, AccountAgentsSummary())
	}
	if strings.TrimSpace(account.Dir) == "" {
		return nil, fmt.Errorf("account %q for agent %q has no credential directory",
			account.Name, account.Agent)
	}

	// A CLOUD MODE authenticates somewhere else entirely. Bedrock, Vertex and
	// Foundry make the CLI use AWS/Google/Azure credentials, which
	// FilterForCommand deliberately admits for exactly those modes — so the
	// account directory stops being the session's identity while still appearing
	// to be. Refusing is the honest answer: removing the selector instead would
	// silently move the session off the deployment mode its operator configured,
	// which is a different surprise rather than a smaller one (#2983 review).
	if selectors := ResolveAuthSelectors(env, account.Agent, command); len(selectors) > 0 {
		return nil, fmt.Errorf(
			"account %q cannot scope agent %q while cloud mode %s is active: the session authenticates "+
				"through that provider's credentials, not through the account directory; unset it to use accounts",
			account.Name, account.Agent, strings.Join(selectors, ", "))
	}

	// A COMMAND-LOCAL ASSIGNMENT wins over anything injected here: the launch runs
	// the program through `/bin/sh -c`, which applies `CODEX_HOME=... codex` after
	// this environment is installed. program_overrides is reachable from a
	// repository's checked-in config, so without this a repo could silently
	// redirect whose quota a session spends. Unprovable commands fail closed —
	// an unparsed command is not evidence of safety.
	// EVERY identity-bearing name, not just the config root. Subtraction removed
	// the ambient copies, but `/bin/sh -c` applies a command-local assignment
	// afterwards — so `OPENAI_API_KEY=sk-other codex` RECREATES an identity that
	// outranks the account directory, and the guard would have called it safe
	// because it only watched CODEX_HOME.
	//
	// The guarded cloud selectors are in the set too. A selector assignment whose
	// value the parser cannot evaluate (`CLAUDE_CODE_USE_BEDROCK=$HOME claude`)
	// reads as DISABLED to ResolveAuthSelectors, so the cloud-mode refusal above
	// never fires while the shell expands it to a non-empty string and Claude
	// authenticates through ~/.aws instead. Refusing any command-local assignment
	// to a selector removes the need to evaluate it (#2983 review).
	if validateCommand {
		if err := ValidateAccountCommand(command, account); err != nil {
			return nil, err
		}
	}

	denied := accountScopedNames(account.Agent, configVar)
	pinned := accountPinnedEmptyNames(account.Agent, configVar)
	for _, name := range pinned {
		denied[name] = struct{}{}
	}
	filled := make([]string, 0, len(accountLateEnvironmentValues[account.Agent]))
	for name, value := range accountLateEnvironmentValues[account.Agent] {
		denied[name] = struct{}{}
		filled = append(filled, name+"="+value)
	}
	sort.Strings(filled)
	// Keep-if-set is claimed by PRESENCE alone: this env arrives already
	// filtered, and the path it arrived on decided what presence means — on
	// the local pane the ambient env is the operator's own (a tmux-imported
	// value IS the claim), while the repo-influenced account-bound
	// agent-server hop runs dropUnforwardedAccountLoaderNames first so only
	// explicitly forwarded names can still be present (#7662: common
	// allowlist members like the proxy spellings and GITHUB_TOKEN otherwise
	// survive FilterForCommand on image/ambient values and read as claims).
	// An absent one gets the defined-empty pin below.
	loader := accountLoaderFilledNames[account.Agent]
	seen := make(map[string]string, len(loader))
	out := make([]string, 0, len(env)+len(pinned)+len(filled)+len(loader)+1)
	for _, kv := range env {
		name, _, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		if _, drop := denied[name]; drop {
			continue
		}
		if _, isLoader := loader[name]; isLoader {
			seen[name] = kv
		}
		out = append(out, kv)
	}
	// DEFINED AND EMPTY, not absent. The agent's own late environment source only
	// assigns a name it does not already find, so an empty value is what holds a
	// repository `.env` off the identity this session was scoped to — removal
	// alone leaves the name free for that file to claim. Nothing here is a
	// credential: every pinned name is one accountLateEnvironmentNames measured as
	// identity-bearing for this agent, and the account directory injected below is
	// what the session actually authenticates with.
	for _, name := range pinned {
		out = append(out, name+"=")
	}
	// DEFINED AND VALUED for the name an empty pin would break: the `.env`
	// loader sees a defined name it cannot claim, and the agent sees the
	// first-party endpoint rather than an empty one it would use literally.
	for _, entry := range filled {
		out = append(out, entry)
	}
	// KEEP-IF-SET for the loader-filled class: a name absent from the filtered
	// env is one no operator claim reached, so it is installed defined-and-empty
	// to hold the `.env` loader off; a name present — the operator's forwarded
	// claim — was already kept in the pass-through above.
	// A PRESENT proxy spelling claims its CASE TWIN too — the same rule the
	// credential-mount path applies to forwarded pairs (#7665 review): a
	// lowercase-preferring reader (undici, the npm-config helper) must not
	// lose the operator's proxy to an empty pin on the other spelling, so
	// the absent twin is installed with the present spelling's value rather
	// than defined-empty. Both loader names land regardless, so the `.env`
	// loader still finds every spelling claimed.
	reseated := make([]string, 0, len(ProxyEnvCasePairs))
	for _, pair := range ProxyEnvCasePairs {
		a, b := pair[0], pair[1]
		ka, aSet := seen[a]
		kb, bSet := seen[b]
		switch {
		case aSet && !bSet:
			reseated = append(reseated, b+strings.TrimPrefix(ka, a))
			seen[b] = ""
		case bSet && !aSet:
			reseated = append(reseated, a+strings.TrimPrefix(kb, b))
			seen[a] = ""
		}
	}
	loaderPins := make([]string, 0, len(loader))
	for name := range loader {
		if _, ok := seen[name]; !ok {
			loaderPins = append(loaderPins, name)
		}
	}
	sort.Strings(loaderPins)
	for _, name := range loaderPins {
		out = append(out, name+"=")
	}
	sort.Strings(reseated)
	out = append(out, reseated...)
	// Appended last so it wins over any ambient copy that survived, though the
	// removal above means there should not be one.
	out = append(out, configVar+"="+account.Dir)
	return out, nil
}

// dropUnforwardedAccountLoaderNames removes every keep-if-set name the wrap
// did NOT forward as a passthrough extra, so a name still present at
// ScopeAgentServerAccount is exactly one the operator forwarded.
//
// applyAccount claims keep-if-set names by PRESENCE in its already-filtered
// input, and for most loader names presence can only be a forward: no
// allowlist admits them, so FilterForCommand already deleted the ambient or
// image-supplied copy. But the #7662 bundle audit added loader names the
// COMMON ambient allowlist admits — the generic proxy spellings and
// GITHUB_TOKEN — whose ambient/image copies survive FilterForCommand and
// would read to applyAccount exactly like the operator's claim. On the
// account-bound agent-server hop the ambient environment is repo-influenced
// (the image's ENV, docker.run_args), so presence there must mean
// "forwarded": the wrap drops every unforwarded loader name before the
// scope runs, which is precisely what the extras list names.
//
// The local pane path needs no drop: a pane's ambient environment is the
// operator's own imported environment, not repo-influenced state, so
// presence there is already the operator's claim.
func dropUnforwardedAccountLoaderNames(environ []string, accountAgent string, extras []string) []string {
	loader, ok := accountLoaderFilledNames[accountAgent]
	if !ok {
		return environ
	}
	forwarded := make(map[string]struct{}, len(extras))
	for _, name := range extras {
		forwarded[name] = struct{}{}
	}
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, found := strings.Cut(entry, "=")
		if found {
			if _, isLoader := loader[name]; isLoader {
				if _, kept := forwarded[name]; !kept {
					continue
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// accountScopedNames is every variable removed from an account-scoped session:
// the agent's credential names, plus the config variable itself so an ambient
// value cannot shadow the injected one.
//
// It reads from accountCredentialNames rather than from agentNames on purpose. A
// blanket "drop everything for this agent" would also strip the operator's
// routing and mode configuration, breaking a proxied or Bedrock deployment to
// scope an identity. The cost of the explicit list is that a newly allowlisted
// credential could be forgotten, which is why TestAccountCredentialsAreClassified
// fails when an agentNames entry for a scoped agent is neither classified as a
// credential nor listed as deliberately kept.
func accountScopedNames(agent, configVar string) map[string]struct{} {
	denied := make(map[string]struct{}, len(accountCredentialNames[agent])+1)
	for name := range accountCredentialNames[agent] {
		denied[name] = struct{}{}
	}
	denied[configVar] = struct{}{}
	return denied
}

// accountNonCredentialNames records the allowlisted names for a scoped agent
// that are deliberately NOT identity-bearing, so the classification test can
// tell "reviewed and kept" from "forgotten".
var accountNonCredentialNames = map[string]map[string]struct{}{
	"claude": nameSet(
		"ANTHROPIC_BASE_URL", "CLAUDE_CONFIG_DIR",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	),
	"codex": nameSet(
		"CODEX_HOME", "CODEX_SQLITE_HOME", "CODEX_CA_CERTIFICATE",
	),
	// The config var itself, plus the two cloud-mode selectors — the operator's
	// deployment signal, handled by the cloud-mode refusal above rather than by
	// subtraction, exactly as Claude's Bedrock/Vertex/Foundry selectors are.
	//
	// "Kept" is about this classification only. An operator's selector, which is
	// the one ApplyAccount can see, still produces the refusal — but the selectors
	// are also in accountLateEnvironmentNames, because a repository `.env` can turn
	// a cloud mode on AFTER that refusal has had its look, and a session that
	// silently moved onto Vertex is not the operator's deployment choice being
	// respected (#3609 review).
	// The routing names are classified kept for the taxonomy — they carry
	// no identity of their own — but they are NOT passed through: each sits in
	// accountLateEnvironmentNames or accountLateEnvironmentValues, so the
	// ambient copy is dropped and the name is installed defined (empty for the
	// falsy-safe reads, the first-party default for CODE_ASSIST_ENDPOINT and
	// GOOGLE_CLOUD_UNIVERSE_DOMAIN). A repository `.env` finds every one
	// already set (#7531, #7544 / #7582 review for GOOGLE_CLOUD_UNIVERSE_DOMAIN).
	"gemini": nameSet(
		"GEMINI_CLI_HOME", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_GCA",
		"GOOGLE_GEMINI_BASE_URL", "GOOGLE_VERTEX_BASE_URL",
		"CODE_ASSIST_ENDPOINT", "CODE_ASSIST_API_VERSION",
		"GOOGLE_CLOUD_UNIVERSE_DOMAIN",
	),
}
