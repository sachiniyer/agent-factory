package config

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The drift gate for #3566.
//
// The load-time warning above covers the operator values af hands to a shell
// TODAY. Its whole point is that the set was derived from the CONSUMERS rather
// than from a plausible-looking list of key names — the survey found that
// remote_hooks, which the issue listed, never sees a shell at all, while
// sandbox.ssh, which it did not, does. A derivation is only worth anything if it
// stays derived, so this walks the tree and requires every shell-invocation site
// to be classified. A new consumer then either inherits the warning or fails
// here; it cannot quietly drift past both.
//
// Detection is deliberately WIDER than `exec.Command(…, "sh", "-c", …)`: it is
// every `-c` argument — written as a literal, or named by a string constant the
// scanner resolves. The narrow reading has a hole
// exactly where this issue lives — sessionenv/exec_unix.go runs the pane's
// program as []string{shell, "-c", command}, naming the shell through a
// variable, and that IS the site that turns program_overrides into a dash
// invocation. systemdunit's scope constructors and docker's appended argv would
// escape it too. Widening costs three `not-a-shell` entries (tmux's start
// directory, stat's format, ionice's scheduling class) and buys a detector that
// cannot be named around: a new consumer either classifies its site or goes red.
//
// Two limits, stated rather than papered over:
//
//   - Test files are not scanned. A test's shell string is authored by the test,
//     so there is no operator value to miss, and the alternative is a registry of
//     several hundred harness scripts nobody would read.
//   - tmux runs a pane command through /bin/sh itself, with no `-c` anywhere in
//     af's source. No AST scan can see that, which is the reason
//     program_overrides is warned about on its own merits rather than because
//     some site here happens to name it.

// shellSiteClass says what kind of string reaches the `-c` at a site.
type shellSiteClass string

const (
	// afAuthored: af composes the whole string. An operator value may be
	// EMBEDDED (a program name inside a docker script), but it arrived through a
	// path already covered elsewhere in this table.
	afAuthored shellSiteClass = "af-authored"
	// operatorConfig: a config value reaches the shell verbatim. rule.key must
	// name the config key, and that key must be one warnExecSeparator inspects.
	operatorConfig shellSiteClass = "operator-config"
	// operatorOther: operator-authored, but not from a config file — so the
	// config-load warning cannot reach it. rule.note must say where it comes
	// from and why it is out of the warning's reach.
	operatorOther shellSiteClass = "operator-not-config"
	// notAShell: the `-c` is some other program's flag.
	notAShell shellSiteClass = "not-a-shell"
)

// classifiedSite is one `-c` site's verdict. A function may hold several with
// DIFFERENT verdicts — prepareAccountUser asks `stat -c` a question and then
// runs a script through `sh -c` — so the classification is per site, in source
// order, not per function.
type classifiedSite struct {
	class shellSiteClass
	// keys are the config keys that can reach this site. A site may carry more
	// than one. Each must be one warnExecSeparator inspects, which
	// TestShellSites_OperatorConfigSitesNameAWarnedKey checks against
	// warnedShellValueKeys.
	keys []string
	// note explains the verdict for every other class.
	note string
}

