package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
)

// getWorktreeDirectoryForRepoWithConfig returns the parent directory for new
// worktrees under the configured placement mode.
func getWorktreeDirectoryForRepoWithConfig(cfg *config.Config, repoPath string) (string, error) {
	if cfg != nil && cfg.WorktreeRoot == config.WorktreeRootSubdirectory {
		configDir, err := config.GetConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(configDir, "worktrees"), nil
	}

	if repoPath == "" {
		return "", fmt.Errorf("repo path is required for worktree creation")
	}

	repoRoot, err := findGitRepoRoot(repoPath)
	if err != nil {
		return "", err
	}

	return filepath.Dir(repoRoot), nil
}

// resolveAgainstDaemonLaunchCwd resolves a relative path against the daemon's
// launch cwd — the same rule the git runners apply to their `-C` argument
// (runGitCommandContextWithEnvironment), the branch-probe applies to its repo
// path (branch_prune.go's localBranchExists), and the common-dir probe applies
// to its repo path (worktree_add_probe.go's gitCommonDir). chdirToNeutralHome
// moves the daemon onto the AF home after recording the pre-chdir cwd, so a
// filesystem observation that uses a relative persisted path verbatim resolves
// it beneath the AF home instead of the launch cwd. Setup/rebuild's
// worktree-side filesystem gates and the positional `worktree add` argument
// use this helper so they observe the same directory the git commands in the
// sequence do — the ownership-proof contract "the stats and the git commands
// must agree on the directory they observe" (#8082). Empty daemonLaunchCwd
// (tests, non-daemon callers) leaves a relative path untouched so it resolves
// against the current cwd as before.
func resolveAgainstDaemonLaunchCwd(p string) string {
	if !filepath.IsAbs(p) && daemonLaunchCwd != "" {
		return filepath.Join(daemonLaunchCwd, p)
	}
	return p
}

// resolvedWorktreePath returns g.worktreePath resolved against the daemon's
// launch cwd, the spelling setup/rebuild's filesystem gates and the positional
// `worktree add` argument use so they agree with the git commands in the same
// sequence. It does NOT mutate g.worktreePath, which stays the persisted spelling
// NewGitWorktreeFromStorage stored verbatim and GetWorktreePath returns.
func (g *GitWorktree) resolvedWorktreePath() string {
	return resolveAgainstDaemonLaunchCwd(g.worktreePath)
}

// ResolvedWorktreePath is resolvedWorktreePath for filesystem observers
// outside session/git — the daemon's disk-pressure watch statfs'es the same
// checkout the worktree operations do, so a relative persisted path must
// resolve against the daemon's launch cwd, not the post-chdir AF home
// (#6979 review). The persisted spelling GetWorktreePath returns stays
// unmutated.
func (g *GitWorktree) ResolvedWorktreePath() string {
	return g.resolvedWorktreePath()
}

// ensureWorktreeParent creates the directory a session worktree is provisioned
// into, for every path that provisions one.
//
// The caller passes the daemonLaunchCwd-resolved worktree path (see
// resolvedWorktreePath), so a relative persisted path's parent is created under
// the launch cwd rather than the post-chdir AF home — a stray MkdirAll that
// left a directory the session's launch-cwd semantics never named.
//
// MkdirAllUnderAFHome, not os.MkdirAll: under worktree_root=subdirectory the
// worktree root is <af-home>/worktrees (see worktree.go), so a bare MkdirAll
// re-creates the whole AF home as an ancestor on every provision — and it does
// so on the SESSION-LAUNCH path, ahead of the create's persist, which is the
// only write the #3845 latch would otherwise refuse. By the time that persist
// runs the home is already back, applyHomeCheck's consecutive-miss counter is
// cleared, and the abandoned daemon keeps firing schedules forever (#3850).
//
// It is an exact os.MkdirAll for the default sibling root, which is outside the
// home, and for any other worktree_root a user configures there.
func ensureWorktreeParent(worktreePath string) error {
	return config.MkdirAllUnderAFHome(filepath.Dir(worktreePath), 0755)
}

