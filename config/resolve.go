package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pelletier/go-toml/v2"

	"github.com/sachiniyer/agent-factory/internal/hashutil"
	"github.com/sachiniyer/agent-factory/log"
)

// inRepoHashFileName is the per-repo state file holding the sha256 of the
// last in-repo config content that was announced in the log. Observability
// only — it gates nothing.
const inRepoHashFileName = "inrepo-config-hash"

// legacyDeprecationLogged dedupes the legacy-location deprecation warning to
// once per repo per process.
var legacyDeprecationLogged sync.Map

// retainedLegacyBareRepoConfigLogged dedupes the ambiguity warning for a
// pre-#3358 parent-keyed config to once per corrected repository identity.
var retainedLegacyBareRepoConfigLogged sync.Map

// resetRetainedLegacyBareRepoConfigWarnings clears that memo. captureLog calls
// it so a test asserting the warning is not silenced by an earlier test in the
// same process that happened to use the same repo and legacy identity.
func resetRetainedLegacyBareRepoConfigWarnings() {
	retainedLegacyBareRepoConfigLogged.Clear()
}

// ResolvedConfig is effective configuration plus the provenance produced by
// the same manifest-driven pass. Every consumer of per-repo configuration
// (programs, remote hooks, post-worktree commands) must go through this file's
// ResolveConfig or ResolveConfigForRepoInspection entry point rather than reading
// source files directly, so precedence and scoping stay uniform.
type ResolvedConfig struct {
	// Config carries the effective app-level fields. DefaultProgram and
	// ProgramOverrides may have been overridden/merged from the in-repo
	// file; the global-only fields (e.g. AutoUpdate, DaemonPollInterval,
	// BranchPrefix, DetachKeys — the manifest's full sourceGlobalOnly set)
	// always come from the global config because LoadInRepoConfig rejects them
	// per-repo. BranchPrefix additionally ignores the personal-project layer
	// until #4539: a stored per-project value is kept but never wins.
	Config

	// PostWorktreeCommands are the effective post-worktree hooks: the
	// in-repo value when its key is present (even empty), otherwise the
	// legacy ~/.agent-factory/repos/<id>/config.json value.
	PostWorktreeCommands []string `config:"post_worktree_commands"`
	// SetupCommands are the effective daemon-side setup hook entries (#6667).
	// In-repo only: a checked-in command never runs from the legacy per-repo
	// config or the global file.
	SetupCommands []string `config:"setup_commands"`
	// RemoteHooks is the effective remote hook backend config, with the
	// same in-repo-then-legacy resolution as PostWorktreeCommands. Command
	// values that were relative filesystem paths have been rewritten to
	// absolute paths under repoRoot (#834); consumers can exec them without
	// caring about the process cwd.
	RemoteHooks *RemoteHooks `config:"remote_hooks"`

	// Backend is the effective `backend` runtime selector (#1592 Phase 4 PR3):
	// one of local|docker|ssh|hook, empty meaning local. In-repo only — there
	// is no legacy per-repo location for it. Validated by the session package
	// when it resolves the runtime, not here.
	Backend string `config:"backend"`
	// Docker/SSH parameterize the docker/ssh runtimes; non-nil only when the
	// repo's in-repo config declares the corresponding section.
	Docker *DockerConfig `config:"docker"`
	SSH    *SSHConfig    `config:"ssh"`

	// ProjectRoot is empty for ResolveGlobalConfig and is the repository root
	// supplied to ResolveConfig. Presentation code may replace it with an
	// equivalent lexical spelling through RebaseProjectPathsForDisplay.
	ProjectRoot string `json:"-" toml:"-"`

	// InRepoConfigFile is the repo-relative filename selected by the loader.
	// It stays empty when no in-repo file was loaded.
	InRepoConfigFile string `json:"-" toml:"-"`

	// Resolution is produced by the same manifest-driven pass that populated
	// the effective fields above. Renderers consume it directly; they never
	// reconstruct precedence from the finished Config.
	Resolution []ResolvedValue `json:"-" toml:"-"`
}

// ResolveGlobalConfig resolves the built-in and global layers only. It backs
// the historical global `af config get/list` contract while still returning
// presence-aware provenance for --explain.
func ResolveGlobalConfig() (*ResolvedConfig, error) {
	if policy := activeAgentPolicy(); policy != nil {
		return &ResolvedConfig{Config: *policy.globalConfig()}, nil
	}
	global, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	documents, err := globalResolutionDocuments(global)
	if err != nil {
		return nil, err
	}
	return materializeResolution(global, "", Manifest(), documents, false)
}

