package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/execgroup"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// networkGitTimeout bounds git operations that perform network I/O (currently
// only `fetch`). A stalled remote — hung SSH/HTTP connection, dead proxy,
// unroutable host — would otherwise block the git process forever; on the
// session-creation path that hangs the daemon's RPC handler and the client
// spins on a spinner indefinitely (#896). The bound is deliberately generous so
// a slow-but-progressing fetch over a large repo still completes; it only trips
// when the fetch makes no progress at all.
//
// A var (not a const) only so tests can shorten it; production never reassigns.
var networkGitTimeout = 60 * time.Second

// gitWaitDelay bounds how long cmd.Wait blocks after the git process exits (or
// is killed on the deadline) before the inherited stdout/stderr pipes are
// force-closed. `git fetch` spawns a transport child (ssh, git-remote-https)
// that can keep the capture pipe open past git's own exit; without a bound,
// Output() blocks on pipe EOF until that child dies — which would defeat the
// timeout above (the #856 lesson from the claude shell probe).
const gitWaitDelay = 2 * time.Second

// localGitTimeout bounds the destructive local git commands on the session
// teardown path (#1917) and, since #3424, the identical ones on the session
// SETUP path. It is deliberately far larger than networkGitTimeout's sibling
// reasoning would suggest: the command it really exists for is
// `git worktree remove -f`, which recursively deletes a whole checkout —
// legitimately slow on a large tree over a cold cache, and NOT something we want
// to abort early. It only trips when removal makes no progress at all.
//
// A var (not a const) only so tests can shorten it; production never reassigns.
var localGitTimeout = 60 * time.Second

// localGitBinary is the argv-0 the local git runners exec — both
// runGitCommandContextWithEnvironment and runBoundedWorktreeGit. A var (not a
// const) only so a test can point it at a path that does not exist — the one
// way to make os/exec's Cmd.Start itself fail, which no PATH stub can produce.
// Production never reassigns it.
var localGitBinary = "git"

// SetLocalGitTimeoutForTest shortens localGitTimeout and returns a restore func,
// so a test OUTSIDE this package can drive a tripped teardown deadline in
// milliseconds instead of the production 60s. Package-internal tests assign the
// var directly (see shortenLocalTimeout); this exists for session/, whose
// archive teardown has to classify a cut-off relocate (git.ErrRelocateStateUnknown)
// and can only produce one by actually tripping this bound. Test-only.
func SetLocalGitTimeoutForTest(d time.Duration) func() {
	prev := localGitTimeout
	localGitTimeout = d
	return func() { localGitTimeout = prev }
}

// daemonLaunchCwd is the cwd the daemon process held BEFORE chdirToNeutralHome
// moved it onto the AF home. The daemon records it once at startup (via
// SetDaemonLaunchCwd) so the git runners can resolve a relative `-C path`
// against the launch cwd rather than the post-chdir AF home. Without it a
// restored session whose persisted path NewGitWorktreeFromStorage stored
// verbatim (a relative repo or worktree path) would resolve beneath the AF
// home and fail every git operation — the regression the chdir introduced for
// the relative-path edge case. Empty in tests and any non-daemon caller, which
// leaves a relative path on its pre-chdir behaviour (resolved against the
// current cwd).
var daemonLaunchCwd string

// SetDaemonLaunchCwd records the daemon's pre-chdir cwd so the git runners can
// resolve relative paths against it after chdirToNeutralHome moves the daemon
// onto the AF home. Called once from the daemon before that chdir; never after.
func SetDaemonLaunchCwd(dir string) {
	if dir != "" {
		daemonLaunchCwd = dir
	}
}

// SetDaemonLaunchCwdForTest overrides and restores the launch cwd so a test
// can stage the daemon's resolution frame without a real chdir. Test-only.
func SetDaemonLaunchCwdForTest(dir string) func() {
	prev := daemonLaunchCwd
	daemonLaunchCwd = dir
	return func() { daemonLaunchCwd = prev }
}