// GitWorktree manages git worktree operations for a session
type GitWorktree struct {
	// relocationMu makes the persisted recovery record and the pathname it
	// qualifies one state transition. A reader can never observe the new path with
	// the old record (or the cleared record with the old path).
	relocationMu sync.Mutex
	// relocationRecovery is the persisted latch for a worktree operation whose
	// filesystem outcome is not yet safe to consume. Its explicit State separates
	// a read-only relocation stall, an ambiguous move, a stale point-in-time claim,
	// and a cleanup retry. Once resolved, activeRelocationClaim carries the same
	// ownership until use completes; only absence from both means no unresolved
	// operation is known.
	relocationRecovery *RelocationRecovery
	// relocationRecoveryOrigin snapshots the durable recovery record a claim
	// consumed, so a failed settle can restore the pre-claim fence rather than
	// inferring it from the claim's freshly observed identity. A claim over an
	// identity-unknown stalled record may resolve a fresh identity from the
	// recorded path; the claim_stale fence a failed settle then leaves carries
	// that identity, and restoring it would diverge from the durable record and
	// close the identity-unknown ENOENT discharge the next same-process retry
	// needs when the archived path disappeared between claim and settle (#5555).
	// Process-local: only a same-process failed settle reads it; a restart
	// reloads the durable record directly. Guarded by relocationMu.
	relocationRecoveryOrigin *RelocationRecovery
	// activeRelocationClaim keeps ownership visible after a durable record is
	// resolved and consumed. It is not itself serialized; RelocationSnapshot
	// projects it as a stale-claim record so a concurrent checkpoint can never
	// turn an in-flight recovery into an absent, destructive default.
	activeRelocationClaim *RelocationClaim
	nextRelocationClaimID uint64
	// repoGoneFinalizationCheckpoint durably publishes the transition made after
	// descriptor cleanup empties an authorized archive but before its root entry
	// is unlinked. The daemon installs it only for an explicit kill transaction;
	// it is process-local and never part of the persisted worktree shape.
	repoGoneFinalizationCheckpoint func() error
	// branchOwnershipNotify is the durable row-persist callback fired the moment
	// af's own ref-creation command succeeds in a rebuild or create — BEFORE the
	// unbounded `worktree add` runs. branchCreatedByUs is otherwise an in-memory
	// fact whose first durable write carries the flipped value only after Recover
	// returns, so a SIGKILL/OOM during the add leaves a durable ref beside a
	// persisted `false`; the reloaded session then preserves that stale `false`
	// through RebuildFromExistingBranch, and Cleanup() never deletes the branch af
	// made — orphaning it through every later kill and same-title retry (#8066
	// crash window). This is the branch-ownership twin of the rebuild's pre-rebuild
	// teardown arming (SetRebuildTeardownPending(true) goes durable before the
	// rebuild "so the rebuilt directory and the obligation can never be separated
	// by a crash"): the ref is durable the instant git branch returns, so the
	// ownership fact must go durable on that same success, before the window the
	// add opens. The daemon installs it at each recover/respawn entry point that
	// persists a session row (the lost-restore loop, the manual restore RPC,
	// limit resume, archive restore); the headless agent-server carries an
	// explicit nil waiver — it persists no row — and no create path installs one.
	// nil means fire nothing, preserving the in-memory-only behaviour.
	// Process-local and never part of the persisted worktree shape; guarded by
	// relocationMu like repoGoneFinalizationCheckpoint. See
	// SetBranchOwnershipNotify.
	branchOwnershipNotify func() error
	// adoptedWorktree is the directory identity AdoptLandedWorktreeMove proved
	// at the path it adopted (#5102), kept so the archive can re-confirm that
	// the same directory is still there after teardown. Process-local; it names
	// a point-in-time proof, not durable state. Cleared whenever the recorded
	// path changes. Guarded by relocationMu.
	adoptedWorktree *adoptedWorktreeIdentity
	// absentStallSettled records that this process discharged an identity-unknown
	// stall because the recorded path conclusively answered ENOENT (#5102). The
	// row then carries no record and, unless the worktree-missing poll got there
	// first, no flag either, yet whatever appears at the path afterwards is as
	// unverified as an occupant of a flagged row; kill teardown reads it to keep
	// the deletion-boundary recheck armed. Process-local and never persisted: a
	// restarted daemon has only the durable record, which the discharge already
	// removed, and re-derives absence at teardown entry instead. Cleared whenever
	// af itself places a worktree at the recorded path or moves the record to
	// another one, because the proof was about the path's previous occupant.
	// Guarded by relocationMu.
	absentStallSettled bool
	// archiveReport is durable metadata for every archive copy that deliberately
	// omitted unreadable files. It shares relocationMu with the
	// worktree path so persistence cannot pair a report with the wrong location.
	archiveReport ArchiveReport
	// archiveWarningSuffix is the bounded user-facing summary derived whenever
	// archiveReport changes. Live snapshots prepend only archive/restore and never
	// clone or rescan the storage-only report.
	archiveWarningSuffix string

	// Path to the repository
	repoPath string
	// Path to the worktree
	worktreePath string
	// Root directory containing all worktrees for this repo/config mode
	worktreeDir string
	// Name of the session
	sessionName string
	// Branch name for the worktree
	branchName string
	// hookEnvPassthrough extends the default-deny environment boundary for
	// repository-provided post-worktree commands. Hooks receive the common
	// Git/runtime subset plus these exact names, but never agent-provider keys
	// merely because the session selected that agent.
	hookEnvPassthrough []string
	// hookEnvMu guards hookEnvPassthrough and hookScopeSessionID: a tab spawn
	// can refresh both on a live session (#7080, #7083) while its git commands
	// and hook readers read them.
	hookEnvMu sync.RWMutex
	// Base commit hash for the worktree
	baseCommitSHA string
	// externalWorktree is true if the worktree was not created by agent-factory.
	//
	// Set true by two producers: instances persisted by the pre-#930-PR-3
	// create-on-existing-worktree feature (legacy records restored via
	// NewGitWorktreeFromStorage), and in-place sessions created with
	// `af sessions create --here` (NewGitWorktreeInPlace), which attach to the
	// repo's own working tree. Either way the worktree and branch are
	// user-owned: Setup() must not create anything and Cleanup() must not
	// remove the worktree or delete the branch.
	externalWorktree bool
	// branchCreatedByUs is true if this session created the underlying branch
	// itself (via setupNewWorktree). When false, Cleanup() must NOT delete the
	// branch because it pre-existed and likely contains user work.
	branchCreatedByUs bool
	// continuedOriginBranch is set when setupNewWorktree made the branch from
	// an existing origin/<branch> with unmerged work (#5571 W8.7). In memory
	// only: the instance copies it onto its row right after Setup.
	continuedOriginBranch bool
	// seededWorkspace is true when this worktree is a pre-seeded checkout a
	// remote provision adopted (provision_cmd's "workspace_seed", #5571 W11,
	// NewGitWorktreeSeeded). The checkout and its branch belong to the
	// provisioner's snapshot, so Cleanup() must not remove either — like an
	// externalWorktree — but it IS the session's workspace, so unlike an
	// externalWorktree Setup() still applies the staged setup payload and
	// runs post_worktree_commands in it, exactly as a fresh linked worktree
	// would.
	seededWorkspace bool
	// archiveNonce is the af-owned occupant nonce stamped into this worktree's
	// registration leaf at archive time and recorded on the session row
	// (#5189). Registered-only cleanup consults it when the recorded branch
	// cannot vouch for the occupant: an agent that checked out another branch
	// inside its own worktree leaves a genuine archive whose leaf still carries
	// the nonce a `git worktree add` at the same path cannot reproduce (#8265).
	// Empty on rows archived before the nonce existed and on live rows —
	// the branch/occupant checks then apply unchanged.
	archiveNonce string
	// hooksCtx and hooksCancel control the lifetime of post-worktree hooks.
	// Cancelling hooksCtx stops any in-flight hook commands so they don't
	// outlive the worktree itself.
	hooksCtx    context.Context
	hooksCancel context.CancelFunc
	// hookScopeSessionID names the transient scopes a DAEMON-spawned hook run
	// enters. It is set from the session's stable id at creation and restore;
	// empty means no scope is ever derived, which is the TUI/CLI path.
	hookScopeSessionID  string
	hooksResumeDisabled bool
	hookCreatePending   bool
	hookCreateRelease   func()
	// hookScopeUnitPrefix is the durable handle: the prefix of every scope unit
	// this session's hooks have entered. Written by the hook goroutine the first
	// time a scope is actually created and by the storage restore, read by the
	// snapshot projection and by cleanup — concurrently, hence the atomic.
	//
	// Its ABSENCE is meaningful and is the rollback contract: a record written by
	// a build that knows nothing about scopes, or by this build on a path that
	// never entered one, comes back with an empty prefix and takes exactly the
	// behaviour that shipped before #3650.
	hookScopeUnitPrefix atomic.Pointer[string]
	// hooksDone is closed when the most recent post-worktree hook run finishes
	// (completion or cancellation). Set by Setup/Rebuild* right before they
	// return, read by the readiness wait after Start returns — a strict
	// happens-before, so it is accessed lock-free like branchCreatedByUs. Nil
	// until the first hook run is launched (e.g. external worktrees that skip
	// hooks entirely), which HooksDone reports as "no hooks in flight".
	hooksDone <-chan struct{}
	// Lifecycle-owned join handle for bounded deferred journal terminalization
	// or reclamation.
	hooksRetirementDone <-chan struct{}
	// setupOverlayDir is the payload directory the daemon-side setup hook
	// staged for this worktree (#6667). applySetupOverlay copies its contents
	// in right after the worktree is placed and before hooks run. Empty means
	// no overlay — the common case.
	setupOverlayDir string
	// beforeHooks, when set, runs once the worktree is placed and before the
	// setup overlay and post-worktree hooks: a moved session's work is laid
	// over and verified there before anything else writes the tree (#8656).
	beforeHooks func(worktreePath string) error
	// setupOverlayErr records a payload copy failure. It is surfaced on the
	// session row rather than propagated: an overlay failure, like the hook
	// failure that produced the payload, must not block the worktree create.
	setupOverlayErr string
	// hookConfigNote says why the last hook run's post_worktree_commands did
	// not run because the project config could not be read (#7079); "" when
	// they ran or the project has none. Surfaced with setupOverlayErr.
	hookConfigNote string
	// hookStatus is the live state of the most recent hook run this process
	// started, which an off-box agent-server reports to the daemon (#5571 W2.6).
	hookStatus hookRunStatus
	// lastCleanupProvedClear records the verdict of the most recent bounded
	// cleanup (Cleanup or CleanupRegisteredOnly): true only when the run
	// reported CleanupSettled with no error — every command answered and
	// nothing recorded a failure or a deliberate leave. Kill's best-effort
	// contract flattens an answered-but-failed cleanup into a log line, so a
	// caller that must prove the teardown it ordered actually left the
	// worktree, its registration and its branch gone asks this instead
	// (#7969). False until a cleanup has run — the conservative default.
	lastCleanupProvedClear atomic.Bool
}