// ResolveConfig returns effective configuration and provenance for repoRoot
// (normally the main worktree root from RepoFromPath or CurrentRepo). It also
// records the existing per-repo load observation for command-bearing checked-in
// config. Inspection-only callers must use ResolveConfigForRepoInspection so a
// read cannot create that durable state.
func ResolveConfig(repoRoot string) (*ResolvedConfig, error) {
	return resolveConfig(repoRoot, recordInRepoLoadObservation)
}

// ResolveConfigForRepo resolves repo-keyed legacy state against the identity
// root while reading checked-in and personal config from the requesting
// workspace. The distinction matters for a bare repository's linked worktree:
// the bare directory owns identity but has no checked-out files.
func ResolveConfigForRepo(repo *RepoContext) (*ResolvedConfig, error) {
	return resolveConfigForRepo(repo, recordInRepoLoadObservation)
}

// boundedRepoResolve serializes in-flight bounded resolutions per repository.
// A read wedged on a dead mount cannot be killed mid-syscall, so without
// serialization every form open after a timeout would stack another abandoned
// worker on the same files; retries instead wait on the one in-flight resolve
// and bound only their own wait (#4889 review).
//
// It is deliberately NOT singleflight's result sharing: a caller that joins an
// in-flight flight predating its own call would accept a snapshot that can
// precede the config change this read exists to observe (#4889 review). A
// joiner waits for the flight to FINISH — the pileup cap is the point — then
// loops: every flight it can join on a later pass began after the call, so the
// result is as live as its own read would have been. A completed flight is
// removed before its result is published, so a caller can never attach to a
// resolved flight's stale channel.
// A flight BROADCASTS its outcome: done is closed (not sent on) after out is
// set, so every waiter observing the close reads the same result — a channel
// send would wake exactly one waiter and strand the rest until ctx expiry
// (#4889 review). The close synchronizes-before every observing read, so out
// needs no other guard.
type repoResolveFlight struct {
	done chan struct{}
	out  repoResolveOutcome
	// Callers parked on done — tests read it to prove a join attached before
	// releasing the flight, so the re-read path runs under a real pileup.
	waiters atomic.Int32
}

type repoResolveOutcome struct {
	val *ResolvedConfig
	err error
}

var (
	repoResolveFlightsMu sync.Mutex
	repoResolveFlights   = map[string]*repoResolveFlight{}
)

// resolveRepoForBound is the resolve a bounded flight performs, taken out to a
// var so tests can watch how many workers a wedge accumulates.
var resolveRepoForBound = func(repo *RepoContext) (*ResolvedConfig, error) {
	return resolveConfigForRepo(repo, recordInRepoLoadObservation)
}

// ResolveConfigForRepoContext is ResolveConfigForRepo bounded by ctx: the git
// subprocesses inside a RepoContext already carry their own deadlines, but the
// resolution itself is ordinary file I/O — global/legacy/checked-in/personal
// TOML — that an unavailable mount can stall indefinitely. A caller that must
// answer (the TUI's off-loop refresh) bounds the read here (#4889 review).
// It adds the per-repo flight above so a wedged read never multiplies workers; the
// observation record is kept because this is the runtime, not inspection,
// resolve — a worker that finishes after its callers timed out recorded a
// load that genuinely happened.
func ResolveConfigForRepoContext(ctx context.Context, repo *RepoContext) (*ResolvedConfig, error) {
	return boundedRepoResolve(ctx, repo, false)
}

// resolveRepoForBoundStrict is resolveRepoForBound with the personal policy
// required: an unreadable project registry fails the resolve instead of
// degrading to "no personal layer".
var resolveRepoForBoundStrict = func(repo *RepoContext) (*ResolvedConfig, error) {
	resolved, err := resolveConfigRootsWithOptions(repo.IdentityPath(), repo.WorkspacePath(),
		recordInRepoLoadObservation, resolveOptions{requirePersonalPolicy: true})
	if err != nil {
		return nil, err
	}
	warnRetainedLegacyBareRepoConfig(repo)
	return resolved, nil
}

// ResolveConfigForRepoContextStrict is ResolveConfigForRepoContext for a
// decision that needs the COMPLETE personal policy — which GitHub credential
// a project's sandboxes are lent, and whether they are lent one at all
// (#8655, review on #8662). The ordinary resolve degrades an unreadable
// project registry to "no personal layer", which there would silently drop a
// project's narrow push token source (lending the daemon's login instead) or
// its push = false over a global push = true. Here an incomplete read is an
// error, as for ResolveConfigForIdentityDecisionFromGlobal. It shares the
// per-repository flight bound, keyed apart from the ordinary resolve so the
// two never answer each other's callers.
func ResolveConfigForRepoContextStrict(ctx context.Context, repo *RepoContext) (*ResolvedConfig, error) {
	return boundedRepoResolve(ctx, repo, true)
}