// runGitCommand executes a local git command and returns any error.
// Only stdout is returned on success so callers parsing the output (e.g. SHAs
// or porcelain status) are not corrupted by warnings git emits on stderr.
// On error, stderr is folded into the returned error for diagnostics.
//
// It runs with a background context, so it is UNBOUNDED. This used to be
// justified as "local-only operations cannot stall the way a fetch can", which
// is false — see runGitLocalCommand, which bounds the teardown-path callers that
// disproved it. Most callers left here are metadata reads (rev-parse, show-ref,
// merge-base, for-each-ref, status); the writes that remain are `worktree add`,
// the archive snapshot's `add -A` + `commit` (worktree_push.go) and the rename's
// `branch -m` (branch_rename.go). None of them recursively unlinks a checkout,
// and `worktree add` in particular stays unbounded on purpose: it runs the
// repo's post-checkout hook, i.e. arbitrary user code whose legitimate runtime
// (a big install step) has no defensible upper bound.
//
// The setup path used to be here too, and that was #3424: `worktree remove -f`,
// `worktree prune` and `branch -D` ran through this unbounded runner on session
// CREATE while the identical teardown calls had been bounded since #1917. Those
// callers now use runGitLocalCommand — see worktree_setup_bounded.go.
//
// Network operations must use runGitNetworkCommand instead (#896); a local
// operation that DESTROYS something — a checkout, a registration, a branch —
// must use runGitLocalCommand, on the teardown path (#1917) and on the setup
// path alike (#3424).
func (g *GitWorktree) runGitCommand(path string, args ...string) (string, error) {
	return g.runGitCommandContext(context.Background(), path, args...)
}

// runGitLocalCommand runs a local git command under localGitTimeout, so a step
// that makes no progress surfaces an actionable timeout error instead of hanging
// the caller forever (#1917). Like runGitNetworkCommand, the underlying process
// group is SIGKILLed on the deadline.
//
// This exists because the "local git cannot stall" assumption above does not
// survive contact with teardown: `git worktree remove -f` recursively unlinks a
// tree and blocks indefinitely on a hung network mount or a D-state process
// holding a file in it. Unbounded, that stalls GitWorktree.Cleanup, which stalls
// the daemon's KillSession while it holds a per-session kills-in-flight guard —
// and the session becomes permanently undeletable for the daemon's lifetime.
//
// The deadline works by SIGKILLing git, which rescues every stall where git is
// actually killable. A git wedged in an uninterruptible (D-state) syscall against
// a dead mount keeps the SIGKILL pending and cannot be reaped, so no deadline
// can end the process. For a git stalled after exec, the runner can still end
// its own wait: past the deadline plus waitAbandonGrace it stops waiting, leaves
// that git running, and reports the timeout as unknown (#8072). Whether the
// process died is the part nobody can promise. A stall before exec, in the
// fork child's chdir into the path on Linux, is not rescued (#8108).
func (g *GitWorktree) runGitLocalCommand(path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), localGitTimeout)
	defer cancel()
	output, err := g.runGitCommandContext(ctx, path, args...)
	// A timeout is the deadline ending git while it ran: errEndedByContext,
	// which the runner sets when os/exec called Cancel, or when it gave up
	// waiting on a git it could not reap past the deadline. Not ctx.Err(),
	// which is also true when git failed on its own just before the deadline and
	// WaitDelay or the straggler reap ran past it, and which would hide git's
	// own failure behind a timeout (#7243). A command that succeeded is never a
	// timeout either (#914). Both errors stay in the chain: callers test for
	// context.DeadlineExceeded, and git's stderr rides on its own error.
	if errors.Is(err, errEndedByContext) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("git %s timed out after %s (no progress; a stalled filesystem or an unkillable process holding the worktree): %w: %w",
			strings.Join(args, " "), localGitTimeout, ctx.Err(), err)
	}
	return output, err
}

