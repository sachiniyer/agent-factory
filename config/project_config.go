package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const (
	registeredProjectProbeTimeout = 250 * time.Millisecond
	registeredProjectScanTimeout  = time.Second
)

// ProjectConfig is the machine-local, per-project personal override layer
// (#2216 Phase 5): <AF home>/.agent-factory-projects/<project-id>/config.toml,
// beside the durable identity record project.json. It is the resolver's
// SourceProjectPersonal source and carries ONLY the preference keys the manifest
// admits at that layer.
//
// It sits ABOVE the checked-in in-repo file in precedence
// (built-in < global < shared in-repo < personal project): the shared file is
// the team default, and a machine-local per-project override exists precisely to
// beat that default on this machine. Repo-contract keys (backend, docker, ssh,
// hooks) and global-only keys deliberately do NOT admit this layer, so a personal
// override can never silently rewrite repository reality.
//
// Unlike InRepoConfig it is never checked into a repository — it lives under the
// AF home and is owned by the user, the same as the global config. That is why
// its loader does NOT reject a cloud-credential env-assignment in a
// program_overrides value the way LoadInRepoConfig does: a checked-in file could
// hand a cloned repo your credentials, but this file is yours, exactly like the
// global config that is already allowed to set such a selector.
type ProjectConfig struct {
	// DefaultProgram overrides the agent for sessions in this project. Must be
	// one of tmux.SupportedPrograms.
	DefaultProgram string `toml:"default_program,omitempty"`
	// ProgramOverrides entries merge key-wise over the lower layers: a key set
	// here wins for that agent, other agents' entries still apply.
	ProgramOverrides map[string]string `toml:"program_overrides,omitempty"`
	// DefaultAccounts names, per agent, the credential account this project's
	// sessions run as when the create names none (#3386). Entries merge key-wise
	// over the global map exactly as ProgramOverrides does, so scoping one agent
	// here leaves the others on whatever the global layer said.
	//
	// This is the layer the feature exists for: an account is a personal identity,
	// so "this project runs as my work codex" is a statement about one machine and
	// one person, never about the repository.
	DefaultAccounts map[string]string `toml:"default_accounts,omitempty"`
	// BranchPrefix stays decodable so a stored per-project value keeps this
	// file valid, but it is NOT applied (#4539): the manifest gives
	// branch_prefix global-only precedence, so the field never wins resolution
	// and branch names always come from the global prefix.
	BranchPrefix string `toml:"branch_prefix,omitempty"`
	// OnArchiveCommand overrides the operator-authored archive hook for this
	// project. This file is machine-local under the AF home, never checked in.
	OnArchiveCommand string `toml:"on_archive_command,omitempty"`
	// DefaultBackend overrides the global default_backend for this project
	// (#5571 W10.6); `local` here keeps one project local under a remote global
	// default. The repo's checked-in `backend` still outranks it.
	DefaultBackend string `toml:"default_backend,omitempty"`
	// LimitAccountCandidates replaces the global account-swap candidate list for
	// this project. It is machine-local identity policy, never checked in.
	LimitAccountCandidates []string `toml:"limit_account_candidates,omitempty"`
	// RootAgent stays decodable so a stored [root_agent] table keeps this file
	// valid — the removed feature's keys load but are inert (#8247), and the
	// table is stripped from the allowlist-checked shape before the personal
	// key check so a stale one cannot reject the file.
	RootAgent RootAgent `toml:"root_agent,omitempty"`
	// AccountHandoff is the personal per-project [account_handoff] layer
	// (#6776): the leaves the resolution's MergeTableByField reads come from the
	// file's own shape, so a project can pin just the leaves it overrides. It is
	// machine-local identity policy, never checked in — like
	// limit_account_candidates. The decode is seeded with the compiled defaults
	// before unmarshal so the per-leaf checks see a complete table rather than
	// zero values for unwritten leaves; ordering is checked on the merged
	// result, not here.
	AccountHandoff AccountHandoffConfig `toml:"account_handoff,omitempty"`
	// HookCredentials is the personal per-project [hook_credentials] layer
	// (#5571): whose credentials a provision_cmd sandbox may borrow is
	// identity policy, so it lives beside account_handoff — machine-local,
	// never checked in — and merges leaf-wise over the global table.
	HookCredentials HookCredentialsConfig `toml:"hook_credentials,omitempty"`

	// unknownLeaves lists the structured-table leaves the typed decode dropped
	// because no field matches them; see UnknownLeaves.
	unknownLeaves []InRepoUnknownLeaf

	// setKeys records which top-level keys were present in the file so the
	// resolver can distinguish "set to an empty value" from "absent", exactly as
	// InRepoConfig does.
	setKeys map[string]bool
	// source retains presence and the source path for provenance; the resolver
	// never re-reads the file to explain a value.
	source sourceMetadata
}