// RelocationRecovery is the durable, non-authoritative second handle retained
// after a timed-out worktree move. The identity belongs to the directory before
// the move and therefore follows an on-filesystem rename to either candidate.
// Exported so session storage can round-trip the recovery proof across restart.
type RelocationRecovery struct {
	State             RelocationRecoveryState
	AlternatePath     string
	IdentityKnown     bool
	Device            uint64
	Inode             uint64
	FileType          uint32
	CleanupGeneration string
}

func (r RelocationRecovery) identity() pathIdentity {
	return pathIdentity{device: r.Device, inode: r.Inode, fileType: r.FileType}
}

// SetHookEnvironment sets exact operator-approved names used by post-worktree
// commands. Post-worktree commands never receive an agent's provider
// credentials. Call this before Setup or rebuild.
func (g *GitWorktree) SetHookEnvironment(names []string) error {
	normalized, err := sessionenv.NormalizeExtraNames(names)
	if err != nil {
		return err
	}
	g.hookEnvMu.Lock()
	g.hookEnvPassthrough = normalized
	g.hookEnvMu.Unlock()
	return nil
}

// HookEnvironment is the exact pass-through list the worktree's git commands
// and post-worktree hooks run with, read under its lock.
func (g *GitWorktree) HookEnvironment() []string {
	g.hookEnvMu.RLock()
	defer g.hookEnvMu.RUnlock()
	return append([]string(nil), g.hookEnvPassthrough...)
}