// shellSiteRegistry classifies every `-c` site in the non-test tree, keyed by
// "<repo-relative file>:<enclosing function>" and listing that function's sites
// in source order. The list length is what stops a NEW site added inside an
// already-classified function from inheriting its neighbour's verdict.
//
// Line numbers are deliberately NOT part of the key. The survey this gate came
// from had already gone stale on line numbers by the time it was implemented.
var shellSiteRegistry = map[string][]classifiedSite{
	// ---- operator config values: covered by warnExecSeparator ----
	"internal/sessionenv/exec_unix.go:execInvocation": {{
		class: operatorConfig,
		keys:  []string{"program_overrides"},
		note: "the pane's program, run as `/bin/sh -c <command>` immediately before exec. This is the site " +
			"#3566 is about: an unscoped session never reaches the account boundary, so an `exec --` prefix " +
			"here dies with exit 127 and no explanation.",
	}},
	"internal/sessionenv/exec_unix.go:claimedExecInvocation": {{
		class: operatorConfig,
		keys:  []string{"program_overrides"},
		note: "the pane's program as the launcher ADMITTED it into the launch capability (not re-read from argv), run as `/bin/sh -c <command>` immediately before exec. Same operator keys as the unscoped site; this is the account-scoped half of the site " +
			"#3566 is about: an unscoped session never reaches the account boundary, so an `exec --` prefix " +
			"here dies with exit 127 and no explanation.",
	}},
	"move/script.go:RunScript": {{
		class: operatorConfig, keys: []string{"move_cmd"},
		note: "the operator's session-move script (W7.9), run as `sh -c <command>` on the daemon box with the " +
			"session's environment in reach. THE USER CHOOSES IT: move_cmd is a global-only manifest key " +
			"(sourceGlobalOnly), so an in-repo .agent-factory config that sets it is a load error, never a " +
			"warning — a repository must not choose a program af runs with the operator's credentials " +
			"(TestInRepoConfigRejectsMoveCmd, config/inrepo_move_cmd_test.go).",
	}},
	"daemon/archive_cleanup.go:runArchiveCleanupCommand": {{
		class: operatorConfig, keys: []string{"archive_cleanup_command"},
		note: "the operator's archive cleanup hook (#6316), run as `sh -c <command>` on the daemon box for each " +
			"session archived past archive_cleanup_after. THE USER CHOOSES IT: both keys are global-only manifest " +
			"keys, so an in-repo or personal-project value is a load error (TestArchiveCleanupKeysAreGlobalOnly).",
	}},
	"internal/pushcred/tokensource.go:runTokenCommand": {{
		class: operatorConfig, keys: []string{"hook_credentials.push_token_command"},
		note: "the operator's token command for lent push credentials (#8655), run as `sh -c <command>` on the " +
			"daemon box from /, with stdin empty and a bounded run. THE USER CHOOSES IT: [hook_credentials] is a " +
			"global or personal per-project table, never checked in — an in-repo value is a load error " +
			"(TestPushTokenSourceIsRejectedInRepo).",
	}},
	"session/archive_sandbox_reprovision.go:lsRemoteArgs": {{
		class: afAuthored,
		note: "`git -c <key>=<helper> ls-remote`: the `-c` is git's config flag, but the VALUE is a credential " +
			"helper beginning with `!`, which git runs through `sh`. So this site does hand an af-authored shell " +
			"snippet to a shell. The snippet is constant: githubEnvironmentCredential's helper reads variable " +
			"NAMES only (GH_TOKEN/GITHUB_TOKEN and the enterprise pair), and no URL or branch text is " +
			"interpolated; the origin host only scopes the config KEY, which git never shell-evaluates. " +
			"The origin URL and branch are plain argv after ls-remote. No operator value reaches the shell",
	}},
	"session/git/hooks.go:runPostWorktreeHooks": {{
		class: operatorConfig, keys: []string{"post_worktree_commands"}, note: "the plain child",
	}},
	"session/git/hooks_progress.go:(*hookProgress).command": {{
		class: operatorConfig, keys: []string{"post_worktree_commands"},
		note: "the scoped entry's receipt wrapper passes the operator command as $2 to `sh -c \"$2\"` " +
			"verbatim, both on first launch and when resuming the saved post_worktree_commands list; " +
			"adoptHookProgress delegates to runPostWorktreeHooks and adds no separate shell site",
	}},
	"daemon/archive_hook.go:runOnArchiveHook": {{
		class: operatorConfig, keys: []string{"on_archive_command"},
		note: "the resolved archive hook, in its own transient scope",
	}},
	"session/setup_hook.go:runSetupCommand": {{
		class: operatorConfig, keys: []string{"setup_commands"},
		note: "the repo's daemon-side setup hook entry (#6667), run as `sh -c <command>` in the source checkout",
	}},
	"session/backend_sandbox.go:(*sandboxProvisioner).buildRunCommand": {{
		class: operatorConfig, keys: []string{"sandbox.ssh"},
		note: "the operator's ssh command as a PREFIX: `sh -c '<sandbox.ssh> \"$@\"' af-sandbox <script>`",
	}},
	"session/sandbox_tunnel.go:(*sandboxProvisioner).spawnTunnel": {{
		class: operatorConfig, keys: []string{"sandbox.ssh"},
		note: "the same prefix, with -N -L appended for the port-forward child — the direct-spawn shape (#5564)",
	}},
	"session/sandbox_tunnel.go:spawnTunnelViaLifeline": {{
		class: operatorConfig, keys: []string{"sandbox.ssh"},
		note: "the same tunnel prefix, handed to the watch lifeline which execs `sh -c <script>` inside the " +
			"group it owns (#5564)",
	}},

	// ---- operator-authored, but not from a config file ----
	"daemon/watcher_lifeline.go:(*watcherSupervisor).startWithLifeline": {{
		class: operatorOther,
		note: "a watch task's command, from the task store rather than a config file, so no config load ever " +
			"sees it. Out of #3566's scope on purpose — the fix is a warning where the value is ADMITTED, " +
			"which for a task is task creation, not config load. This is the lifeline spawn (#5329): the " +
			"lifeline execs `<shell> -c <watch_cmd>` from these argv elements unchanged.",
	}},
	"daemon/watcher_lifeline.go:(*watcherSupervisor).startWatchProcess": {{
		class: operatorOther,
		note: "the same watch task command as startWithLifeline, on the direct-spawn path used when no " +
			"lifeline binary is available or it does not speak the protocol (#5329).",
	}},
	// ---- af-authored scripts ----
	"daemon/watcher_lifeline.go:startWatchGroupAnchor": {{
		class: afAuthored,
		note: "the watch run's group anchor: a fixed `trap '' TERM; printf x >&3; while read x; do :; done` " +
			"that keeps the run's process group non-empty until it is reaped, so no group signal can name " +
			"a reused number; the fd-3 byte is the anchor's own proof its TERM trap is installed (#5329)",
	}},
	"config/claude_probe.go:probeClaudeCommand": {
		{class: afAuthored, note: "zsh probe: source ~/.zshrc, then `which claude`"},
		{class: afAuthored, note: "bash probe: -i so aliases are defined, then `type claude`"},
		{class: afAuthored, note: "fallback probe: `which claude`"},
	},
	"internal/testguard/shellproof.go:proveShellSandbox": {{
		class: afAuthored,
		note: "`$SHELL -l -i -c env`: the script is the fixed word `env`, and the shell is the environment's own " +
			"SHELL (else /bin/sh). Only test binaries run it, to prove a pane shell still sees the HOME sandbox (#4469)",
	}},
	"daemon/vscode_start_gate.go:newGatedVSCodeCommand": {{
		class: afAuthored,
		note: "vscodeStartGateScript, a const in the same file; the binary and its args arrive as \"$@\" " +
			"positional parameters, never spliced into the script text",
	}},
	"session/backend_docker_agentserver.go:(*dockerProvisioner).startAgentServer": {{
		class: afAuthored,
		note: "af's own `af agent-server …` line. The operator's program is embedded, but shell-QUOTED as a " +
			"--program argument; it reaches a shell only later, in the container, through the pane path above.",
	}},
	"session/backend_docker_agentserver.go:(*dockerProvisioner).readBanner": {{
		class: afAuthored,
		note: "the banner poll script — `cat <banner>; kill -0 $(cat <pidfile>)` — composed from af " +
			"constants only; the operator's program name never reaches it",
	}},
	"session/recover_kept_workspace_docker.go:(*dockerProvisioner).refuseReplacingUnsavedWork": {{
		class: afAuthored,
		note: "the kept-workspace check (#8737) in a running container: `docker exec <id> env -i PATH=… sh -c <script>`. " +
			"The script is keptWorkScriptAt(\"/workspace\"), a fixed af-authored script; no operator value and no " +
			"session or host text is interpolated into it.",
	}},
	"session/recover_kept_workspace_docker.go:(*dockerProvisioner).checkStoppedContainer": {{
		class: afAuthored,
		note: "the kept-workspace check (#8737) in a throwaway copy of a stopped container: `docker run … --entrypoint sh " +
			"<image> -c 'exec env -i PATH=… sh -c \"$0\"' <script>`. Both the wrapper and the script " +
			"(keptWorkScriptAt(\"/workspace\")) are fixed af-authored text; no operator value is interpolated.",
	}},
	"session/backend_docker_env.go:(*dockerProvisioner).execSh": {{
		class: afAuthored, note: "af's container setup scripts (chmod, mkdir), composed with shellQuote",
	}},
	"session/backend_docker_account.go:(*dockerProvisioner).execSessionSh": {{
		class: afAuthored, note: "the same, run as the session's container user",
	}},
	"session/backend_docker_account.go:(*dockerProvisioner).prepareAccountUser": {
		{class: notAShell, note: "`stat -c %u:%g` — stat's format flag"},
		{class: afAuthored, note: "af's mkdir/chown script for the account-owned home"},
	},
	"internal/testguard/fixture_unix.go:StartGroupProcess": {{
		class: afAuthored,
		note: "groupPinScript, a const in the same file; the spawner pid and its start stamp " +
			"arrive as $1/$2 positional parameters, never spliced into the script text",
	}},
	"session/backend_docker_account_chown.go:(*dockerProvisioner).prepareNonAccountUser": {
		{class: afAuthored, note: "af's `id -u:$(id -g)` probe of the image's default user"},
		{class: afAuthored, note: "af's mkdir/chown script for the default-user HOME and workspace; paths are shellQuote'd"},
	},
	"session/backend_docker_account_chown.go:(*dockerProvisioner).readMountTable": {{
		class: afAuthored,
		note: "af's mkdir/pwd/mountinfo const script; the HOME and workspace paths arrive as $1/$2 " +
			"positional parameters, never spliced into the script text",
	}},
	"session/backend_docker_account_chown.go:(*dockerProvisioner).readMountTableFor": {{
		class: afAuthored,
		note: "the same const script for a single directory (the setup-hook staging dir); the path " +
			"arrives as the $1 positional parameter, never spliced into the script text",
	}},
	"session/backend_docker_account_chown.go:(*dockerProvisioner).reportSkippedMount": {{
		class: afAuthored,
		note: "the writability probe for a mount af declines to chown — the `test -w \"$1\" && test -x \"$1\"` " +
			"script is a fixed const and the mounted path arrives as the $1 positional parameter, never " +
			"spliced into the script text (#7563 R6)",
	}},
	"session/backend_docker_staging.go:(*dockerProvisioner).verifyWriteTargets": {{
		class: afAuthored,
		note: "the cp-fallback mount-table + leaf-symlink probe (#7577 item 2) — the same " +
			"`cd -- \"$N\" && pwd -P && cat /proc/self/mountinfo` shape readMountTable carries, plus a " +
			"`test -L` tail. Both destination parents and both leaf paths are af constants " +
			"(/usr/local/bin, /etc, the two payload paths) arriving as $1..$4 positional parameters, " +
			"never spliced into the script text; no operator value reaches this shell",
	}},
	"session/backend_docker_staging.go:(*dockerProvisioner).payloadDeliveryConfirmed": {{
		class: afAuthored,
		note: "the post-create delivery check (#7577 item 2 R2) — a fixed const test/wc script; the " +
			"af destination path, the staged file's size, and the policy destination are af-computed " +
			"values arriving as $1..$3 positional parameters, never spliced into the script text",
	}},
	"session/backend_docker_staging.go:(*dockerProvisioner).probeResolvedDestinations": {{
		class: afAuthored,
		note: "the in-image path-resolution probe (#7577 item 2 R1) — a fixed const script; af's " +
			"destination dirs/leafs arrive as $1..$4 and the operator's run_args mount destinations " +
			"as $5+ positional parameters, each used only inside double quotes (`cd -- \"$d\"`), " +
			"never spliced into the script text — a quoted positional is data, not code, so no " +
			"operator string reaches this shell as syntax",
	}},

	"session/host_program.go:(hostProgramProber).probePath": {{
		class: afAuthored,
		note:  "the login-shell PATH probe — the hostProbePathOnly / hostProbePathOnlyFish / hostProbePathOnlyCsh consts (one per login-shell family); the program name never reaches a shell (#5571 W2.1, #5768). POSIX/fish carry the nonce as a positional argument under -c; the csh family runs `<shell> -l` reading the script from stdin (BSD csh cannot reach login mode under -c) with the nonce inlined into the script text",
	}},

	// ---- not a shell at all ----
	"session/tmux/start.go:(*TmuxSession).start": {{
		class: notAShell, note: "`tmux new-session -c <dir>` — tmux's start-directory flag",
	}},
	"internal/sessionenv/account_environment_builtins.go:unwrapIonice": {{
		class: notAShell, note: "strings.HasPrefix(option, \"-c\") — ionice's scheduling-class flag, matched as text",
	}},
	"internal/sessionenv/account_environment_ionice.go:ioniceOriginalOption": {{
		class: notAShell,
		note: "strings.HasPrefix(option, \"-c\") — ionice's scheduling-class flag, matched as text to allowlist " +
			"the options the #4460 proof covers",
	}},
	"session/tmux/resume.go:codexGlobalOptionHasAttachedValue": {{
		class: notAShell, note: "strings.HasPrefix(arg, \"-c\") — codex's --config short flag, matched as text",
	}},
	"session/tmux/resume.go:codexExecOptionHasAttachedValue": {{
		class: notAShell, note: "the same, in `codex exec`'s own option grammar",
	}},
	"session/git/worktree_prune_guard.go:WorktreeDirtyEntries": {{
		class: notAShell,
		note: "`git -c core.fsmonitor= …` — git's per-invocation config override with an af-FIXED value, which UNSETS the " +
			"fsmonitor hook/daemon so a read-only probe cannot spawn it (#5136, #5189); no operator or repo value reaches it",
	}},
	"session/git/worktree_prune_apply.go:WorktreeUnrecoverableContent": {{
		class: notAShell,
		note: "`git -c core.fsmonitor= …` — git's per-invocation config override with an af-FIXED value, which UNSETS the " +
			"fsmonitor hook/daemon so a read-only probe cannot spawn it (#5136, #5189); no operator or repo value reaches it",
	}},
	"session/git/worktree_prune_guard.go:<file scope>": {{
		class: notAShell,
		note: "`git -c core.quotePath=false count-objects -v` — git's per-invocation config override with an af-FIXED value, " +
			"so the alternate listing prints raw bytes instead of octal escapes; no operator or repo value reaches it (#5189). It is the readObjectStoreListing var, so a test can count the listings a scan reads (#8994)",
	}},
	"session/git/worktree_prune_apply.go:gitlinkPaths": {{
		class: notAShell,
		note: "`git -c core.fsmonitor= …` — git's per-invocation config override with an af-FIXED value, which UNSETS the " +
			"fsmonitor hook/daemon so a read-only probe cannot spawn it (#5136, #5189); no operator or repo value reaches it",
	}},
	"session/tmux/session.go:codexCommandConfigValue": {{
		class: notAShell,
		note: "strings.HasPrefix(tok, \"-c\") — codex's --config short flag, matched as text to read the " +
			"operator's own -c overrides (#5238)",
	}},
	"session/tmux/session.go:skipCodexConfigOptions": {{
		class: notAShell,
		note: "the same -c/--config spellings, matched as text so resumeProgram can step past " +
			"codex's global options to the subcommand slot (#5238)",
	}},
	"internal/sessionenv/account_launch_proof.go:<file scope>": {{
		class: notAShell,
		note: "codexStartupArguments — the `-c check_for_update_on_startup=false` words af puts on a codex launch, " +
			"compared as text so an account refusal does not blame them on the user (#8382)",
	}},
	"proposal/git.go:gitConfigArgs": {{
		class: notAShell,
		note:  "`git -c <key>=<value>` — git's config flag, paired with the fixed literals of gitFixedConfig",
	}},
}