// runGitNetworkCommand runs a git command that performs network I/O under
// networkGitTimeout, so a stalled remote returns an actionable timeout error
// instead of hanging the caller forever (#896). The underlying process group is
// SIGKILLed on the deadline so the transport child (ssh / git-remote-https) is
// torn down with git rather than orphaned while still holding the connection.
func (g *GitWorktree) runGitNetworkCommand(path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), networkGitTimeout)
	defer cancel()
	output, err := g.runGitCommandContext(ctx, path, args...)
	// A timeout is the deadline ending git while it ran (see runGitLocalCommand).
	// A fetch that failed on its own, say on authentication, just before the
	// deadline, with a transport child holding stderr past gitWaitDelay, is
	// that failure and keeps git's stderr, not "remote unreachable or stalled"
	// (#7243). A fetch that succeeded is never a timeout (#914).
	if errors.Is(err, errEndedByContext) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("git %s timed out after %s (remote unreachable or stalled): %w: %w",
			strings.Join(args, " "), networkGitTimeout, ctx.Err(), err)
	}
	return output, err
}

// runGitCommandContext is the shared implementation behind runGitCommand and
// runGitNetworkCommand. It runs git in its own process group so the whole
// command tree — git plus any transport child it spawns — can be torn down
// together when ctx is cancelled; GIT_TERMINAL_PROMPT=0 stops git from blocking
// on an interactive credential/passphrase prompt (another way a fetch hangs
// forever under the daemon, which has no terminal attached).
func (g *GitWorktree) runGitCommandContext(ctx context.Context, path string, args ...string) (string, error) {
	return g.runGitCommandContextWithEnvironment(ctx, path, g.gitCommandEnvironment(), args...)
}