// IsSet reports whether the given top-level key was present in the personal
// project config file, even if its value was empty.
func (c *ProjectConfig) IsSet(key string) bool {
	return c != nil && c.setKeys[key]
}

// UnknownLeaves reports the structured-table leaves the personal config's
// typed decode dropped because no field matches them, sorted by table then
// key. Empty for a clean file. Mirrors InRepoConfig.UnknownLeaves so af doctor
// and tests can list personal unknown leaves the same way they list in-repo
// [docker]/[ssh] ones; unlike the warning, which is emitted once per process,
// this is reported on every load.
func (c *ProjectConfig) UnknownLeaves() []InRepoUnknownLeaf {
	if c == nil {
		return nil
	}
	return append([]InRepoUnknownLeaf(nil), c.unknownLeaves...)
}

// projectPersonalAllowedKeys is the manifest-derived allowlist of keys a
// personal project file may declare — the single source of truth, exactly like
// inRepoAllowedKeys. Adding SourceProjectPersonal to a manifest entry admits its
// key here with no second list to maintain.
var projectPersonalAllowedKeys = manifestKeysForSource(SourceProjectPersonal)

// projectPersonalAllowedTableLeaves mirrors inRepoAllowedTableLeaves for the
// structured tables this loader admits. account_handoff is the only
// structured (struct-typed) table whose Sources admit SourceProjectPersonal —
// program_overrides and default_accounts are free-form maps keyed by agent
// name, so their leaves are dynamic, not struct fields — so this map has one
// entry. The set is derived from AccountHandoffConfig's struct tags the same
// way inRepoAllowedTableLeaves derives DockerConfig/SSHConfig leaves, so
// adding a field to the table automatically admits it here. An unknown/typo'd
// leaf earns a loud warn-only warning in parseProjectConfig via the shared
// #4599 warnUnknownTableLeaf machinery, matching the in-repo [docker]/[ssh]
// surface and the global strict probe — without it a typo'd leaf would be
// silently dropped with no diagnostic.
var projectPersonalAllowedTableLeaves = map[string]map[string]bool{
	"account_handoff":  tableLeavesForType(reflect.TypeOf(AccountHandoffConfig{})),
	"hook_credentials": tableLeavesForType(reflect.TypeOf(HookCredentialsConfig{})),
}

// projectDir returns the per-project directory <AF home>/<registry>/<id>,
// validating the id first so it is always safe as a path component.
func projectDir(id string) (string, error) {
	if err := ValidateProjectID(id); err != nil {
		return "", err
	}
	dir, err := projectRegistryDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id), nil
}

// ProjectConfigTomlPath returns the personal project config file path for a
// registered project id. It does not create anything or require the file to
// exist.
func ProjectConfigTomlPath(id string) (string, error) {
	dir, err := projectDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, TomlConfigFileName), nil
}

// LoadProjectConfig reads and validates a project's personal config file.
// Returns (nil, nil) when the project has no personal config file — the same
// "absent layer" contract LoadInRepoConfig uses, so the resolver synthesizes an
// empty presence-only document. A file that exists but cannot be read, parsed,
// or validated is an error, never silently ignored.
func LoadProjectConfig(id string) (*ProjectConfig, error) {
	path, err := ProjectConfigTomlPath(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read personal project config %s: %w", prettyHomePath(path), err)
	}
	cfg, err := parseProjectConfig(data, path)
	if err != nil {
		return nil, err
	}
	// A stored per-project branch_prefix is inert until #4539 — say so once per
	// file per process rather than on every daemon-driven reload. Not every
	// consumer resolves (the migrate sweep and the daemon's session loads read
	// this file directly), so the warning lives at the load itself; the global value it
	// names comes from a strictly read-only load, never a materializing one.
	// The resolver is passed lazily so the once-per-file memo answers before a
	// repeated load re-reads the global config (#5026).
	if cfg.IsSet("branch_prefix") {
		warnProjectBranchPrefixIgnored(path, globalBranchPrefixForLoadWarning)
	}
	return cfg, nil
}