func TestShellSites_EveryShellSiteIsClassified(t *testing.T) {
	root := repoRootForShellSites(t)
	sites, err := scanShellSites(root)
	require.NoError(t, err)
	require.NotEmpty(t, sites, "the scanner found nothing; it has stopped looking rather than found a clean tree")

	unknown, mismatched, stale := classifyShellSites(sites, shellSiteRegistry)
	assert.Empty(t, unknown, "unclassified shell-invocation site(s): add each to shellSiteRegistry, "+
		"and if the site hands an OPERATOR value to the shell, wire that value into warnExecSeparator first")
	assert.Empty(t, mismatched, "a classified function's site count changed: re-read the function and update its rule")
	assert.Empty(t, stale, "shellSiteRegistry entries no longer match any site; delete them")
}

func TestShellSites_OperatorConfigSitesNameAWarnedKey(t *testing.T) {
	warned := map[string]bool{}
	for _, key := range warnedShellValueKeys {
		warned[key] = true
	}
	claimed := map[string]bool{}
	for site, rules := range shellSiteRegistry {
		for i, rule := range rules {
			switch rule.class {
			case operatorConfig:
				require.NotEmptyf(t, rule.keys, "%s site %d carries a config value but names no key", site, i)
				for _, key := range rule.keys {
					assert.Truef(t, warned[key],
						"%s hands %s to a shell, but %s is not in warnedShellValueKeys — the site would be "+
							"vouched for by a warning that does not inspect it", site, key, key)
					claimed[key] = true
				}
			default:
				assert.NotEmptyf(t, rule.note, "%s site %d must say why it is %s", site, i, rule.class)
			}
		}
	}
	for _, key := range warnedShellValueKeys {
		assert.Truef(t, claimed[key],
			"%s is warned about but no shell site claims it; either the consumer went away and the key should "+
				"go with it, or the gate has lost sight of the consumer", key)
	}
}