func (g *GitWorktree) runGitCommandContextWithEnvironment(
	ctx context.Context,
	path string,
	environment []string,
	args ...string,
) (string, error) {
	// Resolve a relative path against the daemon's launch cwd (captured before
	// chdirToNeutralHome moved the daemon onto the AF home) so a restored session
	// whose persisted path NewGitWorktreeFromStorage stored verbatim still targets
	// the same repo it did before the chdir. Without this a relative `-C path`
	// would resolve beneath the AF home the daemon now runs in instead of the
	// spawner's cwd, breaking every git operation for that edge case. The path is
	// now absolute, so the existing-directory gate below sets cmd.Dir and removes
	// the inherited-cwd window for relative paths too. Empty daemonLaunchCwd
	// (tests, any non-daemon caller) leaves a relative path untouched so it
	// resolves against the current cwd as before.
	path = resolveAgainstDaemonLaunchCwd(path)
	baseArgs := []string{"-C", path}
	cmd := exec.CommandContext(ctx, localGitBinary, append(baseArgs, args...)...)
	// Start git already cwd'd at `path` rather than inheriting the daemon's cwd.
	// The daemon can be auto-started from a managed worktree and never chdirs, so
	// without cmd.Dir the git child shows that inherited worktree as
	// /proc/<pid>/cwd during git's startup window (before `git -C path` takes
	// effect). reapWorktreeWriters selects by cwd and would then SIGTERM an
	// unrelated session's git command during a concurrent reap of the inherited
	// worktree. Setting cmd.Dir removes the false positive at its source; `-C
	// path` stays as the repo selector (and is the sole selector, since
	// repositoryPathEnvironment strips GIT_DIR etc. below). hooks.go sets
	// cmd.Dir = run.worktreePath for the same reason — the package convention,
	// now followed here.
	//
	// Gated on path being an existing directory: the repo-gone origin probe
	// (worktree_repo_gone_authorization.go) deliberately runs `git -C <gone-or-
	// non-dir path>` to classify a missing origin from git's *exec.ExitError. If
	// cmd.Dir were set to a gone path, exec would fail to start git at all
	// (fork/exec ENOENT/ENOTDIR) and the classifier would see an os.PathError
	// instead of the ExitError it keys on. So a path the gate cannot prove is a
	// directory — gone, not a directory, or a stat that hit its deadline on a
	// stalled mount — starts git from neutralGitDir instead (#8072). git still
	// starts, `-C path` still fails with git's own exit for the classifier, and
	// no git child starts on the inherited cwd, where a concurrent reap of that
	// worktree would SIGTERM it.
	//
	// A relative path is resolved against the daemon's launch cwd above, so by
	// here it is absolute; the existing-directory gate then sets cmd.Dir too,
	// closing the inherited-cwd window for relative paths as well. Production
	// worktree/repo paths are always absolute (every constructor normalizes via
	// filepath.Abs or git rev-parse --show-toplevel), so this only matters for a
	// hand-edited or externally-authored relative path in storage — which now
	// resolves against the launch cwd rather than the post-chdir AF home. The one
	// path still left on the inherited cwd is a relative one with no launch cwd
	// recorded (tests, the CLI/TUI): `-C path` resolves against the cwd there, so
	// the cwd is the path's meaning and moving it would aim git at another repo.
	if filepath.IsAbs(path) {
		cmd.Dir = neutralGitDir
		// BoundedStat, not os.Stat: this runner exists to bound filesystem
		// access, and a plain Stat on a stalled FUSE/NFS root would wedge the
		// call before the context-controlled git process ever starts. BoundedStat
		// (rather than BoundedLstat) follows a final symlink as os.Stat did, so a
		// repo root that is itself a symlink (macOS /tmp -> /private/tmp) still
		// reads as a directory and gets cmd.Dir — matching worktreeGitEnvironment's
		// BoundedStat on <repoRoot>/.git for the same symlink reason. A timed-out
		// stat proves nothing, so it keeps neutralGitDir exactly as a gone path
		// does; if the mount really is stalled, git's own `-C path` blocks next,
		// and the deadline and the supervised wait below bound that.
		if info, err := BoundedStat(path); err == nil && info.IsDir() {
			cmd.Dir = path
		}
	}
	// Fail fast instead of blocking on a credential/passphrase prompt when a
	// remote needs auth and no terminal is attached. Force stable diagnostics so
	// repository classification is fail-closed and locale-independent.
	//
	// repoLocalGitEnvironment strips Git's repository-local selectors —
	// including the GIT_CONFIG_COUNT family — to block AMBIENT repo-local
	// selection (#4202), then re-applies the count entries the operator
	// forwarded WITH a host value through AF_GIT_FORWARDED so the claimed
	// config route stays live for af's credentialed git (#7903).
	cmd.Env = repoLocalGitEnvironment(environment)
	// Own process group so the deadline kills git AND its transport child
	// together. exec.CommandContext's default Cancel SIGKILLs only the git
	// process, leaving ssh / git-remote-https orphaned and still holding the
	// network connection (mirrors config.go's claude probe and the hook
	// runner, #610/#769/#856).
	execgroup.Lead(cmd)
	canceled := execgroup.WatchCancel(cmd)
	// Bound the post-exit wait: a transport child can inherit the capture pipes
	// and, without a bound, Output() would block on pipe EOF until that child
	// exits even after the deadline killed git (#856).
	cmd.WaitDelay = gitWaitDelay

	// execgroup.Output, not cmd.Output plus a group Reap. It still kills a
	// transport child that held the capture pipe past gitWaitDelay after git
	// exited, on every exit path, so a fetch never leaks a connection-holding
	// process (#769 pattern). What it no longer kills is a member of git's group
	// that holds none of git's pipes. Under ControlMaster/ControlPersist that is
	// the master's ProxyCommand (or ProxyJump's `ssh -W`), which OpenSSH leaves
	// in this group as the master's transport while the master itself detaches:
	// a group reap after a successful fetch killed it, and the master with it,
	// so every later fetch re-authenticated (#7121). A deadline still kills the
	// whole group: KillOnCancel's sweep, then a second once git has been waited,
	// keyed on the Cancel having run, which is what Reap gave it before (#7241).
	//
	// Supervised when ctx carries a deadline: a git the kernel will not let go of
	// after exec never returns from execgroup.Output, so past the deadline plus
	// waitAbandonGrace the runner stops waiting and reports the timeout instead
	// (#8072). Not gated on canceled(): giving up means the deadline ended the
	// call, whether or not os/exec got as far as calling Cancel. The process is
	// left running; the error carries errEndedByContext and the deadline, so
	// every caller reads it as the unknown a timeout already is. A stall before
	// exec, in the fork child's chdir(cmd.Dir) on Linux, is NOT rescued: the
	// vfork'd child keeps the parent's scheduler slot, the next stop-the-world
	// never completes, and the supervisor's timer stops with everything else.
	// That case is tracked in #8108.
	output, err, reaped := superviseGitOutput(ctx, cmd)
	if !reaped {
		return "", fmt.Errorf("git command failed: %w", endedByContext{gitNotReapedError(ctx, args)})
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// git itself exited (successfully — a non-zero exit would surface as an
		// ExitError, not ErrWaitDelay); only a transport child held the capture
		// pipe open past gitWaitDelay and was just killed. The command's output
		// is already complete, so this is not a failure (#676 precedent).
		err = nil
	}
	if err != nil {
		if canceled() {
			err = endedByContext{err}
		}
		if detail := commandFailureDetail(err); detail != "" {
			return string(output), fmt.Errorf("git command failed: %s (%w)", detail, err)
		}
		return string(output), fmt.Errorf("git command failed: %w", err)
	}

	return string(output), nil
}