// SetHookScopeSessionID records the session identity that daemon-spawned hook
// scopes are named after. Call it before Setup or a rebuild; an empty id (the
// default) means hooks are spawned exactly as they were before #3650.
func (g *GitWorktree) SetHookScopeSessionID(id string) {
	g.hookEnvMu.Lock()
	g.hookScopeSessionID = id
	g.hookEnvMu.Unlock()
}

// HookScopeUnitPrefix returns the recorded scope handle, or "" when this
// worktree's hooks have never entered a scope.
func (g *GitWorktree) HookScopeUnitPrefix() string {
	if prefix := g.hookScopeUnitPrefix.Load(); prefix != nil {
		return *prefix
	}
	return ""
}

// SetHookScopeUnitPrefix records the durable handle. Both producers land here:
// the hook runner when it creates the session's first scope, and storage when a
// record that already carries one is loaded.
func (g *GitWorktree) SetHookScopeUnitPrefix(prefix string) {
	if strings.TrimSpace(prefix) == "" {
		return
	}
	g.hookScopeUnitPrefix.Store(&prefix)
}

// HooksDone returns a channel that is closed once the worktree's post-worktree
// hooks have finished (completion or cancellation), or nil if no hook run has
// been launched for this worktree. Callers treat nil as "nothing in flight".
func (g *GitWorktree) HooksDone() <-chan struct{} {
	return g.hooksDone
}

// SetHooksDoneForTest installs an in-flight hook-completion channel without
// launching a real hook run — the test-side analogue of adoptRunningHooks,
// which is how a restored worktree reports a survivor from a previous daemon
// (#4162's restart tests need exactly that shape without systemd).
func (g *GitWorktree) SetHooksDoneForTest(done chan struct{}) {
	g.hooksDone = done
}

// IsExternalWorktree returns true if this worktree was not created by agent-factory
func (g *GitWorktree) IsExternalWorktree() bool {
	return g.externalWorktree
}

// IsSeededWorkspace returns true if this worktree is an adopted pre-seeded
// checkout — af's session workspace in content, the provisioner's snapshot in
// ownership (#5571 W11).
func (g *GitWorktree) IsSeededWorkspace() bool {
	return g.seededWorkspace
}

// SeedLeaseFileName is the adoption lease a hook provision leaves in the
// seed's git directory: the file names the session branch holding the
// checkout, so a second concurrent adopt refuses rather than re-branching a
// live session's workspace (#5571 W11 review). It is released by cleanup —
// and by the daemon-side reap on a failed provision — only when its content
// is that session's own branch.
const SeedLeaseFileName = "af-seed-lease"

// SeedUntrackedBaselineName is the NUL-separated list of paths that were
// untracked in the seed at adoption — the image's baked outputs — recorded
// by the adopt script so SnapshotAndPushBranch can keep them out of the
// snapshot commit instead of publishing the image's files (and any baked
// secrets) to origin.
const SeedUntrackedBaselineName = "af-seed-untracked"

// SeedUntrackedHashesName is the sibling manifest the adopt writes next to
// the baseline: one LF-separated `git hash-object` line per baseline path,
// in the same order. Archive unstages only baseline entries whose content
// still hashes the same — a session edit to an image-shipped file is work
// to snapshot, not a baked output to hide. Absent on seeds adopted before
// it existed, where every baseline path still counts as unchanged.
const SeedUntrackedHashesName = "af-seed-untracked-hashes"

// BranchCreatedByUs returns true if this session created the underlying
// branch (rather than reusing a pre-existing one). Cleanup() uses this to
// decide whether it is safe to delete the branch.
func (g *GitWorktree) BranchCreatedByUs() bool {
	return g.branchCreatedByUs
}

// SetArchiveNonce records the archive-occupant nonce restored from the session
// row so registered-only cleanup can prove a branch-moved occupant (#8265).
// Set at storage-restore time, before any cleanup runs; an empty value leaves
// the branch/occupant checks in charge.
func (g *GitWorktree) SetArchiveNonce(nonce string) {
	g.archiveNonce = nonce
}

// ArchiveNonce returns the recorded archive-occupant nonce, or "" when this
// worktree was never archived (or predates the stamp).
func (g *GitWorktree) ArchiveNonce() string {
	return g.archiveNonce
}