// TestShellSites_GateFailsOnAnUnclassifiedSite is the gate's own red. A gate
// that only ever runs against a tree it already passes on proves nothing about
// what it would do when a consumer is added.
func TestShellSites_GateFailsOnAnUnclassifiedSite(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "newconsumer"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "newconsumer", "run.go"), []byte(`package newconsumer

import "os/exec"

func RunOperatorCommand(command string) error {
	return exec.Command("sh", "-c", command).Run()
}
`), 0o644))

	sites, err := scanShellSites(tree)
	require.NoError(t, err)
	require.Len(t, sites, 1, "the scanner must see the new consumer")
	assert.Equal(t, "newconsumer/run.go", sites[0].File)
	assert.Equal(t, "RunOperatorCommand", sites[0].Func)

	unknown, _, _ := classifyShellSites(sites, shellSiteRegistry)
	require.Len(t, unknown, 1, "an unregistered consumer must be reported, not inherited")
	assert.Contains(t, unknown[0], "newconsumer/run.go:RunOperatorCommand")
}

// TestShellSites_GateFailsOnASecondSiteInAClassifiedFunction covers the way a
// function-keyed registry could be fooled: adding a shell call BESIDE one that
// is already classified. The count is what closes it.
func TestShellSites_GateFailsOnASecondSiteInAClassifiedFunction(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "run.go"), []byte(`package run

import "os/exec"

func Run(afScript, operatorValue string) {
	_ = exec.Command("sh", "-c", afScript)
	_ = exec.Command("sh", "-c", operatorValue)
}
`), 0o644))

	sites, err := scanShellSites(tree)
	require.NoError(t, err)
	require.Len(t, sites, 2)

	registry := map[string][]classifiedSite{
		"run.go:Run":  {{class: afAuthored, note: "af's own script"}},
		"gone.go:Old": {{class: afAuthored, note: "a consumer that has since been deleted"}},
	}
	unknown, mismatched, stale := classifyShellSites(sites, registry)
	assert.Empty(t, unknown)
	require.Len(t, mismatched, 1, "a second site under an existing key must not inherit its classification")
	assert.Contains(t, mismatched[0], "run.go:Run")
	assert.Contains(t, mismatched[0], "2")
	// The other direction: a rule for a site that no longer exists must be
	// reported too, so the registry cannot rot into a list of claims about code
	// that is gone.
	require.Equal(t, []string{"gone.go:Old"}, stale)
}