// parseProjectConfig decodes and validates personal-project TOML bytes. It is
// shared by the loader and by the write path's final parse gate, so a written
// file is validated on exactly the rules a read applies.
func parseProjectConfig(data []byte, path string) (*ProjectConfig, error) {
	prettyPath := prettyHomePath(path)
	data = stripUTF8BOM(data)
	if isEffectivelyEmptyToml(data) {
		// A contentless file is valid TOML but never something to declare on
		// purpose; keep the loud contract the global and in-repo loaders use.
		// The write path removes an emptied file rather than leaving one here.
		return nil, fmt.Errorf("personal project config %s is empty; delete it or add valid TOML", prettyPath)
	}
	metadata, err := metadataForSource(data, path, FormatTOML)
	if err != nil {
		return nil, tomlParseError("personal project config "+prettyPath, err)
	}
	if value, present := metadata.shape["auto_yes"]; present {
		// Warn only for a value that changed meaning on upgrade (#2574); strip the
		// key regardless, or the allowlist check below would reject the file for a
		// setting af itself removed.
		warnRemovedAutoYesValue(value, "personal project config "+prettyPath)
		delete(metadata.shape, "auto_yes")
	}
	if value, present := metadata.shape["backlog"]; present {
		// The removed Backlog table (#6662): warn when it did something, strip it
		// either way.
		warnRemovedBacklogValue(value, "personal project config "+prettyPath)
		delete(metadata.shape, "backlog")
	}
	if value, present := metadata.shape["root_agent"]; present {
		// The removed root agent (#8247): the notice fires once per file per
		// process, and the key is stripped from the allowlist-checked shape so
		// a stale table cannot reject the file — it decodes into the inert
		// RootAgent field below, same as any unreferenced field.
		warnRemovedRootAgentValue(value, "personal project config "+prettyPath)
		delete(metadata.shape, "root_agent")
	}
	for key := range metadata.shape {
		if !isProjectPersonalKey(key) {
			return nil, fmt.Errorf("personal project config %s: %q cannot be set per project (allowed keys: %s)",
				prettyPath, key, strings.Join(projectPersonalAllowedKeys, ", "))
		}
	}

	// Warn on unknown/typo'd leaves under the personal structured tables —
	// the same #4599 machinery the in-repo loader uses for [docker]/[ssh].
	// The top-level allowlist above admits these tables, but the typed decode
	// below uses Go's non-strict unmarshalling, which silently discards any
	// leaf not on the struct. A hand-edited `modde = 'live'` would otherwise
	// parse with err = nil and yield a present-but-contributing-nothing leaf
	// with no diagnostic: the global surface already warns via its strict
	// DisallowUnknownFields probe, so the personal layer was the one surface
	// with no leaf-level check. Walk each allowed table's sub-table and warn
	// via warnUnknownTableLeaf for any leaf not in the struct-tag-derived
	// allowlist. Per the owner's "warn now, reject later" decision the config
	// still loads; only the silent drop of genuine typos is removed. The
	// memoized one-per-(file,table,leaf) warning avoids repeating on the
	// daemon's repeated loads. Case folding matches the typed decoder: the
	// shape key's casing is preserved from the file, the lookup lowercases
	// it so a spelling the decode accepts loads cleanly and the warning lands
	// on genuine typos.
	var unknownLeaves []InRepoUnknownLeaf
	for table, allowed := range projectPersonalAllowedTableLeaves {
		raw, present := metadata.shape[table]
		if !present {
			continue
		}
		sub, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		for leaf := range sub {
			if !allowed[strings.ToLower(leaf)] {
				unknownLeaves = append(unknownLeaves, warnUnknownTableLeaf("personal project config", "personal", prettyPath, table, leaf, allowed))
			}
		}
	}

	cfg := ProjectConfig{
		AccountHandoff:  defaultAccountHandoffConfig(),
		HookCredentials: defaultHookCredentialsConfig(),
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, tomlParseError("personal project config "+prettyPath, err)
	}
	presentKeys := make(map[string]bool, len(metadata.shape))
	for key := range metadata.shape {
		presentKeys[key] = true
	}
	cfg.setKeys = presentKeys
	cfg.source = metadata
	cfg.unknownLeaves = sortInRepoUnknownLeaves(unknownLeaves)

	if cfg.IsSet("default_program") {
		if err := ValidateProgramEnum(
			fmt.Sprintf("Config issue in %s: default_program", prettyPath),
			"default_program",
			cfg.DefaultProgram,
			"",
		); err != nil {
			return nil, err
		}
	}
	for key, value := range cfg.ProgramOverrides {
		if err := ValidateProgramEnum(
			fmt.Sprintf("Config issue in %s: program_overrides key", prettyPath),
			"program_overrides key",
			key,
			value,
		); err != nil {
			return nil, err
		}
	}

	if err := validateDefaultAccounts(
		fmt.Sprintf("Config issue in %s", prettyPath), cfg.DefaultAccounts); err != nil {
		return nil, err
	}

	// The same shape warning (#3566), beside the same key check above. This layer
	// admits program_overrides and its own on_archive_command, and sits ABOVE the
	// in-repo file in precedence — so when it sets a key, its value is the one
	// that actually runs, and this is the warning the operator needs.
	shellValues := shellValueSet{}
	shellValues.addMap("program_overrides", cfg.ProgramOverrides, nil, "")
	shellValues.add("on_archive_command", cfg.OnArchiveCommand)
	shellValues.add("hook_credentials.push_token_command", cfg.HookCredentials.PushTokenCommand)
	shellValues.warnExecSeparator(prettyPath)

	normalizedCandidates, err := normalizeLimitAccountCandidates(cfg.LimitAccountCandidates)
	if err != nil {
		return nil, fmt.Errorf("Config issue in %s: %w", prettyPath, err)
	}
	cfg.LimitAccountCandidates = normalizedCandidates
	// Per-leaf validation only — never ordering. A personal file's unwritten
	// leaves inherit from the global layer, not the compiled defaults, so
	// checking prefer_below < move_idle < wall against the seeded defaults
	// would reject an override that is valid in context and still miss two
	// individually-valid layers merging into an invalid chain. Ordering binds
	// the EFFECTIVE table and is checked on the merged result in
	// materializeResolution.
	if err := validateAccountHandoffFields(cfg.AccountHandoff); err != nil {
		return nil, fmt.Errorf("Config issue in %s: %w", prettyPath, err)
	}
	if err := validateHookCredentials(cfg.HookCredentials); err != nil {
		return nil, fmt.Errorf("Config issue in %s: %w", prettyPath, err)
	}
	return &cfg, nil
}