// NewGitWorktreeFromStorage restores a GitWorktree from persisted state.
// branchCreatedByUs indicates whether the session originally created the
// branch itself. Existing saved sessions (written before this field was
// persisted) should pass true to preserve prior cleanup behavior.
func NewGitWorktreeFromStorage(repoPath string, worktreePath string, sessionName string, branchName string, baseCommitSHA string, externalWorktree bool, branchCreatedByUs bool) (*GitWorktree, error) {
	if worktreePath == "" {
		return nil, fmt.Errorf("worktree path is empty")
	}
	if repoPath == "" {
		return nil, fmt.Errorf("repo path is empty")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &GitWorktree{
		repoPath:          repoPath,
		worktreePath:      worktreePath,
		worktreeDir:       filepath.Dir(worktreePath),
		sessionName:       sessionName,
		branchName:        branchName,
		baseCommitSHA:     baseCommitSHA,
		externalWorktree:  externalWorktree,
		branchCreatedByUs: branchCreatedByUs,
		hooksCtx:          ctx,
		hooksCancel:       cancel,
	}, nil
}

// NewGitWorktree creates a new GitWorktree instance using the caller's resolved
// branch-prefix snapshot. Worktree placement remains live-configured, but branch
// naming must not independently reload a restart-required value after its caller
// has already performed collision checks against a frozen snapshot.
func NewGitWorktree(repoPath string, sessionName string, branchPrefix string) (tree *GitWorktree, branchname string, err error) {
	return NewGitWorktreeNamed(repoPath, sessionName, BranchForTitle(branchPrefix, sessionName))
}

// NewGitWorktreeNamed is NewGitWorktree for a caller that has already chosen the
// exact branch name — the daemon naming it for an off-box session so the
// sandbox does not re-derive it from its own host's config (#5571 W2.4).
func NewGitWorktreeNamed(repoPath string, sessionName string, branchName string) (tree *GitWorktree, branchname string, err error) {
	cfg, err := config.LoadConfig()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load config: %w", err)
	}

	// Convert repoPath to absolute path
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		log.ErrorLog.Printf("git worktree path abs error, falling back to repoPath %s: %s", repoPath, err)
		// If we can't get absolute path, use original path as fallback
		absPath = repoPath
	}

	repoPath, err = findGitRepoRoot(absPath)
	if err != nil {
		return nil, "", err
	}

	worktreeDir, err := getWorktreeDirectoryForRepoWithConfig(cfg, repoPath)
	if err != nil {
		return nil, "", err
	}

	worktreePath, err := resolveWorktreePlacement(cfg, repoPath, worktreeDir, sessionName, branchName)
	if err != nil {
		return nil, "", err
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &GitWorktree{
		repoPath:     repoPath,
		sessionName:  sessionName,
		branchName:   branchName,
		worktreePath: worktreePath,
		worktreeDir:  worktreeDir,
		hooksCtx:     ctx,
		hooksCancel:  cancel,
	}, branchName, nil
}

// resolveWorktreePlacement computes a session's worktree path under the
// configured placement mode — the single source of truth NewGitWorktree (create)
// and RestoreWorktreePath (archive restore, #1540) share, so both honor
// worktree_root identically. Subdirectory mode nests the branch name under
// $AF_HOME/worktrees; sibling mode nests {repoName}-{safeSessionName} beside the
// repo. The base path is validated to sit strictly inside worktreeDir (#461),
// refused if an ancestor is itself a registered worktree (so no session's
// worktree can ever nest inside another's under the shared subdirectory root),
// and a numeric suffix is appended when it is already occupied.
func resolveWorktreePlacement(cfg *config.Config, repoRoot, worktreeDir, sessionName, branchName string) (string, error) {
	basePath, err := preferredWorktreePlacement(cfg, repoRoot, worktreeDir, sessionName, branchName)
	if err != nil {
		return "", err
	}
	if err := rejectNestedWorktreePlacement(basePath, worktreeDir); err != nil {
		return "", err
	}
	return firstFreeWorktreePath(basePath)
}

// preferredWorktreePlacement is resolveWorktreePlacement before the collision
// suffix: the validated base path the placement mode derives, whether or not
// something already occupies it. It is a pure function of its inputs.
func preferredWorktreePlacement(cfg *config.Config, repoRoot, worktreeDir, sessionName, branchName string) (string, error) {
	var basePath string
	if cfg != nil && cfg.WorktreeRoot == config.WorktreeRootSubdirectory {
		// Subdirectory mode nests the branch name under the worktrees root. A
		// record with no persisted branch (an old/edge archive) would otherwise
		// resolve to worktreeDir itself, fail the strict-inside guard below, and
		// block a restore the title-based path could still complete — so fall back
		// to the sanitized session name as the leaf. A freshly created session
		// always has a branch, so this fallback only ever engages on restore.
		//
		// The branch-derived leaf is collapsed into a SINGLE path component
		// (subdirectoryLeafForBranch replaces "/" with "-"). Branch names keep
		// "/" (the default branch_prefix ends in "/"), and a raw "/"-bearing leaf
		// joined under the SHARED {AF_HOME}/worktrees root can place one repo's
		// worktree inside another's directory, so the outer session's
		// Cleanup()/ArchiveWorktree() recursively deletes or relocates the inner
		// — silent, unrecoverable data loss. A single-component leaf can never be
		// an ancestor or descendant of another, so no worktree can nest. The
		// collision suffix (-N) still disambiguates distinct branches that
		// compress to the same leaf.
		leaf := branchName
		if strings.TrimSpace(leaf) != "" {
			leaf = subdirectoryLeafForBranch(leaf)
		} else {
			// The fallback leaf is a standalone component (no repo-name prefix),
			// so bound it against NAME_MAX on its own. Branch-derived leaves are
			// bounded by subdirectoryLeafForBranch.
			leaf = DerivedWorktreeSubdirectoryTitleSegment(sessionName)
			if leaf == "" {
				leaf = "session"
			}
		}
		basePath = filepath.Join(worktreeDir, leaf)
	} else {
		// Sibling mode: {repoParent}/{repoName}-{sessionName}. The directory name is
		// the JOINED "<repoName>-<segment>" component — and git derives the
		// .git/worktrees/<id> admin dir from its basename — so both must fit
		// NAME_MAX. Budget the segment against the ACTUAL repo-name prefix here at
		// the join site; a fixed cap on the segment alone silently overruns once the
		// repo name is long (#2528).
		repoBase := filepath.Base(repoRoot)
		segment := DerivedWorktreePathTitleSegment(repoRoot, sessionName)
		if segment == "" {
			segment = boundWorktreeComponent(repoBase, "session")
		}
		basePath = filepath.Join(worktreeDir, repoBase+"-"+segment)
	}

	// Ensure the worktree path is strictly nested inside worktreeDir. We use
	// IsStrictlyInside instead of a HasPrefix check so the validation is correct
	// when worktreeDir is the filesystem root ("/"): the naive prefix check
	// produces "//" and rejects every valid child path. See #461.
	absBase, _ := filepath.Abs(basePath)
	absDir, _ := filepath.Abs(worktreeDir)
	if !pathutil.IsStrictlyInside(absBase, absDir) {
		return "", fmt.Errorf("invalid session name %q: would place worktree outside %s", sessionName, worktreeDir)
	}
	return basePath, nil
}