func boundedRepoResolve(ctx context.Context, repo *RepoContext, strict bool) (*ResolvedConfig, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context is required for bounded repo resolution")
	}
	if repo == nil {
		return nil, fmt.Errorf("repo context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("resolve repository config: %w", err)
	}
	key := repo.IdentityPath() + "\x00" + repo.WorkspacePath()
	if strict {
		key += "\x00strict"
	}
	firstJoin := true
	for {
		// A joiner that wakes to a dead ctx must not spawn a fresh worker for
		// the required re-read — the worker ignores ctx and would run for a
		// result nobody waits on (#4889 review).
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("resolve repository config: %w", err)
		}
		repoResolveFlightsMu.Lock()
		flight, joined := repoResolveFlights[key]
		if !joined {
			flight = &repoResolveFlight{done: make(chan struct{})}
			repoResolveFlights[key] = flight
			resolve := resolveRepoForBound // seam read at spawn: the flight may be abandoned by its waiter
			if strict {
				resolve = resolveRepoForBoundStrict
			}
			go func() {
				val, err := resolve(repo)
				repoResolveFlightsMu.Lock()
				delete(repoResolveFlights, key)
				repoResolveFlightsMu.Unlock()
				flight.out = repoResolveOutcome{val, err}
				close(flight.done)
			}()
		}
		repoResolveFlightsMu.Unlock()

		flight.waiters.Add(1)
		select {
		case <-flight.done:
			if joined && firstJoin {
				// The flight predates this call — its snapshot can precede a
				// change this read exists to observe. Wait done; read again.
				firstJoin = false
				continue
			}
			return flight.out.val, flight.out.err
		case <-ctx.Done():
			// A completed read is an answer even if its caller's deadline
			// became ready at the same instant — unless the flight predates
			// this call, whose stale snapshot the loop still owes a
			// replacement for and the expired ctx will not wait through.
			select {
			case <-flight.done:
				if !(joined && firstJoin) {
					return flight.out.val, flight.out.err
				}
			default:
			}
			return nil, fmt.Errorf("resolve repository config: %w", ctx.Err())
		}
	}
}

// ResolveConfigForRepoInspection is ResolveConfigForRepo without the durable
// in-repo load observation.
func ResolveConfigForRepoInspection(repo *RepoContext) (*ResolvedConfig, error) {
	return resolveConfigForRepo(repo, suppressInRepoLoadObservation)
}

// ResolveConfigForRepoInspectionWithGlobal is the fully read-only, complete
// inspection path for callers that already loaded the global layer without
// migrations or materialization. Passing that snapshot prevents a nested
// resolve from re-entering LoadConfig while preserving the same repo/personal
// precedence. An unreadable personal lookup is unknown, never an empty layer.
func ResolveConfigForRepoInspectionWithGlobal(repo *RepoContext, global *Config) (*ResolvedConfig, error) {
	return resolveConfigForRepoInspectionWithGlobalAndPersonal(repo, global, nil, true)
}

// ResolveConfigForRepoInspectionWithGlobalNonStrict is the read-only,
// already-loaded-global inspection path that matches the runtime resolve's
// non-strict project-registry semantics (ResolveConfigForRepo): an unreadable
// personal/project-registry record degrades to "no personal layer" with a
// warning instead of failing the resolve, so one bad record does not break
// resolution for every repo. Callers that diagnose the same command a session
// will actually launch — `af doctor` — use this so the doctor does not report
// an actionable config failure for a repo session creation can still launch
// in. Callers that need the COMPLETE candidate policy (credential selection)
// must stay on the strict ResolveConfigForRepoInspectionWithGlobal.
func ResolveConfigForRepoInspectionWithGlobalNonStrict(repo *RepoContext, global *Config) (*ResolvedConfig, error) {
	return resolveConfigForRepoInspectionWithGlobalAndPersonal(repo, global, nil, false)
}

func resolveConfigForRepoInspectionWithGlobalAndPersonal(repo *RepoContext, global *Config, personal *sourceDocument, strict bool) (*ResolvedConfig, error) {
	if repo == nil {
		return nil, fmt.Errorf("repo context is required")
	}
	if global == nil {
		return nil, fmt.Errorf("global config snapshot is required for read-only repo inspection")
	}
	prepared, err := prepareGlobalConfigSnapshot(global)
	if err != nil {
		return nil, err
	}
	resolved, err := resolveConfigRootsWithOptions(
		repo.IdentityPath(), repo.WorkspacePath(), suppressInRepoLoadObservation,
		resolveOptions{global: prepared, requirePersonalPolicy: strict, personalDocument: personal},
	)
	if err != nil {
		return nil, err
	}
	warnRetainedLegacyBareRepoConfig(repo)
	return resolved, nil
}