// errEndedByContext marks a git failure its context caused: os/exec called
// Cancel, so the context ended git while it still ran (execgroup.WatchCancel),
// or the runner stopped waiting on a git it could not reap past the deadline
// (superviseGitOutput). It is what "timed out" means, where ctx.Err() alone is
// also true for a git that failed on its own while cleanup ran past the
// deadline.
var errEndedByContext = errors.New("git was ended by its context")

// endedByContext carries errEndedByContext beside git's own error without
// changing its text, so commandFailureDetail still finds the *exec.ExitError.
type endedByContext struct{ err error }

func (e endedByContext) Error() string   { return e.err.Error() }
func (e endedByContext) Unwrap() []error { return []error{e.err, errEndedByContext} }

func (g *GitWorktree) gitCommandEnvironment() []string {
	return append(afGitScopedEnvironment(sessionenv.Filter(os.Environ(), "", g.HookEnvironment())),
		"GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

// afGitConfigEnvName marks "af's own git runs in an af-scoped
// environment" on a credential-carrying docker session: the runtime
// emits it into the container env with the af-owned global gitconfig
// path, and the agent-server's env filter admits it, so it is present
// exactly where the lockdown was applied for provisioning children
// (#7891 R1). It is unset on the host daemon and on plain sessions.
// It is emitted even when the operator claimed every git-config route
// slot (#8002 N1): the marker no longer only means "config lockdown" —
// it also activates the SSH-transport/askpass selector scoping, which
// the all-claimed edge must not skip or the agent-server's own fetch
// would exec an image's GIT_SSH_COMMAND.
const afGitConfigEnvName = "AF_GIT_CONFIG"

// afGitForwardedEnvName carries the forwarded-WITH-value name set the
// runtime computed on the daemon side, so af's own git can tell an
// operator claim from an image value the env filter admitted. A
// passthrough-listed name whose host had no value emits no -e; the
// image's own ENV is what the claim then admits, and af's git must not
// honour it (#7891 N2). Emitted alongside AF_GIT_CONFIG.
const afGitForwardedEnvName = "AF_GIT_FORWARDED"

// afGitScopedEnvironment points git's config reads at the af-owned global
// file when the lockdown marker is set, one slot at a time (#7891 N1): a
// route name the operator forwarded with a host value keeps the
// operator's value and exempts only its own slot — a claimed system file
// stays claimed (no NOSYSTEM asserted over it), a claimed global keeps
// its file. Every UNclaimed slot gets af's root: NOSYSTEM=1, the af-owned
// GLOBAL file, SYSTEM and XDG redirects dropped. And every trust-family
// env name the operator did not forward with a value is dropped outright
// (#7891 N2): a claimed-but-hostless passthrough name would otherwise
// admit the image's GIT_SSL_NO_VERIFY or GIT_CONFIG_* pairs into af's
// credentialed git through the filter extras.
//
// The SSH-transport/askpass selector pairs get the same
// forwarded-or-default rule the provisioning preamble installs (#8002
// N1): this is the env EVERY git af itself runs in the container —
// the agent-server's own `fetch origin`, the archive push,
// worktree_push — so an image's GIT_SSH_COMMAND or GIT_ASKPASS must
// never exec for af's own fetch on the account path, where no
// container-env re-assert ever dominated it. A member the operator
// forwarded with a host value keeps the operator's value; every
// unclaimed member is dropped; a pair with no claim at all takes
// GitSelectorDefault's values — ssh and /bin/false, the same defaults
// the preamble exports and the credential-mount boundary re-asserts.
// GIT_SSH_VARIANT rides the drop rule too: an image's variant grammar
// would misshape the arguments af's pinned ssh reads. The agent's panes
// keep the image's own values — this filter is af's git only.
func afGitScopedEnvironment(environ []string) []string {
	file := os.Getenv(afGitConfigEnvName)
	if file == "" {
		return environ
	}
	forwarded := afGitForwardedSet()
	out := make([]string, 0, len(environ)+2)
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if !forwarded[name] && (afGitTrustName(name) || sessionenv.GitSelectorScopedName(name)) {
			continue
		}
		out = append(out, entry)
	}
	for _, pair := range sessionenv.GitTransportSelectorPairs {
		if forwarded[pair[0]] || forwarded[pair[1]] {
			// A claim on either member stands for the pair — the
			// unclaimed members were already dropped, so no image
			// value can outrank the operator's program.
			continue
		}
		for _, name := range pair {
			def, _ := sessionenv.GitSelectorDefault(name)
			out = append(out, name+"="+def)
		}
	}
	if !forwarded["GIT_CONFIG_NOSYSTEM"] && !forwarded["GIT_CONFIG_SYSTEM"] {
		out = append(out, "GIT_CONFIG_NOSYSTEM=1")
	}
	global := ""
	if forwarded["XDG_CONFIG_HOME"] {
		if xdg := afGitEnvValue(environ, "XDG_CONFIG_HOME"); xdg != "" {
			// GIT_CONFIG_GLOBAL replaces the XDG global too, so an
			// XDG-only claim delivers nothing under af's own file —
			// redirect af's git at the claimed file, which also keeps the
			// image's ~/.gitconfig shadowed (Codex on #7891 N1).
			global = strings.TrimSuffix(xdg, "/") + "/git/config"
		}
	}
	if !forwarded["GIT_CONFIG_GLOBAL"] {
		if global == "" {
			global = file
		}
		out = append(out, "GIT_CONFIG_GLOBAL="+global)
	}
	// A forwarded GIT_CONFIG_COUNT whose required pairs did not all arrive
	// usable fails every git call it animates — the same inert empty pin
	// the container boundary already installs (Codex on #7891).
	out, _ = sessionenv.NeutralizeIncompleteGitConfigCount(out)
	return out
}

// afGitEnvValue reads name's value out of a KEY=VALUE environ slice.
func afGitEnvValue(environ []string, name string) string {
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value
		}
	}
	return ""
}