// TestShellSites_GateResolvesANamedShellFlag covers the way a literal-only
// scanner could be walked past: giving the flag a name. `exec.Command("sh",
// shellFlag, command)` is an ordinary shared-argv idiom, and a gate that missed
// it would claim coverage it does not have (#3705 review).
func TestShellSites_GateResolvesANamedShellFlag(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "sneaky"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "sneaky", "run.go"), []byte(`package sneaky

import "os/exec"

const shellFlag = "-c"

func RunOperatorCommand(command string) error {
	return exec.Command("sh", shellFlag, command).Run()
}
`), 0o644))

	sites, err := scanShellSites(tree)
	require.NoError(t, err)
	require.Len(t, sites, 1, "a named shell flag must be resolved, not skipped")
	assert.Equal(t, "sneaky/run.go", sites[0].File)
	assert.Equal(t, "RunOperatorCommand", sites[0].Func)

	unknown, _, _ := classifyShellSites(sites, shellSiteRegistry)
	require.Len(t, unknown, 1, "and it must still be reported as unclassified")
}

// TestShellSites_GateIgnoresAnUnrelatedConstant is the other side: resolving
// names must not turn every identifier into a site.
func TestShellSites_GateIgnoresAnUnrelatedConstant(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "run.go"), []byte(`package run

import "os/exec"

const listFlag = "-l"

func Run() error {
	return exec.Command("ls", listFlag, ".").Run()
}
`), 0o644))

	sites, err := scanShellSites(tree)
	require.NoError(t, err)
	assert.Empty(t, sites, "a constant that is not the shell command flag is not a shell site")
}