// ResolveConfigForIdentityDecisionFromGlobal resolves the same effective config
// as ResolveConfigForRepoInspection over an already-loaded global snapshot, but
// refuses to ignore an unreadable personal-project layer.
//
// Automatic credential selection needs the COMPLETE candidate policy. Every
// other caller degrades an unreadable project registry to "no personal layer"
// (see projectPersonalDocumentFromLookup) because one bad record must not break
// session creation everywhere. Here that degradation is the wrong trade: a
// project whose personal layer narrows or clears the global candidate list would
// silently inherit the global list instead, and af would move work onto an
// identity the user did not authorize for this project. An incomplete read is a
// refusal.
//
// The global snapshot is passed rather than loaded so one decision cannot be
// split across two config generations: the caller has already gated on
// limit_auto_resume from its own frozen snapshot.
func ResolveConfigForIdentityDecisionFromGlobal(repoRoot string, global *Config) (*ResolvedConfig, error) {
	global, err := prepareGlobalConfigSnapshot(global)
	if err != nil {
		return nil, err
	}
	return resolveConfigRootsWithOptions(repoRoot, repoRoot, suppressInRepoLoadObservation, resolveOptions{
		global:                global,
		requirePersonalPolicy: true,
	})
}

// prepareGlobalConfigSnapshot makes an in-memory global config usable as a
// resolution layer. A Config handed over by a running daemon carries no source
// metadata, and the manifest resolver needs one to attribute provenance, so this
// re-encodes the snapshot and attaches its own. A snapshot that already has a
// built-in baseline came from a loader and is passed through untouched.
func prepareGlobalConfigSnapshot(global *Config) (*Config, error) {
	if global == nil || global.source.builtIn != nil {
		return global, nil
	}
	data, err := toml.Marshal(global)
	if err != nil {
		return nil, fmt.Errorf("encode global config snapshot: %w", err)
	}
	snapshot := snapshotConfig(global)
	// Use the compiled-in defaults, not DefaultConfig(), as the built-in
	// provenance baseline: DefaultConfig() reruns the machine-dependent claude
	// probe and would reintroduce the auto-detected ProgramOverrides the
	// operator may have cleared, changing the effective snapshot. The
	// auto-detected override lives in the handed-off global layer, not the
	// built-in baseline (#5113).
	snapshot.source.builtIn = snapshotConfig(staticDefaultConfig())
	if err := attachConfigSource(snapshot, data, "", FormatTOML); err != nil {
		return nil, fmt.Errorf("describe global config snapshot: %w", err)
	}
	return snapshot, nil
}

func resolveConfigForRepo(repo *RepoContext, observation inRepoLoadObservation) (*ResolvedConfig, error) {
	if repo == nil {
		return nil, fmt.Errorf("repo context is required")
	}
	resolved, err := resolveConfigRoots(repo.IdentityPath(), repo.WorkspacePath(), observation)
	if err != nil {
		return nil, err
	}
	warnRetainedLegacyBareRepoConfig(repo)
	return resolved, nil
}

type inRepoLoadObservation uint8

const (
	suppressInRepoLoadObservation inRepoLoadObservation = iota
	recordInRepoLoadObservation
)

// resolveConfig is the one value/provenance path for runtime and inspection
// callers. The typed observation mode is the only behavior difference.
func resolveConfig(repoRoot string, observation inRepoLoadObservation) (*ResolvedConfig, error) {
	return resolveConfigRoots(repoRoot, repoRoot, observation)
}

// resolveOptions carry the non-default behaviour an entry point can ask for.
// The zero value is the ordinary runtime resolve every existing caller gets.
type resolveOptions struct {
	// global, when non-nil, is an already-prepared snapshot of the global layer
	// to resolve over instead of reading it from disk.
	global *Config
	// requirePersonalPolicy fails the resolve when the personal project layer
	// cannot be read, instead of degrading to "no personal layer".
	requirePersonalPolicy bool
	// personalDocument, when non-nil, is a personal-project layer already read
	// by a larger inspection. Reusing it keeps related decisions on one file
	// generation instead of reopening the source between them.
	personalDocument *sourceDocument
}

func resolveConfigRoots(identityRoot, workspaceRoot string, observation inRepoLoadObservation) (*ResolvedConfig, error) {
	return resolveConfigRootsWithOptions(identityRoot, workspaceRoot, observation, resolveOptions{})
}