// afGitForwardedSet parses the comma-separated host-valued name set the
// AF_GIT_FORWARDED marker carries.
func afGitForwardedSet() map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Split(os.Getenv(afGitForwardedEnvName), ",") {
		if name != "" {
			set[name] = true
		}
	}
	return set
}

// afGitTrustName reports whether name steers af's own git's trust,
// verification, config roots, or the programs its transport children
// exec from: git's TLS env family (the same TrustStripNames set the
// provisioning preamble unsets), the shared SSL pins, the config-file
// route names, the env-config injection family, af's own markers, and
// the exec-class program selectors GIT_EXEC_PATH (the directory git
// resolves every helper — ssh, git-remote-https, git-upload-pack — from
// first) and GIT_PROXY_COMMAND (exec'd verbatim as the connect proxy
// for git:// origins). Inside the lockdown such a name survives only
// when the operator forwarded it WITH a host value (#7891 N2); names
// outside the family carry either allowlisted or af-emitted values.
// The exec-class pair rides the same drop rule as GIT_SSH_VARIANT:
// no safe default is correct across images, so an unclaimed member is
// dropped outright (mirroring the provisioning preamble's
// gitEnvDropped classification for both names — the agent-server's
// scoped filter is the second wall for the same class).
func afGitTrustName(name string) bool {
	if sessionenv.TrustStripName(name) {
		return true
	}
	switch name {
	case "SSL_CERT_FILE", "SSL_CERT_DIR",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"XDG_CONFIG_HOME", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS",
		"GIT_EXEC_PATH", "GIT_PROXY_COMMAND",
		afGitConfigEnvName, afGitForwardedEnvName:
		return true
	}
	return strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}