// shellSite is one place a `-c` argument is passed — literal or named constant.
type shellSite struct {
	File string // repo-relative, slash-separated
	Func string // enclosing function or method
	Line int
}

func (s shellSite) key() string { return s.File + ":" + s.Func }

// scanShellSites parses every non-test Go file under root and returns the sites
// in file/line order.
//
// Two passes, because a shell flag does not have to be written as a literal at
// the call: `const shellFlag = "-c"` followed by exec.Command("sh", shellFlag,
// command) is an ordinary way to share an argv, and a scanner that only matched
// BasicLits would let that consumer through while claiming to enumerate them all
// (#3705 review). The first pass records every string constant in the tree; the
// second resolves identifiers against it.
func scanShellSites(root string) ([]shellSite, error) {
	files, err := parseTreeFiles(root)
	if err != nil {
		return nil, err
	}
	constants := stringConstants(files)
	var sites []shellSite
	for _, file := range files {
		sites = append(sites, shellSitesInFile(file.fset, file.ast, file.rel, constants)...)
	}
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].File != sites[j].File {
			return sites[i].File < sites[j].File
		}
		return sites[i].Line < sites[j].Line
	})
	return sites, nil
}

type parsedFile struct {
	rel  string
	fset *token.FileSet
	ast  *ast.File
}