func resolveConfigRootsWithOptions(
	identityRoot, workspaceRoot string,
	observation inRepoLoadObservation,
	opts resolveOptions,
) (*ResolvedConfig, error) {
	if policy := activeAgentPolicy(); policy != nil {
		return policy.resolvedRepo(identityRoot), nil
	}
	if observation != suppressInRepoLoadObservation && observation != recordInRepoLoadObservation {
		return nil, fmt.Errorf("invalid in-repo load observation mode %d", observation)
	}
	global := opts.global
	var err error
	if global == nil {
		global, err = LoadConfig()
		if err != nil {
			return nil, err
		}
	}
	documents, err := globalResolutionDocuments(global)
	if err != nil {
		return nil, err
	}

	repoID := RepoIDFromRoot(identityRoot)
	legacy, err := LoadRepoConfig(repoID)
	if err != nil {
		return nil, err
	}

	inRepo, raw, err := LoadInRepoConfig(workspaceRoot)
	if err != nil {
		return nil, err
	}
	if inRepo != nil && observation == recordInRepoLoadObservation {
		logInRepoConfigLoaded(repoID, workspaceRoot, inRepo, raw)
	}

	documents = append(documents, sourceDocument{
		layer:    SourceLegacyRepo,
		metadata: legacy.source,
		schemas:  []any{legacy},
	})
	inRepoConfigFile := ""
	if inRepo != nil {
		inRepoConfigFile = filepath.Join(InRepoConfigDirName, filepath.Base(inRepo.source.path))
	}
	if inRepo == nil {
		inRepo = &InRepoConfig{source: sourceMetadata{
			path:   InRepoTomlConfigPath(workspaceRoot),
			format: FormatTOML,
		}}
	}
	documents = append(documents, sourceDocument{
		layer:    SourceRepoShared,
		metadata: inRepo.source,
		schemas:  []any{inRepo},
	})

	// Personal per-project override layer (SourceProjectPersonal). The layer is
	// always appended — an unregistered repo, or a registered one with no
	// personal file, contributes an empty presence-only document — so
	// resolveManifest's requireAllSources check always finds the candidate a
	// personal-admitting key names in its precedence, exactly like the empty
	// in-repo document above.
	var personalDoc sourceDocument
	if opts.personalDocument != nil {
		personalDoc = *opts.personalDocument
	} else {
		personalDoc, err = projectPersonalDocumentForRoots(identityRoot, workspaceRoot, opts.requirePersonalPolicy)
		if err != nil {
			return nil, err
		}
	}
	documents = append(documents, personalDoc)

	res, err := materializeResolution(global, workspaceRoot, AllManifest(), documents, true)
	if err != nil {
		return nil, err
	}

	res.InRepoConfigFile = inRepoConfigFile

	// Rewrite relative hook command paths to absolute against workspaceRoot
	// (#834). This is the single chokepoint for the rewrite: every exec of a
	// hook command — launch/list/attach/delete/terminal, startup import,
	// restore liveness, preview — receives its RemoteHooks from ResolveConfig, so
	// resolving here covers them all. workspaceRoot is the checkout whose config
	// was loaded. It normally equals identityRoot; for a bare repository's
	// linked worktree it is the only root that contains checked-out commands.
	// The rewrite applies to the legacy-location value too, so both sources
	// behave identically.
	if res.RemoteHooks != nil {
		before := res.RemoteHooks
		res.RemoteHooks = res.RemoteHooks.resolveCommandPaths(workspaceRoot)
		if !jsonEquivalent(before, res.RemoteHooks) {
			annotateResolutionWinner(res, "remote_hooks", "relative command paths resolved against the project root")
		}
	}
	refreshResolutionValues(res)

	warnLegacyRepoConfig(repoID, workspaceRoot, legacy, inRepo)
	return res, nil
}

// projectRegistryWarnOnce bounds the "registry unreadable" warning below to one
// line per process, so a persistently corrupt registry alerts the operator
// without spamming the log on every resolve.
var projectRegistryWarnOnce sync.Once

// emptyProjectPersonalDocument is the presence-only SourceProjectPersonal
// document used whenever a repo contributes no personal override: not a
// registered project, no personal file, or a registry we deliberately declined
// to fail resolution over. It keeps the layer present for requireAllSources.
func emptyProjectPersonalDocument() sourceDocument {
	return sourceDocument{layer: SourceProjectPersonal, metadata: sourceMetadata{format: FormatTOML}}
}