func isProjectPersonalKey(key string) bool {
	for _, k := range projectPersonalAllowedKeys {
		if key == k {
			return true
		}
	}
	return false
}

// projectForRoot finds the project whose checkout marker belongs to root. The
// marker is the registry's identity evidence; a last-known path is not proof
// when another checkout can replace it in place.
func projectForRoot(root string) (Project, bool, error) {
	return projectForWorkspace(root)
}

// projectForRepo finds a registered project by the requesting workspace's
// checkout marker. Bare linked worktrees share the common directory that owns
// that marker, while two clones at the same path have different markers.
func projectForRepo(repo *RepoContext) (Project, bool, error) {
	return projectForRepoContext(context.Background(), repo)
}

func projectForRepoContext(ctx context.Context, repo *RepoContext) (Project, bool, error) {
	if repo == nil {
		return Project{}, false, nil
	}
	return projectForWorkspaceContext(ctx, repo.WorkspacePath())
}

// projectRegistryReadError distinguishes an unreadable registry (which ordinary
// config resolution may degrade for compatibility) from a checkout-identity
// probe that failed. The latter is an unknown answer and must propagate.
type projectRegistryReadError struct {
	err error
}

func (e *projectRegistryReadError) Error() string { return "read project registry: " + e.err.Error() }
func (e *projectRegistryReadError) Unwrap() error { return e.err }

func isProjectRegistryReadError(err error) bool {
	var target *projectRegistryReadError
	return errors.As(err, &target)
}