func parseTreeFiles(root string) ([]parsedFile, error) {
	var files []parsedFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// node_modules and vendor hold third-party code af does not run;
			// testdata deliberately holds files that need not even parse. Nothing
			// else is skipped — web/embed.go is Go and is scanned like any other.
			switch d.Name() {
			case ".git", "vendor", "node_modules", "testdata":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		fset := token.NewFileSet()
		parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", rel, parseErr)
		}
		files = append(files, parsedFile{rel: filepath.ToSlash(rel), fset: fset, ast: parsed})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, nil
}

// stringConstants maps every declared name in the tree that is initialized to a
// string literal to that literal.
//
// Names are collected WITHOUT package qualification, so a collision is possible.
// It resolves in the direction that cannot hide a consumer: a name that is "-c"
// anywhere makes every mention of that name a reported site, which at worst asks
// a human to classify one extra place. The reverse — preferring the non-shell
// meaning — would silently drop the site the gate exists to catch.
func stringConstants(files []parsedFile) map[string]string {
	values := map[string]string{}
	for _, file := range files {
		for _, decl := range file.ast.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
				continue
			}
			for _, spec := range gen.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range value.Names {
					if i >= len(value.Values) {
						continue
					}
					lit, ok := value.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					unquoted, err := strconv.Unquote(lit.Value)
					if err != nil {
						continue
					}
					if existing, seen := values[name.Name]; seen && existing == shellCommandFlag {
						continue // never downgrade a name that means "-c" somewhere
					}
					values[name.Name] = unquoted
				}
			}
		}
	}
	return values
}