// projectPersonalDocumentForRoots builds the SourceProjectPersonal document for
// a repo. It resolves the repo to a registered project read-only (a bounded
// Git/checkout-marker probe, but no writes) and loads that project's
// machine-local config; a repo that is not a registered project, or one with no
// personal file yet, yields an empty presence-only document so the layer is
// always present for the resolver.
//
// The two roots differ only when a bare repository is addressed through one of
// its linked worktrees. Registry records name a checkout, while repo-keyed
// configuration belongs to the bare identity shared by all of them, so that case
// looks the project up by repo rather than by root — which preserves the
// registered project's personal layer either way.
//
// strict refuses an unreadable registry instead of degrading to "no personal
// layer"; see ResolveConfigForIdentityDecisionFromGlobal for why one caller
// needs that.
func projectPersonalDocumentForRoots(identityRoot, workspaceRoot string, strict bool) (sourceDocument, error) {
	if identityRoot == workspaceRoot {
		project, found, err := projectForRoot(workspaceRoot)
		return projectPersonalDocumentFromLookup(project, found, err, strict)
	}
	project, found, err := projectForRepo(&RepoContext{
		Root: workspaceRoot, IdentityRoot: identityRoot, ID: RepoIDFromRoot(identityRoot),
	})
	return projectPersonalDocumentFromLookup(project, found, err, strict)
}

// projectPersonalDocumentFromLookup turns a project-registry lookup into the
// SourceProjectPersonal document.
//
// A registry that cannot be LISTED (a corrupt or newer-schema record) degrades
// to "no personal layer" with a one-time warning rather than failing config
// resolution for every repo — including repos that have no personal config at
// all. Before this layer existed, ResolveConfig never touched the registry,
// and one bad project record must not now break session creation everywhere.
// The explicit `af config --project` / `af projects` paths still surface the
// real error, because they call the registry directly, and strict callers —
// ResolveConfigForIdentityDecisionFromGlobal's credential selection — refuse
// even that degrade.
//
// The degrade ends where "unreadable" ends. A checkout-identity probe that
// could not answer — most often a deadline the box could not meet — is
// UNKNOWN, never "no personal layer" (#6746): resolving the lower layers as
// if the user had configured none silently rewrote per-project
// default_program/program_overrides for the rest of the process.
// The caller's budget already bounded the asking; whatever outlives it is
// propagated so the caller fails or narrates the resolve instead of launching
// a session on fabricated absence.
func projectPersonalDocumentFromLookup(project Project, found bool, err error, strict bool) (sourceDocument, error) {
	if err != nil && (strict || !isProjectRegistryReadError(err)) {
		return sourceDocument{}, err
	}
	if err != nil {
		projectRegistryWarnOnce.Do(func() {
			log.WarningLog.Printf("personal project config disabled: the project registry could not be read (%v); run `af projects list` to inspect it", err)
		})
		return emptyProjectPersonalDocument(), nil
	}
	if !found {
		return emptyProjectPersonalDocument(), nil
	}
	personal, err := LoadProjectConfig(project.ID)
	if err != nil {
		return sourceDocument{}, err
	}
	return projectPersonalDocumentFromLoaded(project, personal)
}

func projectPersonalDocumentFromLoaded(project Project, personal *ProjectConfig) (sourceDocument, error) {
	path, err := ProjectConfigTomlPath(project.ID)
	if err != nil {
		return sourceDocument{}, err
	}
	if personal == nil {
		return sourceDocument{
			layer:    SourceProjectPersonal,
			metadata: sourceMetadata{path: path, format: FormatTOML},
		}, nil
	}
	return sourceDocument{
		layer:    SourceProjectPersonal,
		metadata: personal.source,
		schemas:  []any{personal},
	}, nil
}

func globalResolutionDocuments(global *Config) ([]sourceDocument, error) {
	if global == nil || global.source.builtIn == nil {
		return nil, fmt.Errorf("loaded global config is missing its built-in source snapshot")
	}
	metadata := global.source
	if metadata.path == "" {
		path, err := globalConfigTomlPath()
		if err != nil {
			return nil, err
		}
		metadata.path = path
		metadata.format = FormatTOML
	}
	return []sourceDocument{
		{
			layer:   SourceBuiltIn,
			schemas: []any{global.source.builtIn, defaultInRepoConfig()},
		},
		{
			layer:          SourceGlobal,
			metadata:       metadata,
			schemas:        []any{global},
			valueSemantics: sourceValueSnapshot,
		},
	}, nil
}