// checkoutMarkerProbeError preserves an UNKNOWN checkout-identity observation
// through the project lookup instead of collapsing it into marker absence.
type checkoutMarkerProbeError struct {
	err        error
	completion <-chan struct{}
}

func (e *checkoutMarkerProbeError) Error() string { return e.err.Error() }
func (e *checkoutMarkerProbeError) Unwrap() error { return e.err }

// CheckoutMarkerProbeCompletion returns the completion of an uncancellable
// checkout-marker read that outlived its caller's deadline. A long-lived
// caller can retain its own single-flight until this closes; nil means no read
// remains in flight.
func CheckoutMarkerProbeCompletion(err error) <-chan struct{} {
	var target *checkoutMarkerProbeError
	if errors.As(err, &target) {
		return target.completion
	}
	return nil
}

type checkoutMarkerReadResult struct {
	id     string
	exists bool
	err    error
}

type checkoutMarkerReadFlight struct {
	done              chan struct{}
	result            checkoutMarkerReadResult
	beforeWakeForTest func()
}

// checkoutMarkerReadFlights bounds an unavailable marker path to one
// uncancellable os.ReadFile. Callers may time out independently, but a later
// probe joins the parked read instead of stranding another goroutine.
var checkoutMarkerReadFlights sync.Map

func checkoutMarkerRead(path string) *checkoutMarkerReadFlight {
	flight := &checkoutMarkerReadFlight{done: make(chan struct{})}
	actual, loaded := checkoutMarkerReadFlights.LoadOrStore(path, flight)
	if loaded {
		return actual.(*checkoutMarkerReadFlight)
	}
	go completeCheckoutMarkerRead(path, flight)
	return flight
}

func completeCheckoutMarkerRead(path string, flight *checkoutMarkerReadFlight) {
	flight.result.id, flight.result.exists, flight.result.err = readCheckoutID(path)
	// Remove the completed result before publishing it. A waiter awakened by
	// done may immediately re-probe after a checkout replacement; leaving this
	// flight discoverable until after close would let that revalidation consume
	// the old checkout's marker result.
	checkoutMarkerReadFlights.CompareAndDelete(path, flight)
	if flight.beforeWakeForTest != nil {
		flight.beforeWakeForTest()
	}
	close(flight.done)
}

func projectForWorkspace(root string) (Project, bool, error) {
	return projectForWorkspaceContext(context.Background(), root)
}

func projectForWorkspaceContext(parent context.Context, root string) (Project, bool, error) {
	if root == "" {
		return Project{}, false, nil
	}
	projects, err := listProjectsWithoutRootProbes()
	if err != nil {
		return Project{}, false, &projectRegistryReadError{err: err}
	}
	// The checkout probe only exists to match this workspace against a
	// registered project. With none registered there is nothing for its answer
	// to match, so the lookup is settled — absent — before any git runs. Asking
	// anyway let a slow probe turn that knowable absence into an unknown, and an
	// unknown refuses the user's launches (#7077).
	if len(projects) == 0 {
		return Project{}, false, nil
	}
	ctx, cancel := context.WithTimeout(parent, registeredProjectScanTimeout)
	defer cancel()
	checkoutID, ok, err := checkoutIDForWorkspaceContext(ctx, root)
	if err != nil {
		return Project{}, false, err
	}
	if !ok {
		return Project{}, false, nil
	}
	var matched Project
	for _, project := range projects {
		if project.CheckoutID != checkoutID {
			continue
		}
		if matched.ID != "" {
			return Project{}, false, fmt.Errorf("checkout marker %s matches multiple registered projects %s and %s", checkoutID, matched.ID, project.ID)
		}
		matched = project
	}
	return matched, matched.ID != "", nil
}

func listProjectsWithoutRootProbes() ([]Project, error) {
	dir, err := projectRegistryDir()
	if err != nil {
		return nil, err
	}
	records, err := loadProjectRecords(dir)
	if err != nil {
		return nil, err
	}
	projects := make([]Project, 0, len(records))
	for _, record := range records {
		projects = append(projects, Project{
			ID: record.ID, CheckoutID: record.CheckoutID, Root: record.Root,
			RelativeRoot: record.RelativeRoot,
		})
	}
	return projects, nil
}