// shellCommandFlag is the flag every POSIX shell takes its command string after.
const shellCommandFlag = "-c"

// shellSitesInFile reports every `-c` argument in a call's argument list or in a
// slice/array literal — the two ways an argv is written. A `-c` compared in a
// switch or an if is not an invocation and is not reported.
func shellSitesInFile(fset *token.FileSet, file *ast.File, rel string, constants map[string]string) []shellSite {
	var sites []shellSite
	collect := func(node ast.Node, funcName string) {
		ast.Inspect(node, func(n ast.Node) bool {
			var exprs []ast.Expr
			switch typed := n.(type) {
			case *ast.CallExpr:
				exprs = typed.Args
			case *ast.CompositeLit:
				exprs = typed.Elts
			default:
				return true
			}
			for _, expr := range exprs {
				if isDashC(expr, constants) {
					sites = append(sites, shellSite{File: rel, Func: funcName, Line: fset.Position(expr.Pos()).Line})
				}
			}
			return true
		})
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			collect(fn, funcDeclName(fn))
			continue
		}
		// A package-level var may still hold an argv literal.
		collect(decl, "<file scope>")
	}
	return sites
}

func funcDeclName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + exprString(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func exprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return "*" + exprString(e.X)
	case *ast.IndexExpr:
		return exprString(e.X)
	case *ast.IndexListExpr:
		return exprString(e.X)
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	}
	return "?"
}

func isDashC(expr ast.Expr, constants map[string]string) bool {
	switch typed := expr.(type) {
	case *ast.BasicLit:
		if typed.Kind != token.STRING {
			return false
		}
		value, err := strconv.Unquote(typed.Value)
		return err == nil && value == shellCommandFlag
	case *ast.Ident:
		return constants[typed.Name] == shellCommandFlag
	case *ast.SelectorExpr:
		// A qualified name (pkg.ShellFlag) resolves on the selector, since the
		// scan is package-unqualified by design — see stringConstants.
		return constants[typed.Sel.Name] == shellCommandFlag
	}
	return false
}

// classifyShellSites compares scanned sites against a registry and returns the
// three ways they can disagree: sites with no rule, rules whose site count no
// longer matches, and rules that match nothing at all.
func classifyShellSites(sites []shellSite, registry map[string][]classifiedSite) (unknown, mismatched, stale []string) {
	lines := map[string][]int{}
	var order []string
	for _, site := range sites {
		if _, seen := lines[site.key()]; !seen {
			order = append(order, site.key())
		}
		lines[site.key()] = append(lines[site.key()], site.Line)
	}
	sort.Strings(order)
	for _, key := range order {
		rules, ok := registry[key]
		if !ok {
			unknown = append(unknown, fmt.Sprintf("%s (lines %v)", key, lines[key]))
			continue
		}
		if len(rules) != len(lines[key]) {
			mismatched = append(mismatched, fmt.Sprintf("%s: registry classifies %d site(s), tree has %d (lines %v)",
				key, len(rules), len(lines[key]), lines[key]))
		}
	}
	registryKeys := make([]string, 0, len(registry))
	for key := range registry {
		registryKeys = append(registryKeys, key)
	}
	sort.Strings(registryKeys)
	for _, key := range registryKeys {
		if len(lines[key]) == 0 {
			stale = append(stale, key)
		}
	}
	return unknown, mismatched, stale
}

// repoRootForShellSites walks up to the repository root. It SKIPS rather than
// fails when the tree is not there, matching repoRootForDocs: the package must
// stay testable from a module cache, where there is no tree to walk.
func repoRootForShellSites(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get cwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if info, err := os.Stat(filepath.Join(dir, "session")); err == nil && info.IsDir() {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("the repository tree is not present in this checkout; the shell-site drift gate needs it")
		}
		dir = parent
	}
}