// subdirectoryLeafForBranch compresses a branch name into a single filesystem
// path component for use as the subdirectory-mode worktree leaf. Branch names
// keep "/" (the default branch_prefix ends in "/", so refs look like
// "<user>/<title>"), and a raw "/"-bearing leaf joined under the shared
// {AF_HOME}/worktrees root can place one repo's worktree inside another's
// directory — the outer session's Cleanup()/ArchiveWorktree() then recursively
// deletes or relocates the inner, silent, unrecoverable data loss (the
// 02d8598 regression, which removed the randomizing hex suffix that had made
// such nesting practically unreachable).
//
// Replacing "/" with "-" collapses the branch into one component, mirroring
// what the no-branch title-derived fallback leaf already does
// (worktreePathTitleSegment strips "/") and what sibling mode's segment does,
// so no worktree can be an ancestor or descendant of another under the shared
// root. The collision suffix (-N) in firstFreeWorktreePath still disambiguates
// distinct branches that compress to the same leaf (e.g. "user/release" and
// "user-release" both -> "user-release", the second gets "-2").
//
// The leaf is bounded against NAME_MAX with the collision-suffix reserve so the
// directory name and the .git/worktrees/<id> admin dir git derives from its
// basename both fit (#2528).
func subdirectoryLeafForBranch(branchName string) string {
	leaf := strings.ReplaceAll(branchName, "/", "-")
	leaf = strings.Trim(leaf, "-")
	leaf = boundWorktreeComponent("", leaf)
	if leaf == "" {
		leaf = "session"
	}
	return leaf
}

// rejectNestedWorktreePlacement refuses a candidate worktree path whose ancestor
// directory is itself a registered worktree. Under worktree_root=subdirectory
// every repository shares one root, and a leaf that spans multiple path
// components (a branch name with "/") can place one session's worktree inside
// another repo's; the outer session's Cleanup()/ArchiveWorktree() then
// recursively deletes or relocates the inner — silent data loss. subdirectory-
// LeafForBranch already collapses a branch name into a single component so
// nesting cannot arise on the placement it derives, but this walk is the
// symmetric guard that also refuses any future reintroduction: it walks each
// intermediate ancestor between worktreeDir and the candidate, and refuses if
// one holds a worktree's `.git` pointer file. A single-component leaf has no
// intermediate ancestors, so the common case walks nothing.
//
// BoundedLstat keeps the walk bounded like every other placement-time
// filesystem probe (#1917): a stalled NFS/FUSE mount surfaces as a deadline
// rather than wedging create/restore.
func rejectNestedWorktreePlacement(basePath, worktreeDir string) error {
	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return fmt.Errorf("cannot resolve worktree placement %s: %w", basePath, err)
	}
	absDir, err := filepath.Abs(worktreeDir)
	if err != nil {
		return fmt.Errorf("cannot resolve worktree root %s: %w", worktreeDir, err)
	}
	rel, err := filepath.Rel(absDir, absBase)
	if err != nil {
		return nil // Unrelated paths cannot nest; the strict-inside guard covers containment.
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+"/") {
		return nil // basePath is the root or escapes it; no ancestors to walk.
	}
	parts := strings.Split(rel, "/")
	// Walk every intermediate directory between the root and the leaf, excluding
	// the root itself and the candidate leaf. A single-component leaf has none.
	ancestor := absDir
	for i := 0; i < len(parts)-1; i++ {
		ancestor = filepath.Join(ancestor, parts[i])
		_, lerr := BoundedLstat(filepath.Join(ancestor, ".git"))
		if lerr == nil {
			// A `.git` entry at an ancestor means it is itself a registered
			// worktree (or a repository root). Placing this session's worktree
			// beneath it risks wholesale deletion/relocation on the ancestor's
			// Cleanup/Archive — the exact silent data loss this guard exists to
			// prevent.
			return fmt.Errorf(
				"refusing worktree placement %s: ancestor %s is a registered worktree, "+
					"and nesting one session's worktree inside another's risks silent data loss "+
					"on the outer session's cleanup or archive",
				basePath, ancestor,
			)
		}
		if !os.IsNotExist(lerr) {
			return fmt.Errorf("cannot check ancestor %s for a nested worktree: %w", ancestor, lerr)
		}
	}
	return nil
}

// DerivedWorktreePathTitleSegment returns the user-title-derived part of the
// default sibling worktree directory name, after the same sanitizing and
// repo-name-dependent length bound used by resolveWorktreePlacement. It returns
// empty when the title contributes no safe bytes: in that case placement uses
// the fixed, AF-authored "session" fallback, which is not a representation of
// the user's title.
func DerivedWorktreePathTitleSegment(repoRoot, title string) string {
	segment := worktreePathTitleSegment(title)
	if segment == "" {
		return ""
	}
	return boundWorktreeComponent(filepath.Base(repoRoot), segment)
}

// DerivedWorktreeSubdirectoryTitleSegment returns the user-title-derived leaf
// used when a legacy subdirectory-mode restore has no persisted branch. The
// component has no repo-name prefix, so it receives the standalone NAME_MAX
// bound. An empty result means placement uses AF's fixed "session" fallback.
func DerivedWorktreeSubdirectoryTitleSegment(title string) string {
	segment := worktreePathTitleSegment(title)
	if segment == "" {
		return ""
	}
	return boundWorktreeComponent("", segment)
}