func checkoutIDForWorkspaceContext(parent context.Context, root string) (string, bool, error) {
	// One attempt gets a fixed probe slice of the caller's budget; a slice that
	// lapses while the caller's own deadline is still live failed an attempt,
	// not the lookup — slow is not absent (#6746). The retry runs under the
	// caller's remaining budget rather than another fixed slice: the slice
	// already proved too short, and the scan's spare time is exactly what a
	// loaded box needs. A boundless caller (context.Background) stated no
	// budget to spend, so it keeps the single-attempt contract — the probe
	// error's completion channel is how it waits on a parked read anyway.
	ctx, cancel := context.WithTimeout(parent, registeredProjectProbeTimeout)
	id, ok, err := checkoutIDProbeAttempt(ctx, parent, root)
	cancel()
	if err != nil && errors.Is(err, context.DeadlineExceeded) && callerBudgetRemains(parent) {
		id, ok, err = checkoutIDProbeAttempt(parent, parent, root)
	}
	if err == nil {
		return id, ok, nil
	}
	// Git's answer is not the only way to settle the marker question: a path
	// with no .git entry cannot be a checkout at all, so it carries no
	// checkout marker. That is independent filesystem evidence, the same
	// shortcut projectRootHasCheckoutIDContext takes when its binding probe
	// fails — a registered project's root always has a .git entry. The stat
	// is parked and waited on under the caller's remaining budget like the
	// marker read itself: a workspace on an unresponsive filesystem must not
	// turn this last observation into an unbounded in-process block. When it
	// cannot answer in time — and on every other outcome — the probe's
	// unknown stays unknown and propagates.
	wait := parent
	if _, bounded := wait.Deadline(); !bounded {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(wait, registeredProjectProbeTimeout)
		defer cancel()
	}
	obs := observeWorkspaceGitEntry(root)
	select {
	case <-obs.done:
	case <-wait.Done():
		select {
		case <-obs.done:
		default:
			return "", false, err
		}
	}
	if errors.Is(obs.err, os.ErrNotExist) {
		return "", false, nil
	}
	return "", false, err
}

// callerBudgetRemains reports whether the caller's context is both bounded and
// still live — the only state in which spending more of its budget is honest.
// A boundless caller stated no budget, and an expired one has none left.
func callerBudgetRemains(ctx context.Context) bool {
	_, bounded := ctx.Deadline()
	return bounded && ctx.Err() == nil
}

// workspaceGitEntryFlights bounds an unresponsive .git observation to one
// uncancellable os.Lstat per root — the same contract
// checkoutMarkerReadFlights gives marker reads. Callers may time out
// independently, and a later probe joins the parked stat instead of stranding
// another goroutine on the same dead filesystem.
var workspaceGitEntryFlights sync.Map

type workspaceGitEntryObservation struct {
	done chan struct{}
	err  error
}

func observeWorkspaceGitEntry(root string) *workspaceGitEntryObservation {
	obs := &workspaceGitEntryObservation{done: make(chan struct{})}
	actual, loaded := workspaceGitEntryFlights.LoadOrStore(root, obs)
	if loaded {
		return actual.(*workspaceGitEntryObservation)
	}
	go func() {
		if workspaceGitEntryHookForTest != nil {
			workspaceGitEntryHookForTest()
		}
		_, obs.err = os.Lstat(filepath.Join(root, ".git"))
		// Delete before waking waiters, same as the marker flight: a waiter
		// that immediately re-probes must not consume this stale observation.
		workspaceGitEntryFlights.CompareAndDelete(root, obs)
		close(obs.done)
	}()
	return obs
}

func checkoutIDProbeAttempt(ctx, parent context.Context, root string) (string, bool, error) {
	commonDir, err := checkoutCommonDir(ctx, root)
	if err != nil {
		return "", false, checkoutMarkerProbeFailure(ctx, root, err)
	}
	if commonDir == "" || strings.Contains(commonDir, "\n") {
		return "", false, nil
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root, commonDir)
	}
	markerName, err := checkoutMarkerName()
	if err != nil {
		return "", false, err
	}
	flight := checkoutMarkerRead(filepath.Join(commonDir, checkoutMarkerDirName, markerName))
	id, ok, err := awaitCheckoutMarkerRead(ctx, root, flight)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !callerBudgetRemains(parent) {
		return id, ok, err
	}
	// The probe's slice lapsed with the uncancellable read still parked: the
	// deadline ended this attempt's wait, never the read. Spend the caller's
	// remaining budget on the answer already in flight rather than reporting
	// it dead and leaving the next probe to wait on the same read anyway
	// (#6746).
	return awaitCheckoutMarkerRead(parent, root, flight)
}