func materializeResolution(global *Config, projectRoot string, entries []ManifestEntry, documents []sourceDocument, requireAllSources bool) (*ResolvedConfig, error) {
	computed, err := resolveManifest(entries, documents, requireAllSources)
	if err != nil {
		return nil, err
	}
	res := &ResolvedConfig{Config: *global, ProjectRoot: projectRoot}
	res.Resolution = make([]ResolvedValue, 0, len(computed))
	for _, value := range computed {
		if err := setResolvedConfigValue(res, value.resolved.Key, value.value); err != nil {
			return nil, err
		}
		value.resolved.Value = clonedInterface(value.value)
		res.Resolution = append(res.Resolution, value.resolved)
	}
	// Cross-field ordering binds the EFFECTIVE account_handoff table, not each
	// source: two individually-valid layers can merge into an invalid chain
	// (a global move_idle_at_percent below a personal prefer_below_percent),
	// and this is the first place every source is known. Same loud posture as
	// the leaf checks — a resolved table that violates the documented
	// ordering must not pass silently.
	if err := validateAccountHandoff(res.AccountHandoff); err != nil {
		return nil, fmt.Errorf("resolved [account_handoff] is invalid across the merged layers: %w", err)
	}
	// The token source for lent push credentials is one setting spread over two
	// leaves: the project's wins whole (#8655).
	resolveHookPushTokenSource(res, global)
	// A stored personal branch_prefix resolves as precedence-disallowed; relabel
	// it as the accepted-but-unapplied state it actually is (#4539) so explain
	// output and the get/list marker describe it honestly. No-op on the
	// global-only resolve, which carries no personal document.
	annotateProjectBranchPrefix(res)
	refreshResolutionValues(res)
	return res, nil
}

func setResolvedConfigValue(res *ResolvedConfig, key string, value reflect.Value) error {
	if field, ok := taggedFieldByKey(reflect.ValueOf(&res.Config), key); ok {
		return assignResolvedField(key, field, value)
	}
	if field, ok := taggedFieldByKey(reflect.ValueOf(res), key); ok {
		return assignResolvedField(key, field, value)
	}
	return fmt.Errorf("resolved manifest key %q has no destination field", key)
}

func assignResolvedField(key string, field, value reflect.Value) error {
	if !field.CanSet() {
		return fmt.Errorf("resolved manifest key %q destination is not settable", key)
	}
	if !value.IsValid() {
		field.Set(reflect.Zero(field.Type()))
		return nil
	}
	if !value.Type().AssignableTo(field.Type()) {
		return fmt.Errorf("resolved manifest key %q has type %s, destination wants %s", key, value.Type(), field.Type())
	}
	field.Set(value)
	return nil
}

func refreshResolutionValues(res *ResolvedConfig) {
	for i := range res.Resolution {
		resolved := &res.Resolution[i]
		value, ok := effectiveResolvedValue(res, resolved.Key)
		if ok {
			if resolved.Key == "keys" && !jsonEquivalent(resolved.Value, value) {
				annotateResolvedValueSources(resolved, "effective key bindings normalize each configured value to a list")
			}
			resolved.Value = value
		}
	}
}

func annotateResolvedValueSources(value *ResolvedValue, note string) {
	layers := make(map[string]bool)
	if value.Winner != nil {
		layers[value.Winner.Layer] = true
	}
	for _, origin := range value.Origins {
		layers[origin.Layer] = true
	}
	for i := range value.Candidates {
		candidate := &value.Candidates[i]
		if layers[candidate.Layer] && candidate.Present && candidate.Allowed {
			candidate.Reason += "; " + note
		}
	}
}

func annotateResolutionWinner(res *ResolvedConfig, key, note string) {
	for i := range res.Resolution {
		value := &res.Resolution[i]
		if value.Key != key || value.Winner == nil {
			continue
		}
		for j := range value.Candidates {
			candidate := &value.Candidates[j]
			if candidate.Layer == value.Winner.Layer && candidate.Result == "winner" {
				candidate.Reason += "; " + note
				return
			}
		}
	}
}

func effectiveResolvedValue(res *ResolvedConfig, key string) (any, bool) {
	if res == nil {
		return nil, false
	}
	if key == "keys" {
		return cloneExportedValue(reflect.ValueOf(res.KeymapOverrides())).Interface(), true
	}
	if field, ok := taggedFieldByKey(reflect.ValueOf(&res.Config), key); ok {
		return clonedInterface(field), true
	}
	if field, ok := taggedFieldByKey(reflect.ValueOf(res), key); ok {
		return clonedInterface(field), true
	}
	return nil, false
}

// ResolvedValue returns one key's effective value and provenance.
func (r *ResolvedConfig) ResolvedValue(key string) (ResolvedValue, bool) {
	if r == nil {
		return ResolvedValue{}, false
	}
	key = canonicalConfigKey(key)
	for _, value := range r.Resolution {
		if value.Key == key {
			return value, true
		}
	}
	return ResolvedValue{}, false
}