const (
	// nameMax is the Linux per-component filesystem limit (NAME_MAX). A worktree
	// directory name — and the .git/worktrees/<id> admin dir git derives from its
	// basename — must both satisfy it, or `git worktree add` fails ENAMETOOLONG for
	// a long title (#2528).
	nameMax = 255
	// worktreeCollisionSuffixReserve leaves room within nameMax for
	// firstFreeWorktreePath's "-N" collision suffix, which extends the SAME
	// directory component when the base path is already occupied.
	worktreeCollisionSuffixReserve = 16
)

// boundWorktreeComponent trims segment so the worktree directory component stays
// within NAME_MAX with room for the collision suffix. In sibling mode the
// component is "<repoBase>-<segment>", so the segment's allowance is derived from
// the actual repo-name prefix — the budgeting a fixed per-segment cap got wrong by
// ignoring that prefix entirely (#2528). Pass repoBase "" for a standalone
// component (the subdirectory-mode fallback leaf).
//
// repoBase is itself a real directory name and therefore already <= NAME_MAX; when
// it is long enough to crowd the segment out, the segment collapses to a one-byte
// floor and the collision suffix still disambiguates. segment is ASCII
// (worktreePathTitleSegment), so a byte truncation is rune-safe.
func boundWorktreeComponent(repoBase, segment string) string {
	allow := nameMax - worktreeCollisionSuffixReserve
	if repoBase != "" {
		allow -= len(repoBase) + len("-")
	}
	if allow < 1 {
		allow = 1
	}
	if len(segment) <= allow {
		return segment
	}
	segment = strings.Trim(segment[:allow], "-.")
	if segment == "" {
		// Never return empty: it would collapse "<repoBase>-<segment>" to a trailing
		// separator (and a standalone leaf to nothing).
		segment = "s"
	}
	return segment
}

// firstFreeWorktreePath returns basePath, or basePath with the lowest "-N"
// (N>=2) suffix that does not yet exist on disk — the collision discipline both
// worktree creation and archive restore use so a session never clobbers an
// occupied path.
//
// Lstat, not Stat: any existing entry occupies the path, a dangling symlink
// included (#8082). Stat follows a final link and reads a dangling one as
// absent, which handed Setup a path that `git worktree remove -f` resolves
// through the link onto whatever worktree its target names.
//
// BoundedLstat, not os.Lstat: this collision loop runs on create and
// restore placement, and a bare os.Lstat on a stalled NFS/FUSE/sshfs mount
// blocks forever — for restore, wedging the row in its optimistic Restoring
// state under the daemon's per-session guard; for create, hanging the
// launch (#1917). BoundedLstat surfaces the stall as an ordinary error
// wrapping context.DeadlineExceeded instead.
//
// Ordinary is all it is: the loop runs outside relocateWorktreeTo, so the
// deadline never reaches noteDeadline — it does not latch
// markRelocationStalled and does not join ErrRelocateStateUnknown. Create
// fails with it before any branch, worktree directory or session row
// exists; restore reports a plain path failure with nothing moved.
func firstFreeWorktreePath(basePath string) (string, error) {
	p := basePath
	for i := 2; ; i++ {
		_, err := BoundedLstat(p)
		if os.IsNotExist(err) {
			return p, nil
		}
		if err != nil {
			return "", fmt.Errorf("cannot check worktree path %q: %w", p, err)
		}
		p = fmt.Sprintf("%s-%d", basePath, i)
	}
}

// NewGitWorktreeInPlace creates a GitWorktree attached to the repo's own
// working tree at its current branch — the `af sessions create --here` path,
// reinstating (as an explicit opt-in) the create side of the external-worktree
// capability removed in #930 PR 3. The worktree path IS the resolved repo
// root, no branch or worktree is created, and externalWorktree=true /
// branchCreatedByUs=false so Setup() and Cleanup() never touch the user's
// working tree or branch. Returns the worktree and the current branch name.
func NewGitWorktreeInPlace(repoPath string) (*GitWorktree, string, error) {
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		log.ErrorLog.Printf("git worktree path abs error, falling back to repoPath %s: %s", repoPath, err)
		absPath = repoPath
	}

	repo, err := config.RepoFromPath(absPath)
	if err != nil {
		return nil, "", fmt.Errorf("an in-place session must be created inside a git repository: %w", err)
	}
	repoRoot := repo.IdentityPath()
	worktreeRoot := repo.WorkspacePath()

	ctx, cancel := context.WithCancel(context.Background())
	g := &GitWorktree{
		repoPath:          repoRoot,
		worktreePath:      worktreeRoot,
		worktreeDir:       filepath.Dir(worktreeRoot),
		branchName:        "",
		externalWorktree:  true,
		branchCreatedByUs: false,
		hooksCtx:          ctx,
		hooksCancel:       cancel,
	}
	inside, err := g.runGitCommand(worktreeRoot, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		cancel()
		return nil, "", fmt.Errorf("failed to verify the in-place working tree: %w", err)
	}
	if strings.TrimSpace(inside) != "true" {
		cancel()
		return nil, "", fmt.Errorf("an in-place session requires a checked-out working tree; %s is repository metadata, not a workspace", worktreeRoot)
	}

	// Record the repo's current branch verbatim ("HEAD" when detached): the
	// session runs on whatever is checked out, and since Cleanup() never
	// deletes it the name is purely informational (sidebar, PR lookup).
	branchName, err := g.runGitCommand(worktreeRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		cancel()
		if strings.Contains(err.Error(), "ambiguous argument 'HEAD'") ||
			strings.Contains(err.Error(), "not a valid object name") {
			return nil, "", fmt.Errorf("this appears to be a brand new repository: please create an initial commit before creating an in-place session")
		}
		return nil, "", fmt.Errorf("failed to resolve current branch for in-place session: %w", err)
	}
	g.branchName = strings.TrimSpace(branchName)

	// The base commit is the current HEAD: diffs for an in-place session show
	// what the agent changed on top of where the user already was.
	head, err := g.runGitCommand(worktreeRoot, "rev-parse", "HEAD")
	if err != nil {
		cancel()
		return nil, "", fmt.Errorf("failed to resolve HEAD for in-place session: %w", err)
	}
	g.baseCommitSHA = strings.TrimSpace(head)

	return g, g.branchName, nil
}