// reinsertForwardedGitConfigCount restores operator-forwarded GIT_CONFIG_COUNT
// config routes that repositoryPathEnvironment stripped from environment. It is
// the claim-aware counterpart to repositoryPathEnvironment's unconditional
// count strip: repositoryPathEnvironment (added in #4202 to block AMBIENT
// repo-local selection) predates the AF_GIT_FORWARDED claim system (#7903) and
// strips every GIT_CONFIG_COUNT / GIT_CONFIG_PARAMETERS / GIT_CONFIG_KEY_* /
// GIT_CONFIG_VALUE_* entry with no notion of an operator claim — stripping the
// very count entries afGitScopedEnvironment deliberately preserved and leaving
// the operator's forwarded config route (http.sslCAInfo and friends) dead-on-
// arrival for af's credentialed git.
//
// environment is the pre-strip slice (afGitScopedEnvironment's output for af's
// own git); stripped is repositoryPathEnvironment(environment). A count entry
// present in environment AND claimed in the AF_GIT_FORWARDED set is a complete
// operator forward — afGitScopedEnvironment already dropped unforwarded count
// entries and NeutralizeIncompleteGitConfigCount pinned incomplete sets — so
// re-appending it after the strip delivers the operator's config. An ambient
// count (AF_GIT_FORWARDED unset, e.g. the host daemon) has no matching claim and
// stays stripped, preserving #4202's protection. repositoryPathEnvironment
// strips count-family entries by name, so stripped never holds one and the
// append never duplicates. Non-count forwarded routes (GIT_CONFIG_GLOBAL,
// GIT_CONFIG_SYSTEM, XDG_CONFIG_HOME, the TLS env names) are not in the strip
// list and need no re-insertion.
func reinsertForwardedGitConfigCount(environment, stripped []string) []string {
	forwarded := afGitForwardedSet()
	if len(forwarded) == 0 {
		return stripped
	}
	out := stripped
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if afGitForwardedConfigCountName(name, forwarded) {
			out = append(out, entry)
		}
	}
	return out
}

// afGitForwardedConfigCountName reports whether name is a GIT_CONFIG_COUNT,
// GIT_CONFIG_PARAMETERS, or indexed GIT_CONFIG_KEY_i / GIT_CONFIG_VALUE_i
// entry the operator forwarded WITH a host value through AF_GIT_FORWARDED —
// the count family afGitScopedEnvironment preserves (#7903) and
// repositoryPathEnvironment strips unconditionally (#4202). Only a name in the
// forwarded set qualifies, so an ambient count entry (no claim) is not
// re-injected even if it reached environment.
func afGitForwardedConfigCountName(name string, forwarded map[string]bool) bool {
	if !forwarded[name] {
		return false
	}
	switch name {
	case "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS":
		return true
	}
	return strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_")
}