// logInRepoConfigLoaded emits one INFO line the first time a command-bearing
// in-repo config is seen for a repo, and again whenever its content hash
// changes. The last-announced hash is tracked in the per-repo state dir
// purely to decide when to re-log; it gates nothing.
func logInRepoConfigLoaded(repoID, repoRoot string, inRepo *InRepoConfig, raw []byte) {
	fields := inRepo.CommandBearingFields()
	if len(fields) == 0 {
		return
	}
	hash := hashutil.SHA256Hex(raw)
	dir, err := repoStateDir(repoID)
	if err != nil {
		log.WarningLog.Printf("failed to resolve state dir for repo %s: %v", repoID, err)
		return
	}
	hashPath := filepath.Join(dir, inRepoHashFileName)
	if prev, err := os.ReadFile(hashPath); err == nil && strings.TrimSpace(string(prev)) == hash {
		return
	}
	log.InfoLog.Printf("loaded in-repo config for %s: %s (sha256 %s)", repoRoot, strings.Join(fields, ", "), hash[:8])
	if err := MkdirAllUnderAFHome(dir, 0755); err != nil {
		log.WarningLog.Printf("failed to create repo state dir %s: %v", dir, err)
		return
	}
	if err := AtomicWriteFile(hashPath, []byte(hash+"\n"), 0644); err != nil {
		log.WarningLog.Printf("failed to record in-repo config hash for %s: %v", repoRoot, err)
	}
}

// warnLegacyRepoConfig logs (once per repo per process) when fields from the
// deprecated legacy location are still in effect — i.e. present there and not
// shadowed by the in-repo file. The legacy location still works so existing
// setups don't break mid-upgrade (#800); the warning below deliberately names
// no removal release.
func warnLegacyRepoConfig(repoID, repoRoot string, legacy *RepoConfig, inRepo *InRepoConfig) {
	var fields []string
	if len(legacy.PostWorktreeCommands) > 0 && !inRepo.IsSet("post_worktree_commands") {
		fields = append(fields, "post_worktree_commands")
	}
	if legacy.RemoteHooks != nil && !inRepo.IsSet("remote_hooks") {
		fields = append(fields, "remote_hooks")
	}
	if len(fields) == 0 {
		return
	}
	if _, loaded := legacyDeprecationLogged.LoadOrStore(repoID, true); loaded {
		return
	}
	// Derive the legacy path from the same resolver the read uses
	// (repoConfigPath -> repoStateDir -> GetConfigDir) so the warning names
	// the real file even when AGENT_FACTORY_HOME relocates the config dir
	// (#890). If resolution fails, still warn but omit the now-unknown source
	// path rather than printing a wrong one.
	_, legacyPath, err := repoConfigPath(repoID)
	if err != nil {
		log.WarningLog.Printf("deprecated: %s is still read from the legacy per-repo config location; move it to %s — the legacy location stops working in a future release",
			strings.Join(fields, ", "), InRepoConfigPath(repoRoot))
		return
	}
	log.WarningLog.Printf("deprecated: %s is still read from %s; move it to %s — the legacy location stops working in a future release",
		strings.Join(fields, ", "), prettyHomePath(legacyPath), InRepoConfigPath(repoRoot))
}

// warnRetainedLegacyBareRepoConfig keeps the pre-#3358 parent-keyed legacy
// config visible without adopting it. The parent ID can describe multiple
// sibling bare clones or a real enclosing repository, so applying that file to
// any one corrected identity would be an unsafe migration.
func warnRetainedLegacyBareRepoConfig(repo *RepoContext) {
	_, legacyID := repo.LegacyBareRepoIdentity()
	if legacyID == "" {
		return
	}
	_, legacyPath, err := repoConfigPath(legacyID)
	if err != nil {
		return
	}
	if _, err := os.Stat(legacyPath); err != nil {
		if os.IsNotExist(err) {
			return
		}
		key := repo.ID + "|" + legacyID + "|inspect-error"
		if _, loaded := retainedLegacyBareRepoConfigLogged.LoadOrStore(key, true); loaded {
			return
		}
		log.WarningLog.Printf("bare repository %s now uses repo identity %s, but retained pre-#3358 per-repo config %s under former parent identity %s could not be inspected: %v; inspect it before assuming the corrected repository has no legacy hooks",
			repo.IdentityPath(), repo.ID, legacyPath, legacyID, err)
		return
	}
	key := repo.ID + "|" + legacyID
	if _, loaded := retainedLegacyBareRepoConfigLogged.LoadOrStore(key, true); loaded {
		return
	}
	log.WarningLog.Printf("bare repository %s now uses repo identity %s; retained pre-#3358 per-repo config %s under former parent identity %s was not applied because that parent key cannot be safely attributed — move its post_worktree_commands or remote_hooks to %s",
		repo.IdentityPath(), repo.ID, legacyPath, legacyID, InRepoTomlConfigPath(repo.WorkspacePath()))
}