// NewGitWorktreeSeeded binds a GitWorktree to a pre-seeded checkout the
// provisioning daemon adopted on a remote host (provision_cmd's
// "workspace_seed", #5571 W11): the daemon already verified it, fetched
// origin, and checked out branchName in it before starting the agent-server,
// so there is no worktree to add — the seed IS the session's workspace.
//
// Its ownership semantics sit between a fresh linked worktree and an
// external one: the tree and branch are the provisioner's to keep (Cleanup()
// leaves both in place, like externalWorktree), yet it is af's workspace, so
// Setup() still lands the staged setup payload and runs post_worktree_commands
// exactly as a clone's linked worktree would. branchCreatedByUs stays true —
// the adopting provision created the branch in the seed at af's request — so
// the bookkeeping keeps the "this session's branch" meaning without granting
// deletion authority (Cleanup never reaches it for a seeded workspace).
//
// worktreePath must be the checkout's root: the verify script on the daemon
// side refuses anything else, and bound paths are filesystem facts, not
// re-derived.
func NewGitWorktreeSeeded(worktreePath, sessionName, branchName string) (*GitWorktree, error) {
	if worktreePath == "" {
		return nil, fmt.Errorf("worktree path is empty")
	}
	repo, err := config.RepoFromPath(worktreePath)
	if err != nil {
		return nil, fmt.Errorf("a seeded workspace must be a git checkout: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &GitWorktree{
		repoPath:          repo.IdentityPath(),
		worktreePath:      worktreePath,
		worktreeDir:       filepath.Dir(worktreePath),
		sessionName:       sessionName,
		branchName:        branchName,
		branchCreatedByUs: true,
		seededWorkspace:   true,
		hooksCtx:          ctx,
		hooksCancel:       cancel,
	}
	// The checkout the daemon adopted must still answer as a working tree:
	// inside-the-repo metadata, or a path that stops being a work tree
	// between provision and launch, is a refusal, not a workspace.
	inside, err := g.runGitCommand(worktreePath, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to verify the seeded workspace: %w", err)
	}
	if strings.TrimSpace(inside) != "true" {
		cancel()
		return nil, fmt.Errorf("the seeded workspace %s is repository metadata, not a working tree", worktreePath)
	}
	// And it must BE the checkout's root — the daemon's verify script refuses
	// a subdirectory, so reaching one here means the handoff was spoofed or
	// the checkout moved; the overlay payload and post-worktree hooks all run
	// at worktreePath, which must be the tree's top.
	top, err := g.runGitCommand(worktreePath, "rev-parse", "--show-toplevel")
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to verify the seeded workspace: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to verify the seeded workspace: %w", err)
	}
	if strings.TrimSpace(top) != resolved {
		cancel()
		return nil, fmt.Errorf("the seeded workspace %s is inside the checkout rooted at %s, not the root itself", worktreePath, strings.TrimSpace(top))
	}
	// And it must be ON this session's branch — the one checkout fact af
	// itself established in the seed (the daemon's adopt checked it out
	// before launch, and the restart re-bind requires it). A seed that
	// moved branches between provision and bind — a second adoption, or
	// anything host-side — is refused rather than running setup hooks and
	// the agent there, which archive --push would then publish onto this
	// branch's name.
	current, err := g.CheckedOutBranch()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to verify the seeded workspace's branch: %w", err)
	}
	if current != branchName {
		cancel()
		return nil, fmt.Errorf("the seeded workspace %s is on branch %q, not this session's %q", worktreePath, current, branchName)
	}
	return g, nil
}

// CheckedOutBranch is the branch the worktree's HEAD currently names ("HEAD"
// when detached). A seeded-workspace adopt proves the seed is still on the
// session's branch — the only checkout fact af itself established in it.
func (g *GitWorktree) CheckedOutBranch() (string, error) {
	out, err := g.runGitCommand(g.worktreePath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// GetWorktreePath returns the path to the worktree
func (g *GitWorktree) GetWorktreePath() string {
	g.relocationMu.Lock()
	defer g.relocationMu.Unlock()
	return g.worktreePath
}

// GetBranchName returns the name of the branch associated with this worktree
func (g *GitWorktree) GetBranchName() string {
	return g.branchName
}

// GetRepoPath returns the path to the repository
func (g *GitWorktree) GetRepoPath() string {
	return g.repoPath
}

// GetRepoName returns the name of the repository (last part of the repoPath).
func (g *GitWorktree) GetRepoName() string {
	return filepath.Base(g.repoPath)
}

// GetBaseCommitSHA returns the base commit SHA for the worktree
func (g *GitWorktree) GetBaseCommitSHA() string {
	return g.baseCommitSHA
}

// hookScopeID is hookScopeSessionID, read under its lock.
func (g *GitWorktree) hookScopeID() string {
	g.hookEnvMu.RLock()
	defer g.hookEnvMu.RUnlock()
	return g.hookScopeSessionID
}