// checkoutCommonDir is `git rev-parse --git-common-dir` for root, answered
// without git for a remembered main working tree, whose common dir is its own
// .git (isCachedMainRepoRoot, #6976).
func checkoutCommonDir(ctx context.Context, root string) (string, error) {
	if filepath.IsAbs(root) {
		hit, err := isCachedMainRepoRoot(ctx, root)
		if err != nil {
			return "", err
		}
		if hit {
			return filepath.Join(filepath.Clean(root), ".git"), nil
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--git-common-dir")
	// This probe runs under registeredProjectProbeTimeout inside the caller's
	// own budget, so its drain allowance is derived from that deadline rather
	// than from the unbounded default (#3503).
	cmd.WaitDelay = repoProbeWaitDelay(ctx)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return trimGitOutputLine(out), nil
}

// awaitCheckoutMarkerRead waits on one parked marker read under waitCtx. The
// read is uncancellable, so the deadline ends only the WAIT — the returned
// error still carries the flight's completion, the caller's handle for
// listening longer. A read finishing as the deadline lands wins: its result
// is preferred over reporting the tie as a timeout.
func awaitCheckoutMarkerRead(waitCtx context.Context, root string, flight *checkoutMarkerReadFlight) (string, bool, error) {
	select {
	case <-flight.done:
		return checkoutMarkerFlightResult(flight)
	case <-waitCtx.Done():
		select {
		case <-flight.done:
			return checkoutMarkerFlightResult(flight)
		default:
			return "", false, &checkoutMarkerProbeError{
				err:        fmt.Errorf("read checkout marker for %s: %w", root, waitCtx.Err()),
				completion: flight.done,
			}
		}
	}
}

func checkoutMarkerFlightResult(flight *checkoutMarkerReadFlight) (string, bool, error) {
	marker := flight.result
	if marker.err != nil {
		return "", false, &checkoutMarkerProbeError{err: marker.err}
	}
	return marker.id, marker.exists, nil
}

func checkoutMarkerProbeFailure(ctx context.Context, root string, err error) error {
	classified := markUnansweredProbe(ctx, err)
	return &checkoutMarkerProbeError{
		err: fmt.Errorf("inspect checkout marker location for %s: %w", root, classified),
	}
}

// ResolveRegisteredProjectRepoID returns the repository identity for a durable
// project only when Git recognizes its exact recorded workspace and its
// checkout marker still matches. It rejects upward resolution after a nested
// checkout disappears and replacement checkouts at a reused path.
func ResolveRegisteredProjectRepoID(parent context.Context, project Project) (string, bool) {
	repo, ok := ResolveRegisteredProjectRepo(parent, project)
	if !ok {
		return "", false
	}
	return repo.ID, true
}

// ResolveRegisteredProjectRepo returns the complete repository context for a
// durable project only when the exact registered workspace and checkout marker
// still agree. Keeping the identity root with the ID matters for bare
// repositories addressed through linked worktrees.
func ResolveRegisteredProjectRepo(parent context.Context, project Project) (*RepoContext, bool) {
	ctx, cancel := context.WithTimeout(parent, registeredProjectProbeTimeout)
	defer cancel()
	root := project.Root
	repo, err := RepoFromPathContext(ctx, root)
	if err != nil {
		return nil, false
	}
	// A registered root is identity evidence only when Git still recognizes that
	// exact workspace. If a nested checkout disappears, resolving its old path
	// may discover an enclosing repository; never lend the nested registration's
	// personal config to that ancestor.
	if filepath.Clean(repo.WorkspacePath()) != filepath.Clean(root) {
		return nil, false
	}
	checkoutID, ok, err := checkoutIDForWorkspaceContext(ctx, root)
	if err != nil {
		return nil, false
	}
	if !ok || checkoutID != project.CheckoutID {
		return nil, false
	}
	return repo, true
}

// WithProjectConfigLockForRoot runs fn while holding the personal config file
// lock for the registered project rooted at root. An unregistered root has no
// supported personal-project writer, so fn runs without a lock. Registry,
// checkout-identity, and lock failures are returned before fn runs.
//
// Identity-changing operations use this to keep their final personal-policy
// read and in-memory identity selection atomic with af config set/unset
// --project. The durable identity checkpoint is deliberately NOT inside the
// atomic region: it runs after this lock is released so its persist can take
// the per-repo start lock without spanning the fence <-> start-lock order
// (#6874), and the pre-spawn re-admission covers the window that opens
// (#6880). The ordinary resolver intentionally remains a point-in-time read.
func WithProjectConfigLockForRoot(root string, fn func() error) error {
	project, found, err := projectForRoot(root)
	if err != nil {
		return err
	}
	if !found {
		return fn()
	}
	path, err := ProjectConfigTomlPath(project.ID)
	if err != nil {
		return err
	}
	return WithFileLock(path, fn)
}

// ResolveProjectSelector resolves a `--project` selector — a prj_ id or a
// filesystem path — to a registered project. It never registers or mutates: a
// path is normalized to its canonical checkout root (so any subdirectory selects
// the whole project) and matched against the registry read-only. An unregistered
// or unknown target is an actionable error naming `af projects add`, never
// a silent fall-through to the global value.
func ResolveProjectSelector(selector string) (Project, error) {
	if strings.TrimSpace(selector) == "" {
		return Project{}, fmt.Errorf("a project selector (a prj_ id or a repository path) is required")
	}
	projects, err := ListProjects()
	if err != nil {
		return Project{}, err
	}
	if projectIDPattern.MatchString(selector) {
		for _, p := range projects {
			if p.ID == selector {
				return p, nil
			}
		}
		return Project{}, fmt.Errorf("no registered project has id %s; run `af projects list` to see registered projects", selector)
	}
	binding, err := resolveProjectBinding(selector)
	if err != nil {
		if RepoProbeUnanswered(err) {
			return Project{}, fmt.Errorf("%q is not a registered project, and %s: %w", selector, RepoProbeUnansweredClaim("the path", selector), err)
		}
		return Project{}, fmt.Errorf("%q is not a registered project and is not inside a git repository: %w", selector, err)
	}
	for _, p := range projects {
		if sameProjectPath(p.Root, binding.root) {
			return p, nil
		}
	}
	checkoutID, markerExists, err := readCheckoutID(binding.checkoutMarkerPath)
	if err != nil {
		return Project{}, err
	}
	if markerExists {
		for _, p := range projects {
			if sameProjectIdentity(checkoutID, binding.relativeRoot, p.CheckoutID, p.RelativeRoot) {
				// A recorded root that no longer carries this checkout's
				// marker cannot host a competing copy, so it is not a
				// duplicate even when its path has been reused by an
				// unrelated git repository with a different common
				// directory. The registry's own writers gate the
				// duplicate-marker verdict on this same prescreen
				// (oldRootHasMarker); the selector matches and never
				// mutates, so it must not refuse what they accept.
				oldRootHasMarker, err := projectRootHasCheckoutID(p.Root, checkoutID)
				if err != nil {
					return Project{}, fmt.Errorf("checkout marker %s matches project %s, but af could not confirm whether the recorded root %s still hosts it: %w", checkoutID, p.ID, p.Root, err)
				}
				if oldRootHasMarker {
					competes, err := projectRootCompetesByGitCommonDir(p.Root, binding.gitCommonDir)
					if err != nil {
						return Project{}, fmt.Errorf("checkout marker %s matches project %s, but af could not confirm whether the recorded root %s still hosts it: %w", checkoutID, p.ID, p.Root, err)
					}
					if competes {
						return Project{}, fmt.Errorf("checkout marker %s appears at both %s and %s — move or remove one copy; af will not choose between them", checkoutID, p.Root, binding.root)
					}
				}
				return p, nil
			}
		}
	}
	return Project{}, fmt.Errorf("%s is not a registered project — run `af projects add %s` first, then set per-project config",
		binding.root, selector)
}

// workspaceGitEntryHookForTest delays the parked .git stat inside
// observeWorkspaceGitEntry, standing in for a workspace on an unresponsive
// filesystem — the shape no local path can reproduce.
var workspaceGitEntryHookForTest func()
