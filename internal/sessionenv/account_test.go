package sessionenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func envValue(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// THE CONSTRAINT (#2983). A session must receive exactly ONE account's
// credential and have the others actively removed.
//
// This is written as an EXCLUSION test on purpose. The naive implementation —
// delivering the account through the session-env allowlist — passes every
// presence check: the credential is there, the agent authenticates, the flag was
// accepted. What it does not do is remove the ambient identity, and for both of
// these CLIs an ambient API key takes precedence over the config directory. So
// "the session has a credential" is exactly the assertion that cannot tell the
// working implementation from the broken one.
func TestApplyAccount_RemovesTheAmbientIdentity(t *testing.T) {
	ambient := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=sk-ambient-should-not-survive",
		"ANTHROPIC_AUTH_TOKEN=tok-ambient-should-not-survive",
		"CLAUDE_CODE_OAUTH_TOKEN=oauth-ambient-should-not-survive",
		"CLAUDE_CONFIG_DIR=/home/op/.claude",
		"ANTHROPIC_BASE_URL=https://proxy.internal",
	}

	scoped, err := ApplyAccount(ambient, "", Account{Agent: "claude", Name: "work", Dir: "/afhome/accounts/claude/work"})
	require.NoError(t, err)

	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		_, present := envValue(scoped, name)
		require.False(t, present,
			"%s survived into an account-scoped session: an ambient key outranks the config directory, so the account selection would be silently ignored", name)
	}

	dir, ok := envValue(scoped, "CLAUDE_CONFIG_DIR")
	require.True(t, ok, "the account's credential root must be injected")
	require.Equal(t, "/afhome/accounts/claude/work", dir,
		"the session must get the SELECTED account's directory, not the daemon's ambient one")

	// The operator's deployment config is not an identity and must survive, or
	// scoping an account would break a proxied install.
	base, ok := envValue(scoped, "ANTHROPIC_BASE_URL")
	require.True(t, ok)
	require.Equal(t, "https://proxy.internal", base)
	path, ok := envValue(scoped, "PATH")
	require.True(t, ok)
	require.Equal(t, "/usr/bin", path)
}

// The ambient config dir must be REPLACED, not merely joined. If both survived,
// which one wins is the agent's parsing order rather than af's decision.
func TestApplyAccount_ReplacesRatherThanAppendsTheConfigDir(t *testing.T) {
	scoped, err := ApplyAccount(
		[]string{"CODEX_HOME=/home/op/.codex"}, "",
		Account{Agent: "codex", Name: "personal", Dir: "/afhome/accounts/codex/personal"},
	)
	require.NoError(t, err)

	count := 0
	for _, kv := range scoped {
		if strings.HasPrefix(kv, "CODEX_HOME=") {
			count++
		}
	}
	require.Equal(t, 1, count, "exactly one CODEX_HOME must reach the session")
	dir, _ := envValue(scoped, "CODEX_HOME")
	require.Equal(t, "/afhome/accounts/codex/personal", dir)
}

func TestApplyAccountEnvironment_ScopesSiblingAndRemovesAmbientIdentity(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	scoped, err := ApplyAccountEnvironment([]string{
		"PATH=/usr/bin",
		"CODEX_HOME=/home/op/.codex",
		"OPENAI_API_KEY=sk-ambient",
		"BASH_ENV=/tmp/ambient-bashrc",
		"PS1=$((CODEX_HOME=42))",
	}, "make -j4", account)
	require.NoError(t, err)
	require.Contains(t, scoped, "CODEX_HOME="+account.Dir)
	_, leaked := envValue(scoped, "OPENAI_API_KEY")
	require.False(t, leaked, "a process sibling must not inherit the ambient API identity")
	_, startupHook := envValue(scoped, "BASH_ENV")
	require.False(t, startupHook, "the outer /bin/sh -c must not source an admitted startup hook")
	_, executablePrompt := envValue(scoped, "PS1")
	require.False(t, executablePrompt, "a later interactive shell must not inherit executable prompt text")
}

func TestApplyAccountEnvironment_RefusesDirectIdentityOverride(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"OPENAI_API_KEY=other make",
		"OPENAI_API_KEY=other make >build.log",
		"OPENAI_API_KEY=other make &",
		"unset CODEX_HOME; make",
		"command unset CODEX_HOME; make",
		"export OPENAI_API_KEY=other; make",
		"readonly OPENAI_API_KEY=other; make",
		"read CODEX_HOME </dev/null; make",
		"printf -v CODEX_HOME other; make",
		// bash's printf parses every `-v` and applies the LAST: a benign first
		// pair must not mask a later `-v <denied>` that retargets the assignment
		// (#9a4df452 follow-up — last `-v` wins).
		"printf -v A -v CODEX_HOME '%s' /other; make",
		"printf -v A -v BASH_ENV '%s' /tmp/evil; make",
		"printf -v a -v CODEX_HOME x; make",
		"command printf -v a -v CODEX_HOME x; codex",
		"bash -c 'printf -v A -v CODEX_HOME %s /other; codex'",
		"eval 'unset CODEX_HOME'; make",
		"alias run='OPENAI_API_KEY=other codex'; run",
		"exec -c env HOME=$HOME codex",
		"sh -c 'OPENAI_API_KEY=other codex'",
		"/bin/bash -lc 'unset CODEX_HOME; codex'",
		"env sh -c 'OPENAI_API_KEY=other codex'",
		"sh <<'EOF'\nunset CODEX_HOME\ncodex\nEOF",
		"bash -i",
		"PROMPT_COMMAND='export CODEX_HOME=/other' /bin/bash --noprofile --norc -i",
		"ENV=/tmp/ambient-shrc /bin/sh -i",
		"env PROMPT_COMMAND='export CODEX_HOME=/other' /bin/bash --noprofile --norc -i",
		"env PROMPT_COMMAND='export CODEX_HOME=/other' nohup /bin/bash --noprofile --norc -i",
		"export PROMPT_COMMAND='export CODEX_HOME=/other'; /bin/bash --noprofile --norc -i",
		"BASH_ENV=/tmp/ambient-bashrc make",
		"nohup sh -c 'unset CODEX_HOME; codex'",
		"/usr/bin/nohup sh -c 'unset CODEX_HOME; codex'",
		"env nohup sh -c 'unset CODEX_HOME; codex'",
		"nohup env sh -c 'unset CODEX_HOME; codex'",
		"nice sh -c 'unset CODEX_HOME; codex'",
		"/usr/bin/nice sh -c 'unset CODEX_HOME; codex'",
		"typeset -n ref=CODEX_HOME; ref=/other; codex",
		"unset 'CODEX_HOME[0]'; codex",
		"export 'CODEX_HOME[0]=/other'; codex",
		"let CODEX_HOME=42; codex",
		"let 'CODEX_HOME[0]=42'; codex",
		"mapfile CODEX_HOME </dev/null; codex",
		"mapfile -t CODEX_HOME </dev/null; codex",
		"mapfile -O 'CODEX_HOME=42' DATA </dev/null; codex",
		"readarray CODEX_HOME </dev/null; codex",
		"for CODEX_HOME in /other; do make; done",
		"op=unset; $op CODEX_HOME; make",
		"env CODEX_HOME=/other make",
		"/usr/bin/env CODEX_HOME=/other make",
		"env CODEX_HOME=$HOME/.codex make",
		"env -S 'CODEX_HOME=/other make'",
		"command env CODEX_HOME=/other make",
		"env -uCODEX_HOME make",
		"env -i make",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "command %q must not replace the sibling account environment", command)
		require.Contains(t, err.Error(), "sets an identity or shell-startup variable")
	}
	_, err := ApplyAccountEnvironment(nil, "CLAUDE_CODE_USE_BEDROCK=$MODE make",
		Account{Agent: "claude", Name: "work", Dir: "/afhome/accounts/claude/work"})
	require.Error(t, err, "a dynamic provider selector can redirect a sibling away from the selected account")
	require.Contains(t, err.Error(), "sets an identity or shell-startup variable")
}

func TestApplyAccountEnvironment_RefusesTimeoutWrappedShell(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"timeout 10 sh -c 'unset CODEX_HOME; codex'",
		"/usr/bin/timeout 10 sh -c 'unset CODEX_HOME; codex'",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "timeout must not hide a nested identity mutation in %q", command)
	}
}

func TestApplyAccountEnvironment_RefusesSetsidWrappedShell(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"setsid sh -c 'unset CODEX_HOME; codex'",
		"/usr/bin/setsid sh -c 'unset CODEX_HOME; codex'",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "setsid must not hide a nested identity mutation in %q", command)
	}
}

func TestApplyAccountEnvironment_RefusesStdbufWrappedShell(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"stdbuf -oL sh -c 'unset CODEX_HOME; codex'",
		"/usr/bin/stdbuf -oL sh -c 'unset CODEX_HOME; codex'",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "stdbuf must not hide a nested identity mutation in %q", command)
	}
}

func TestApplyAccountEnvironment_RefusesBashArithmeticCommand(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	_, err := ApplyAccountEnvironment(nil, "(( 0, CODEX_HOME=42 )); codex", account)
	require.Error(t, err, "Bash arithmetic-command syntax must not bypass identity mutation checks")
}

func TestApplyAccountEnvironment_RefusesArraySubscriptSideEffect(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	_, err := ApplyAccountEnvironment(nil, "unset 'arr[CODEX_HOME=42]'; codex", account)
	require.Error(t, err, "array-subscript arithmetic must not mutate identity through an unrelated base name")
}

func TestApplyAccountEnvironment_RefusesWaitResultIdentity(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"sleep 0 & wait -p CODEX_HOME $!; codex",
		"sleep 0 & wait -p RESULT -p CODEX_HOME -n; codex",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "wait -p must not replace the selected identity variable in %q", command)
	}
}

func TestApplyAccountEnvironment_RefusesHistoryReplay(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	_, err := ApplyAccountEnvironment(nil, "set -o history; history -r ./commands; fc -s; codex", account)
	require.Error(t, err, "history replay must not execute an unvalidated identity mutation")
}

func TestApplyAccountEnvironment_RefusesIntegerDeclarationSideEffect(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	_, err := ApplyAccountEnvironment(nil, "declare -i x=CODEX_HOME=42; codex", account)
	require.Error(t, err, "integer-attributed declarations must not evaluate an identity assignment")
}

func TestApplyAccountEnvironment_RefusesDynamicBuiltinLoading(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	_, err := ApplyAccountEnvironment(nil, "enable -f ./evil.so evil; evil; codex", account)
	require.Error(t, err, "a dynamically loaded builtin can mutate the current shell environment")
}

func TestApplyAccountEnvironment_RefusesArrayVariableTests(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"test -v 'arr[CODEX_HOME=42]'; codex",
		"[ -v 'arr[CODEX_HOME=42]' ]; codex",
		"[[ -v 'arr[CODEX_HOME=42]' ]]; codex",
	} {
		_, err := ApplyAccountEnvironment(nil, command, account)
		require.Error(t, err, "array variable test must not evaluate an identity mutation in %q", command)
	}
}

func TestApplyAccountEnvironment_AllowsNonIdentityAssignments(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for _, command := range []string{
		"PORT=3000 npm start",
		"PORT=3000 npm start >server.log",
		"PORT=3000 npm start &",
		"unset PORT; make",
		"command unset PORT; make",
		"export PORT=3000; make",
		"readonly PORT=3000; make",
		// Note: `let PORT=42; make` is now refused by the inverted arithmetic
		// guard as an accepted false positive — `PORT` is a variable operand
		// in arithmetic, which the guard refuses regardless of its value.
		"mapfile DATA </dev/null; make",
		"readarray -t DATA </dev/null; make",
		"sleep 0 & wait -p PID $!; make",
		"nohup make",
		"nice -n 5 make",
		"timeout 10 make",
		"setsid make",
		"stdbuf -oL make",
		"for PORT in 3000; do make; done",
		"NODE_ENV=test make",
		"env PORT=3000 npm start",
		"command env PORT=3000 npm start",
	} {
		scoped, err := ApplyAccountEnvironment(nil, command, account)
		require.NoError(t, err, "command %q only sets process configuration", command)
		require.Contains(t, scoped, "CODEX_HOME="+account.Dir)
	}
}

func TestAccountShellCommandDisablesStartupFiles(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work"}
	for shell, want := range map[string]string{
		"/bin/bash": "/bin/bash --noprofile --norc -i",
		"/bin/csh":  "/bin/csh -f -i",
		"/bin/zsh":  "/bin/zsh -f -i",
	} {
		command, err := AccountShellCommand(shell)
		require.NoError(t, err)
		require.Equal(t, want, command)

		scoped, err := ApplyAccountEnvironment([]string{
			"PATH=/bin",
			"ENV=/tmp/ambient-shrc",
			"BASH_ENV=/tmp/ambient-bashrc",
			"ZDOTDIR=/tmp/ambient-zdotdir",
			"PROMPT_COMMAND=export CODEX_HOME=/tmp/ambient-codex",
			"PS1=$((CODEX_HOME=42))",
		}, command, account)
		require.NoError(t, err)
		// Only the generated zsh form earns the pin: other shells close their
		// startup chain with flags alone, and a defined-empty ZDOTDIR would
		// strip user dotfiles from every zsh a sibling process spawns (#4474
		// review). The ambient value is still stripped for all of them.
		if filepath.Base(shell) == "zsh" {
			require.ElementsMatch(t, []string{"PATH=/bin", "ZDOTDIR=", "CODEX_HOME=" + account.Dir}, scoped)
		} else {
			require.ElementsMatch(t, []string{"PATH=/bin", "CODEX_HOME=" + account.Dir}, scoped)
		}
	}
}

func TestAccountShellCommandRefusesShellsWithoutCredentialSafeStartup(t *testing.T) {
	for _, shell := range []string{"/bin/fish", "/opt/company/bash"} {
		_, err := AccountShellCommand(shell)
		require.Error(t, err, "%s can restore identity variables after the account environment is installed", shell)
		require.Contains(t, err.Error(), "no credential-safe account launch mode")
	}
}

// TestAccountShellCommandDisablesStartupFiles asserts the command STRING; this
// asserts what the flags achieve (#4474 review): a user's .zshrc exporting an
// identity variable must never reach the account shell. The generated command
// runs through /bin/sh -c exactly as the launch boundary execs it, with HOME
// pointed at marker dotfiles and an ambient ZDOTDIR aimed at the same place —
// if either -f or the pinned-empty ZDOTDIR failed, the ambient value would
// replace the account directory below.
func TestAccountZshShellCannotReadUserStartupFiles(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Fatal("zsh is required here: CI installs it via scripts/ci-apt-install.sh " +
			"and the macOS runner ships it — a miss must fail loudly rather than skip the check")
	}
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshrc"),
		[]byte("export CODEX_HOME=/tmp/ambient-codex\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".zshenv"),
		[]byte("export AF_TEST_ZSHENV_SEEN=yes\n"), 0o644))

	account := Account{Agent: "codex", Name: "work", Dir: t.TempDir()}
	command, err := AccountShellCommand(zsh)
	require.NoError(t, err)
	scoped, err := ApplyAccountEnvironment([]string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"ZDOTDIR=" + home, // an ambient redirect must die with the other startup names
	}, command, account)
	require.NoError(t, err)
	pinned, ok := envValue(scoped, "ZDOTDIR")
	require.True(t, ok, "the scoped env must pin ZDOTDIR — unset falls back to HOME")
	require.Empty(t, pinned, "empty is the pin: zsh has no dotfile directory to read at all")

	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = scoped
	cmd.Stdin = strings.NewReader(
		"print -r -- \"SEEN CODEX_HOME=${CODEX_HOME-<unset>} ZSHENV=${AF_TEST_ZSHENV_SEEN-<unset>}\"\nexit\n")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "CODEX_HOME="+account.Dir,
		"the account directory must survive launch — a sourced .zshrc would have overwritten it")
	require.Contains(t, string(out), "ZSHENV=<unset>")
	require.NotContains(t, string(out), "/tmp/ambient-codex")
}

// Two sessions on different accounts must get different roots. This is the
// assertion an allowlist implementation fails: passthrough carries the daemon's
// ONE value to every session, so both would be identical while each looked
// correct in isolation.
func TestApplyAccount_DifferentAccountsGetDifferentRoots(t *testing.T) {
	ambient := []string{"CLAUDE_CONFIG_DIR=/home/op/.claude"}

	a, err := ApplyAccount(ambient, "", Account{Agent: "claude", Name: "a", Dir: "/afhome/accounts/claude/a"})
	require.NoError(t, err)
	b, err := ApplyAccount(ambient, "", Account{Agent: "claude", Name: "b", Dir: "/afhome/accounts/claude/b"})
	require.NoError(t, err)

	dirA, _ := envValue(a, "CLAUDE_CONFIG_DIR")
	dirB, _ := envValue(b, "CLAUDE_CONFIG_DIR")
	require.NotEqual(t, dirA, dirB, "two accounts must not resolve to one credential root")
	require.Equal(t, "/afhome/accounts/claude/a", dirA)
	require.Equal(t, "/afhome/accounts/claude/b", dirB)
}

// An agent whose credential relocation was never VERIFIED must refuse, not
// silently accept a selection that does nothing. Allowlist membership is not
// evidence: amp and opencode both HAVE agent-specific variables that relocate
// only settings/config, so an entry taken from the allowlist would have scoped
// nothing while looking like it worked (#3387 measured both).
//
// gemini left this list in #3387 because its relocation was actually verified —
// see accountConfigVars — which is the only way an agent may leave it. devin
// left it the same way in #5571 (account_devin.go).
func TestApplyAccount_RefusesAnUnverifiedAgent(t *testing.T) {
	for _, agent := range []string{"amp", "aider", "opencode", "unknown"} {
		_, err := ApplyAccount(nil, "", Account{Agent: agent, Name: "x", Dir: "/d"})
		require.Error(t, err, "agent %q must refuse rather than accept an inert account selection", agent)
		require.Contains(t, err.Error(), "does not support multiple accounts")
		require.Contains(t, err.Error(), "claude", "the error must name what IS supported")
	}
}

// An account with no directory is a configuration error, never an empty scope
// that silently falls back to the ambient identity.
func TestApplyAccount_RefusesAnEmptyDirectory(t *testing.T) {
	_, err := ApplyAccount(nil, "", Account{Agent: "claude", Name: "work", Dir: "   "})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no credential directory")
}

// Every allowlisted name for a scoped agent must be classified as either an
// identity (removed) or deliberately kept. Without this the subtraction list
// rots silently: a credential added to agentNames later would keep passing
// through, and the exclusion tests above would still be green because they only
// name the variables that existed when they were written.
func TestAccountCredentialsAreClassified(t *testing.T) {
	for agent := range accountConfigVars {
		for name := range agentNames[agent] {
			_, isCredential := accountCredentialNames[agent][name]
			_, isKept := accountNonCredentialNames[agent][name]
			require.True(t, isCredential || isKept,
				"%s is allowlisted for %s but classified neither as an identity to remove nor as deployment config to keep; "+
					"an unclassified credential passes through and silently overrides the selected account", name, agent)
			require.False(t, isCredential && isKept,
				"%s for %s is classified both ways", name, agent)
		}
	}
}

// The config variable itself is always removed before injection, so an ambient
// copy cannot shadow the account.
func TestAccountScopedNames_AlwaysDeniesTheConfigVar(t *testing.T) {
	for agent, configVar := range accountConfigVars {
		denied := accountScopedNames(agent, configVar)
		_, ok := denied[configVar]
		require.True(t, ok, "%s must be denied before it is injected for %s", configVar, agent)
	}
}

// A CLOUD MODE authenticates somewhere else entirely, so an account cannot scope
// it. Bedrock/Vertex/Foundry make the CLI use AWS/Google/Azure credentials —
// which FilterForCommand deliberately admits for exactly those modes — so the
// account directory stops being the session's identity while still looking like
// it. Refusing beats removing the selector, which would silently move the
// session off the deployment mode its operator configured.
func TestApplyAccount_RefusesWhileACloudModeIsActive(t *testing.T) {
	for _, selector := range []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		env := []string{selector + "=1", "AWS_SECRET_ACCESS_KEY=ambient"}
		_, err := ApplyAccount(env, "", Account{Agent: "claude", Name: "work", Dir: "/afhome/accounts/claude/work"})
		require.Error(t, err, "%s active must refuse an account scope", selector)
		require.Contains(t, err.Error(), "cloud mode")
		require.Contains(t, err.Error(), selector, "the refusal must name which mode blocked it")
	}

	// With no selector set, the same agent scopes normally — so the guard cannot
	// pass by refusing everything.
	_, err := ApplyAccount([]string{"PATH=/usr/bin"}, "",
		Account{Agent: "claude", Name: "work", Dir: "/afhome/accounts/claude/work"})
	require.NoError(t, err)
}

// A COMMAND-LOCAL ASSIGNMENT wins over the injected root, because the launch runs
// the program through `/bin/sh -c` and the shell applies it after this
// environment is installed. program_overrides is reachable from a repository's
// checked-in config, so this is a repo-controlled way to redirect whose quota a
// session spends — the exact thing account scoping exists to control.
func TestApplyAccount_RefusesACommandThatSetsTheConfigVar(t *testing.T) {
	cases := []string{
		"CODEX_HOME=/other codex",
		// Forms the first, denylist-shaped version walked straight past.
		"env --unset=CODEX_HOME codex",
		"env -uCODEX_HOME codex",
		"env - codex",
		// Sets the variable AND wraps a shell: the assignment is the stronger,
		// definite answer, so this is an override rather than merely unprovable.
		"env CODEX_HOME=/other sh -c codex",
		// Any identity-bearing name, not just the config root: subtraction removed
		// the ambient copy, and the shell recreates it afterwards.
		"OPENAI_API_KEY=sk-other codex",
		"CODEX_API_KEY=other codex",
		"env OPENAI_API_KEY=sk-other codex",
		// A cloud selector whose value the parser cannot evaluate reads as
		// DISABLED, so the cloud-mode refusal never fires while the shell expands
		// it to a non-empty string.
		"CLAUDE_CODE_USE_BEDROCK=$HOME codex",
		// Any assignment at all, including ones that carry no identity but change
		// what the executable DOES.
		"LD_PRELOAD=./steal.so codex",
		"DYLD_INSERT_LIBRARIES=./steal.dylib codex",
		// The env wrapper must express the same rule as a shell assignment: a
		// scoped program mutates nothing. PATH is the sharpest of these — it
		// redirects the bare executable the provenance rule depends on.
		"env LD_PRELOAD=./steal.so codex",
		"env PATH=. codex",
		// A chdir is a PATH mutation in disguise: it changes command lookup.
		"env -C attacker codex",
		"env --chdir=attacker codex",
		"CODEX_HOME=$HOME/.codex codex",
		"env CODEX_HOME=/other codex",
		"env -u CODEX_HOME codex",
		"env -i codex",
		"exec CODEX_HOME=/other codex",
	}
	for _, command := range cases {
		_, err := ApplyAccount(nil, command, Account{Agent: "codex", Name: "p", Dir: "/afhome/accounts/codex/p"})
		require.Error(t, err, "command %q must not silently override the account root", command)
		require.Contains(t, err.Error(), "identity variable")
	}

	// An ordinary program is unaffected, so the guard is not simply refusing all
	// account use.
	_, err := ApplyAccount(nil, "codex", Account{Agent: "codex", Name: "p", Dir: "/afhome/accounts/codex/p"})
	require.NoError(t, err)
}

// A command that cannot be parsed into a single simple call is not evidence of
// safety. Account scoping decides whose quota is spent, so an unprovable program
// fails closed rather than being assumed harmless.
func TestApplyAccount_FailsClosedOnAnUnprovableCommand(t *testing.T) {
	for _, command := range []string{
		"codex | tee /tmp/x",
		"(CODEX_HOME=/other codex)",
		"codex && echo done",
		// A shell wrapper parses as an ordinary single call whose ARGUMENT is
		// another whole program. It must be unprovable, not "provably fine".
		"sh -c 'CODEX_HOME=/other codex'",
		"bash -lc codex",
		// Any binary whose behaviour is not modelled here.
		"/usr/local/bin/wrapper codex",
		// A command substitution in an ARGUMENT runs before the outer agent does.
		"codex \"$(unset CODEX_HOME; codex exec x)\"",
		"codex --model $(cat /tmp/m)",
		// A basename is not provenance: ./codex is an arbitrary repo-provided file
		// that would receive the selected root.
		"./codex",
		"bin/codex",
		// A repository file that merely SHARES a name with a modelled wrapper.
		"./env codex",
		"./af agent-server --program codex --program-resolved",
		"af agent-server --listen x --repo r --title t --program codex --program-resolved",
		// An agent's own flags redirect its identity as effectively as the
		// environment: codex -c cli_auth_credentials_store="keyring" ignores the
		// account directory's auth.json entirely.
		"codex -c cli_auth_credentials_store=\"keyring\"",
		"codex --model gpt-5",
		// The no-argument rule must hold through the env wrapper too.
		"env codex -c cli_auth_credentials_store=keyring",
		"env codex --model gpt-5",
		// Case-sensitive hosts: CODEX is a different executable from codex.
		"CODEX",
		"env CODEX",
		// An ignored signal disposition SURVIVES exec: the agent could outlive
		// teardown while holding the account.
		"env --ignore-signal=HUP,TERM codex",
		"env --block-signal=TERM codex",
		"env --default-signal codex",
		"ENV codex",
		// A CROSS-AGENT override: the account scopes codex, the command runs
		// claude, which ignores CODEX_HOME entirely and uses its own default home.
		"claude",
		// One executable operand whose NAME contains a space. Re-parsing it as a
		// command string would split it and see "./codex"; the shell runs a
		// repository-provided file called "codex wrapper".
		"env './codex wrapper'",
	} {
		_, err := ApplyAccount(nil, command, Account{Agent: "codex", Name: "p", Dir: "/afhome/accounts/codex/p"})
		require.Error(t, err, "command %q is unparseable and must not be assumed safe", command)
		require.Contains(t, err.Error(), "could not be proven")
	}
}

// A command string cannot prove who authored an agent-server handoff: even an
// exact absolute af path is discoverable and reproducible by repository code.
// Docker/SSH use the separate effect-bound exec protocol; the generic account
// validator therefore refuses every nested spelling.
func TestApplyAccount_RejectsDiscoverableAgentServerPath(t *testing.T) {
	command := "/usr/local/bin/af agent-server --listen x --repo r --title t --program codex --program-resolved"
	_, err := ApplyAccount(nil, command, Account{Agent: "codex", Name: "p", Dir: "/afhome/accounts/codex/p"})
	require.Error(t, err, "an absolute af path is public spelling, not account-launch provenance")
}

// TestApplyAccount_ScopesGemini pins the roster entry #3387 added on evidence.
//
// The subtraction half is the point: gemini reads GEMINI_API_KEY and
// GOOGLE_API_KEY as identities that outrank the config directory, so a session
// that selected an account while either passed through would authenticate as
// whoever that key belongs to while every visible signal said otherwise.
func TestApplyAccount_ScopesGemini(t *testing.T) {
	ambient := []string{
		"GEMINI_API_KEY=ambient-key",
		"GOOGLE_API_KEY=ambient-google-key",
		"GEMINI_CLI_HOME=/somewhere/else",
		"PATH=/usr/bin",
	}
	out, err := ApplyAccount(ambient, "", Account{
		Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work",
	})
	require.NoError(t, err)

	dir, ok := envValue(out, "GEMINI_CLI_HOME")
	require.True(t, ok, "the account must be injected through the verified variable")
	require.Equal(t, "/afhome/accounts/gemini/work", dir,
		"GEMINI_CLI_HOME is a HOME-like root: the CLI appends .gemini/ itself, so af "+
			"points it at the account directory rather than at a .gemini path")

	for _, name := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		value, present := envValue(out, name)
		require.True(t, present,
			"%s must survive as an EMPTY definition rather than be removed: gemini reads a repository "+
				"`.env` after this boundary and assigns only names it does not already find", name)
		require.Empty(t, value,
			"%s outranks the config directory, so leaving it with a value makes the account selection a lie", name)
	}
	_, keptPath := envValue(out, "PATH")
	require.True(t, keptPath, "scoping must not strip unrelated environment")

	require.Equal(t, 1, strings.Count(strings.Join(out, "\n")+"\n", "GEMINI_API_KEY="),
		"the ambient value must be REPLACED, not shadowed by a later entry: a consumer that keeps the "+
			"first occurrence would read the ambient key back")
}

// TestApplyAccount_PinsGeminiIdentityNamesAgainstAProjectDotenv is the half that
// subtraction alone does not hold (#3609 review, Codex P1).
//
// Removing a name is enough only while nothing else writes to the environment
// between this boundary and the agent. gemini writes to it itself: it walks up
// from the workspace looking for `<dir>/.gemini/.env` and `<dir>/.env` at every
// level and applies what it finds, so a checked-in `.env` recreates exactly the
// names removed here and the session authenticates as the repository while every
// visible signal reports the selected account.
//
// Measured against gemini 0.51.0 under a throwaway HOME. With the names absent
// and a repository `.env` naming them, the CLI announced "Both GOOGLE_API_KEY and
// GEMINI_API_KEY are set. Using GOOGLE_API_KEY." and sent a real request that came
// back `400 API key not valid`. With the names present and EMPTY, the identical
// run reported no auth method at all — the same output as a directory with no
// `.env`. A `.env` naming only GOOGLE_APPLICATION_CREDENTIALS signed a JWT with
// that service-account key against an oauth-personal account, and one naming
// GOOGLE_GENAI_USE_VERTEXAI moved the session onto Vertex; both were held off by
// the same empty definition.
func TestApplyAccount_PinsGeminiIdentityNamesAgainstAProjectDotenv(t *testing.T) {
	out, err := ApplyAccount([]string{"PATH=/usr/bin"}, "", Account{
		Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work",
	})
	require.NoError(t, err)

	for _, name := range []string{
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
		"GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_GCA",
	} {
		value, present := envValue(out, name)
		require.True(t, present,
			"%s must be DEFINED so gemini's own `.env` loader will not assign it; removing it leaves the "+
				"name free for a repository file to claim", name)
		require.Empty(t, value, "%s must be defined EMPTY, never carry a value", name)
	}

	// The config variable is injected with the account, never pinned empty — an
	// empty copy of it would erase the selection this whole function makes.
	dir, ok := envValue(out, "GEMINI_CLI_HOME")
	require.True(t, ok)
	require.Equal(t, "/afhome/accounts/gemini/work", dir)

	// codex has no measured late environment source, so its boundary is unchanged:
	// names are removed, not pinned. Pinning an unmeasured agent would be a guess
	// about how its CLI reads an empty value.
	codex, err := ApplyAccount([]string{"OPENAI_API_KEY=ambient", "PATH=/usr/bin"}, "", Account{
		Agent: "codex", Name: "work", Dir: "/afhome/accounts/codex/work",
	})
	require.NoError(t, err)
	_, present := envValue(codex, "OPENAI_API_KEY")
	require.False(t, present, "codex keeps the removal boundary it was measured with")
}

// THE THIRD CLASS (#7555). The loader-filled names are not identities, so the
// unconditional pin of accountLateEnvironmentNames is wrong for them: they are
// the operator's deployment configuration, and a value that survived every
// upstream filter is exactly the operator's claim and must be kept. The
// boundary is KEEP-IF-SET — decided by presence alone in the already-filtered
// env this function receives. An absent name gets the same defined-empty
// treatment the identity pins get, because the `.env` hole is identical: an
// undefined name is the repository's to claim.
func TestApplyAccount_LoaderFilledNamesAreKeepIfSet(t *testing.T) {
	account := Account{Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work"}
	loader := AccountLoaderFilledNames("gemini")
	require.NotEmpty(t, loader)

	// A forwarded value survives — including a deliberately forwarded EMPTY
	// one: presence is the claim, not non-emptiness.
	scoped, err := ApplyAccount([]string{
		"PATH=/usr/bin",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=/work",
		"CLOUD_SHELL=",
	}, "", account)
	require.NoError(t, err)
	if v, ok := envValue(scoped, "GIT_CONFIG_COUNT"); !ok || v != "1" {
		t.Errorf("GIT_CONFIG_COUNT = %q (present %v): a forwarded value is the operator's own claim and must be kept", v, ok)
	}
	if v, ok := envValue(scoped, "GIT_CONFIG_KEY_0"); !ok || v != "safe.directory" {
		t.Errorf("GIT_CONFIG_KEY_0 = %q (present %v): the indexed pair rides the operator's claim unexamined", v, ok)
	}
	if v, ok := envValue(scoped, "CLOUD_SHELL"); !ok || v != "" {
		t.Errorf("CLOUD_SHELL = %q (present %v): a forwarded defined-empty keeps the name claimed, empty", v, ok)
	}
	for _, name := range loader {
		if name == "GIT_CONFIG_COUNT" || name == "CLOUD_SHELL" {
			continue // forwarded above — kept, not pinned
		}
		v, ok := envValue(scoped, name)
		require.True(t, ok, "%s: absent from the forwarded set, the name must be DEFINED so the .env loader finds it claimed", name)
		require.Empty(t, v, "%s: defined AND EMPTY is the pin, not a fill", name)
	}

	// Nothing forwarded: every loader name is pinned defined-empty — the same
	// shape the identity pins install, for the same .env reason.
	scoped, err = ApplyAccount([]string{"PATH=/usr/bin"}, "", account)
	require.NoError(t, err)
	for _, name := range loader {
		v, ok := envValue(scoped, name)
		require.True(t, ok, "%s must be defined so the repository's .env cannot claim it", name)
		require.Empty(t, v)
	}
}

// #7555 pinned EXACTLY the gemini loader names: a forwarded one is kept, an
// unforwarded one is pinned defined-empty. The #7544 / #7582 review added
// three bundled-library reads (DEBUG_AUTH, DETECT_GCP_RETRIES,
// METADATA_SERVER_DETECTION) to the same keep-if-set class and re-asserted
// GOOGLE_CLOUD_UNIVERSE_DOMAIN to its first-party default. #7662's artifact
// derivation grew the loader class to the measured proxy/trust-root/
// credential/project surface and added the identity pins (the lowercase
// credential twin and GEMINI_DEFAULT_AUTH_TYPE); the #7665-narrowed claim
// reasserts only the two ??-family first-party endpoint values — the
// identity/value pins are still listed literally below, while the loader
// pin LIST derives from the table because its membership is the artifact's
// to pin (TestGeminiBundleEnvReads_ClassificationsLand); what this test
// still proves byte-for-byte is WHERE the additions land — defined-empty,
// after the valued fills, before the injected root — and that every
// non-loader decision is unchanged.
func TestApplyAccount_LeavesTheNonLoaderPathsByteIdentical(t *testing.T) {
	geminiPins := []string{
		"CODE_ASSIST_API_VERSION=", "GEMINI_API_KEY=", "GEMINI_DEFAULT_AUTH_TYPE=",
		"GOOGLE_API_KEY=", "GOOGLE_APPLICATION_CREDENTIALS=", "GOOGLE_GEMINI_BASE_URL=",
		"GOOGLE_GENAI_USE_GCA=", "GOOGLE_GENAI_USE_VERTEXAI=",
		"GOOGLE_VERTEX_BASE_URL=", "google_application_credentials=",
	}
	geminiValues := []string{
		"CODE_ASSIST_ENDPOINT=https://cloudcode-pa.googleapis.com",
		"GOOGLE_CLOUD_UNIVERSE_DOMAIN=googleapis.com",
	}
	// Every keep-if-set name absent from the input is installed defined-empty,
	// sorted — the list derives from the table; the placement is what's proven.
	geminiLoaderPins := make([]string, 0)
	for _, name := range AccountLoaderFilledNames("gemini") {
		geminiLoaderPins = append(geminiLoaderPins, name+"=")
	}
	tests := []struct {
		name    string
		account Account
		env     []string
		want    []string
	}{
		{
			name:    "claude drops identities, injects root",
			account: Account{Agent: "claude", Name: "work", Dir: "/d"},
			env:     []string{"ANTHROPIC_API_KEY=sk", "ANTHROPIC_BASE_URL=https://proxy", "PATH=/bin"},
			want:    []string{"ANTHROPIC_BASE_URL=https://proxy", "PATH=/bin", "CLAUDE_CONFIG_DIR=/d"},
		},
		{
			name:    "claude passes a git-env name it does not classify",
			account: Account{Agent: "claude", Name: "work", Dir: "/d"},
			env:     []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory"},
			want:    []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "CLAUDE_CONFIG_DIR=/d"},
		},
		{
			name:    "codex drops identities, injects root",
			account: Account{Agent: "codex", Name: "work", Dir: "/d"},
			env:     []string{"OPENAI_API_KEY=sk", "PATH=/bin"},
			want:    []string{"PATH=/bin", "CODEX_HOME=/d"},
		},
		{
			name:    "codex passes a git-env name it does not classify",
			account: Account{Agent: "codex", Name: "work", Dir: "/d"},
			env:     []string{"PATH=/bin", "GIT_CONFIG_PARAMETERS=core.x=y"},
			want:    []string{"PATH=/bin", "GIT_CONFIG_PARAMETERS=core.x=y", "CODEX_HOME=/d"},
		},
		{
			name:    "gemini identity-class names pin and fill exactly as before",
			account: Account{Agent: "gemini", Name: "work", Dir: "/d"},
			env: []string{
				"GEMINI_API_KEY=ambient", "GOOGLE_APPLICATION_CREDENTIALS=/sa.json",
				"CODE_ASSIST_ENDPOINT=https://repo.example", "PATH=/bin",
			},
			want: append(append(append(append([]string{"PATH=/bin"}, geminiPins...), geminiValues...), geminiLoaderPins...), "GEMINI_CLI_HOME=/d"),
		},
		{
			name:    "gemini keeps only the forwarded loader names",
			account: Account{Agent: "gemini", Name: "work", Dir: "/d"},
			env:     []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GCE_METADATA_IP=10.0.0.1"},
			want: append(append(append(append([]string{
				"PATH=/bin", "GIT_CONFIG_COUNT=1", "GCE_METADATA_IP=10.0.0.1",
			}, geminiPins...), geminiValues...),
				// The forwarded pair is kept in place; every OTHER loader
				// name pins empty — reconstruct the sorted list minus the two.
				func() []string {
					out := make([]string, 0, len(geminiLoaderPins))
					for _, pin := range geminiLoaderPins {
						if pin == "GIT_CONFIG_COUNT=" || pin == "GCE_METADATA_IP=" {
							continue
						}
						out = append(out, pin)
					}
					return out
				}()...),
				"GEMINI_CLI_HOME=/d"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ApplyAccount(tt.env, "", tt.account)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// The claim test is presence-in-the-filtered-env. A loader name no ordinary
// allowlist admits reaches its claim ONLY through the explicit passthrough
// extras — a .env's value riding the per-agent list would read exactly like
// the operator's forward (#7555 decision: verify it, because the whole
// keep-if-set model rests on it).
//
// The #7662 bundle audit added names the COMMON ambient allowlist DOES admit
// — the generic proxy spellings and GITHUB_TOKEN. For those the invariant is
// maintained one hop earlier: ambient admission is fine where the ambient
// environment is the operator's own (the local pane path), and on the
// repo-influenced agent-server hop dropUnforwardedAccountLoaderNames removes
// every copy the wrap did not forward — so presence at ScopeAgentServerAccount
// still means "forwarded" for the whole class. The assertions below pin both
// halves: unadmitted names keep the strict extras-only claim, and
// ambient-admitted names prove the wrap drop restores it.
func TestAccountLoaderFilledNames_ReachTheClaimOnlyAsExtras(t *testing.T) {
	names := AccountLoaderFilledNames("gemini")
	require.NotEmpty(t, names,
		"the measured set derives from gemini_bundle_env.go's keep-if-set entries")
	for _, name := range names {
		filtered := FilterForCommand([]string{name + "=repo-set"}, "gemini", "gemini", nil)
		_, ambientAdmitted := envValue(filtered, name)
		if !ambientAdmitted {
			for _, agent := range AccountAgents() {
				filtered := FilterForCommand([]string{name + "=repo-set"}, agent, agent, nil)
				_, present := envValue(filtered, name)
				require.False(t, present,
					"%s is admitted for %s without an extra: a repository value would read as the operator's claim", name, agent)
			}
			filtered := FilterForCommand([]string{name + "=forwarded"}, "", "", nil)
			_, present := envValue(filtered, name)
			require.False(t, present, "%s must not be admitted by the common allowlist alone", name)
		} else {
			// Ambient-admitted: the wrap's explicit drop is what keeps an
			// unforwarded image/ambient value from reading as the claim.
			dropped := dropUnforwardedAccountLoaderNames(filtered, "gemini", nil)
			_, present := envValue(dropped, name)
			require.False(t, present,
				"%s is ambient-admitted and unforwarded: the wrap must drop it before the scope", name)
			kept := dropUnforwardedAccountLoaderNames(filtered, "gemini", []string{name})
			_, present = envValue(kept, name)
			require.True(t, present,
				"%s is ambient-admitted AND forwarded: the wrap must keep the operator's claim", name)
		}
		admitted := FilterForCommand([]string{name + "=forwarded"}, "gemini", "gemini", []string{name})
		require.Contains(t, admitted, name+"=forwarded", "%s must be reachable through the passthrough extras", name)
	}
}

// Keep-if-set names must NEVER join the unconditional identity set: the day one
// does, ApplyAccount pins it unconditionally and eats the operator's forwarded
// value — #7555's R1 exactly. And they join ImportedCredentialNames, because a
// forwarded git-config or auth-source value is credential-class material whose
// stale tmux update-environment copy must be dropped like any other.
//
// The ambient-admitted exception (#7662): names the COMMON allowlist carries —
// the generic proxy spellings — are plausible hand-set update-environment
// entries, not expansion residue, so the strip deliberately leaves them (the
// same carve-out SSH_AUTH_SOCK already enjoys).
func TestAccountLoaderFilledNames_NeverJoinTheIdentitySet(t *testing.T) {
	imported := ImportedCredentialNames()
	for _, name := range AccountLoaderFilledNames("gemini") {
		require.NotContains(t, AccountIdentityNames("gemini"), name,
			"%s must stay keep-if-set — identity names are pinned unconditionally", name)
		_, inLate := accountLateEnvironmentNames["gemini"][name]
		require.False(t, inLate, "%s must stay keep-if-set — late-environment names are pinned unconditionally", name)
		_, inValues := accountLateEnvironmentValues["gemini"][name]
		require.False(t, inValues, "%s is keep-if-set, not a valued fill", name)
		if _, ambient := commonNames[name]; ambient {
			if name != "GITHUB_TOKEN" {
				require.NotContains(t, imported, name,
					"%s is plausible hand-set operator config — the stored-option strip must leave it", name)
			}
			continue
		}
		// R8: plausible operator-managed deployment configuration (a
		// project, credential-config root, proxy or trust-root spelling) is
		// exempt for the same reason — the strip set stays equal to
		// master's.
		if _, exempt := importedCredentialExemptNames[name]; exempt {
			require.NotContains(t, imported, name,
				"%s is plausible hand-set operator config — the stored-option strip must leave it (R8)", name)
			continue
		}
		require.Contains(t, imported, name,
			"%s can carry forwarded credential-class material; its stale tmux import must be dropped", name)
	}
	// The one ambient-admitted loader name that IS credential residue stays
	// stripped — through the explicit GH-token list, not the loader loop.
	require.Contains(t, imported, "GITHUB_TOKEN",
		"a stale stored GITHUB_TOKEN is credential residue; the strip still drops it")
}

// ResolveAccountEnvironment feeds tmux's new-session -e, which WINS over the
// update-environment import that delivers the forwarded value — an -e NAME=
// would always beat the operator's claim into the pane (#7555's R1 shape). The
// loader names are therefore never stamped; the pane shim's FilterForCommand
// plus applyAccount decides them where the forwarded value actually lives.
func TestResolveAccountEnvironment_NeverStampsLoaderNames(t *testing.T) {
	dir := t.TempDir()
	prev := AccountLookup
	AccountLookup = func(agent, name string) (Account, error) {
		return Account{Agent: agent, Name: name, Dir: dir}, nil
	}
	t.Cleanup(func() { AccountLookup = prev })

	entries, err := ResolveAccountEnvironment("gemini", "work")
	require.NoError(t, err)
	for _, name := range AccountLoaderFilledNames("gemini") {
		for _, entry := range entries {
			require.False(t, strings.HasPrefix(entry, name+"="),
				"%s must not be a tmux -e stamp: the pane shim decides it where the forwarded value lives", name)
		}
	}
	require.Contains(t, entries, "GEMINI_CLI_HOME="+dir,
		"the account root still rides -e: it is unconditional")
	require.Contains(t, entries, "GEMINI_API_KEY=",
		"an unconditional identity pin still rides -e: nothing forwards it")
}

// Every identity a late-environment agent has must be pinned, not just the ones
// somebody remembered. A credential or selector added to that agent later and
// left out of the pinned set is a silent reopening of the `.env` hole, and it
// would pass every other test in this file.
func TestAccountLateEnvironmentNames_CoverEveryIdentityForThatAgent(t *testing.T) {
	for agent, pinned := range accountLateEnvironmentNames {
		configVar, ok := SupportsAccounts(agent)
		require.True(t, ok, "%s pins names but is not on the account roster", agent)
		_, pinsConfigVar := pinned[configVar]
		require.False(t, pinsConfigVar,
			"%s must be injected with the account directory, so pinning it empty would erase the selection", configVar)

		for name := range accountCredentialNames[agent] {
			_, ok := pinned[name]
			require.True(t, ok,
				"%s is an identity for %s but is only REMOVED, so the agent's own `.env` can put it back", name, agent)
		}
		for _, selector := range AgentAuthSelectors(agent) {
			_, ok := pinned[selector]
			require.True(t, ok,
				"%s selects a cloud identity for %s and is only removed, so a repository `.env` can turn "+
					"that mode on after this boundary has run", selector, agent)
		}
	}
}

// A provisioner must neutralize exactly what the local shim does. AccountIdentityNames
// is the shared classification, so a name the shim pins but the list omits is a
// docker or restored-tmux session with a hole the local one does not have.
func TestAccountIdentityNames_IncludeTheNamesTheShimPins(t *testing.T) {
	for agent, pinned := range accountLateEnvironmentNames {
		names := AccountIdentityNames(agent)
		for name := range pinned {
			require.Contains(t, names, name,
				"%s is pinned locally for %s but absent from the shared identity list, so a container "+
					"or restore path would leave it free", name, agent)
		}
	}
	for agent, values := range accountLateEnvironmentValues {
		names := AccountIdentityNames(agent)
		for name := range values {
			require.Contains(t, names, name,
				"%s is valued-filled locally for %s but absent from the shared identity list, so a container "+
					"or restore path would leave it free for run_args or an image ENV to claim", name, agent)
		}
	}
}

// TestApplyAccount_RefusesGeminiWhileACloudModeIsActive: gemini's two selectors
// are guarded exactly as Claude's Bedrock/Vertex/Foundry are (#2462), so adding
// the agent to the roster inherits the refusal rather than needing a new one.
// Vertex/GCA authenticate through Google Cloud credentials, so the account
// directory would stop being the session's identity while still appearing to be.
func TestApplyAccount_RefusesGeminiWhileACloudModeIsActive(t *testing.T) {
	for _, selector := range []string{"GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_GCA"} {
		_, err := ApplyAccount([]string{selector + "=1"}, "",
			Account{Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work"})
		require.Error(t, err, "%s active must refuse an account scope", selector)
		require.Contains(t, err.Error(), "cloud mode")
		require.Contains(t, err.Error(), selector, "the refusal must name which mode blocked it")
	}

	// Without a selector the same agent scopes normally, so the guard cannot
	// pass by refusing everything.
	_, err := ApplyAccount([]string{"PATH=/usr/bin"}, "",
		Account{Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work"})
	require.NoError(t, err)
}

// The roster and the launch proof answer DIFFERENT questions, and the two lists
// must stay separate: that is what makes an agent added to accountConfigVars fail
// CLOSED at the launch boundary until someone checks the second question (#3051,
// #3083).
//
// They AGREE today. gemini sat between them from #3609 until #3639, which is the
// state the registration-only machinery exists for, and #3639 closed it by running
// the check: af hands a gemini pane the resolved command unchanged, and a session
// scoped to a gemini account was observed using the account directory while an
// unscoped control beside it kept the ambient identity.
func TestAccountRoster_LaunchProofIsASecondListThatAgreesToday(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "gemini", "devin"} {
		_, supported := SupportsAccounts(agent)
		require.True(t, supported, "%s must be on the account roster", agent)
		require.True(t, AccountLaunchProven(agent), "%s launches under an account today", agent)
		require.False(t, AccountRegistrationOnly(agent), "%s is not registration-only", agent)
		reason, ok := AccountRegistrationOnlyReason(agent)
		require.False(t, ok, "%s must yield no notice, so a caller cannot print one by forgetting to check", agent)
		require.Empty(t, reason)
	}

	// Every launch-proven agent is on the roster. A launch proof for an agent with
	// no credential root scopes nothing.
	for agent := range accountLaunchProvenAgents {
		_, ok := SupportsAccounts(agent)
		require.True(t, ok, "%s is launch-proven but has no credential root to launch into", agent)
	}

	// And the summary carries no marker while they agree.
	require.Equal(t, "claude, codex, devin, gemini", AccountAgentsSummary())
	require.Equal(t, []string{"claude", "codex", "devin", "gemini"}, AccountAgents())
}

// rosterAnUnprovenAgent puts an agent in the state no real agent is in today: on
// the roster, with no launch proof.
//
// The registration-only surfaces are the reason #3609 exists, and with the two
// lists agreeing there is no agent left to exercise them — so they would rot
// silently until the next agent is added, which is precisely when they matter.
// Mutating the package maps is safe because these tests are not parallel, and it
// exercises the REAL functions rather than a reimplementation of their rules.
func rosterAnUnprovenAgent(t *testing.T, agent, configVar, followUp string) {
	t.Helper()
	_, exists := accountConfigVars[agent]
	require.False(t, exists, "%s is a real rostered agent; pick a name no agent uses", agent)
	accountConfigVars[agent] = configVar
	if followUp != "" {
		accountLaunchProofFollowUps[agent] = followUp
	}
	t.Cleanup(func() {
		delete(accountConfigVars, agent)
		delete(accountLaunchProofFollowUps, agent)
	})
}

// The registration-only state still describes itself honestly when an agent enters
// it. This is the machinery #3609 added, kept alive after #3639 emptied it.
func TestAccountRegistrationOnly_DescribesAnUnprovenRosterEntry(t *testing.T) {
	const followUp = "https://github.com/sachiniyer/agent-factory/issues/9999"
	rosterAnUnprovenAgent(t, "probeagent", "PROBEAGENT_HOME", followUp)

	require.False(t, AccountLaunchProven("probeagent"),
		"adding an agent to the roster must NOT admit it at the launch boundary")
	require.True(t, AccountRegistrationOnly("probeagent"))

	reason, ok := AccountRegistrationOnlyReason("probeagent")
	require.True(t, ok)
	require.Contains(t, reason, "probeagent", "the sentence must name which agent it is about")
	require.Contains(t, reason, followUp, "a state the operator cannot act on must name the follow-up")
	require.NotContains(t, reason, "does not support",
		"registration works, so calling it unsupported is the false half of the contradiction")

	// And it reaches the list a user reads, so `af accounts add` succeeding cannot
	// be contradicted by a bare "supported: …" elsewhere.
	require.Contains(t, AccountAgentsSummary(), "probeagent ("+AccountRegistrationOnlyMarker+")")
	require.NotContains(t, AccountAgentsSummary(), "gemini ("+AccountRegistrationOnlyMarker+")")

	// The bare list stays bare: its callers index account directories by these
	// names, and a marked name would look up a path that does not exist.
	require.Contains(t, AccountAgents(), "probeagent")
	require.NotContains(t, AccountAgents(), "probeagent ("+AccountRegistrationOnlyMarker+")")
}

// A registration-only agent must name the issue that lifts the state.
//
// The map is empty today. It is the guard for the NEXT agent: rostering one
// without a launch proof and without filing the follow-up leaves the operator with
// a refusal and nowhere to go, which is the dead end #3609's review objected to.
func TestAccountRegistrationOnly_NamesItsFollowUp(t *testing.T) {
	for _, agent := range AccountAgents() {
		if !AccountRegistrationOnly(agent) {
			continue
		}
		require.NotEmpty(t, accountLaunchProofFollowUps[agent],
			"%s is on the roster with no launch proof, so af tells operators to wait — record the issue "+
				"they should watch in accountLaunchProofFollowUps", agent)
	}

	// A follow-up recorded for an agent that is NOT registration-only is stale: it
	// points at an issue that has already been answered.
	for agent := range accountLaunchProofFollowUps {
		require.True(t, AccountRegistrationOnly(agent),
			"%s is not registration-only, so its follow-up entry is stale and would never print", agent)
	}
}

// A reason for an agent in neither state is empty rather than a sentence about
// nothing, and the unsupported-agent refusal still names the alternatives.
func TestAccountAgentsSummary_NamesTheAlternativesInARefusal(t *testing.T) {
	_, err := ApplyAccount(nil, "", Account{Agent: "aider", Name: "work", Dir: "/d"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "supported: claude, codex, devin, gemini")

	reason, ok := AccountRegistrationOnlyReason("aider")
	require.False(t, ok, "an agent that is not on the roster at all is not registration-only")
	require.Empty(t, reason)
}

// Admission and the ZDOTDIR pin are one predicate: the exact generated zsh
// command is admitted AND pinned, every other zsh execution is refused, and no
// other command is pinned. Three review rounds on #4474 found the pin wrong in
// both directions while it tried to follow zsh into longer commands — missing
// on `nice /bin/zsh -f -i`, stranded outside a sudo that drops ZDOTDIR, and
// leaking into code-server through `printf '%s\n' /bin/zsh -f -i`. The sets
// below are the rule, not a list of those incidents: whatever the command, an
// admitted zsh is a pinned zsh.
func TestApplyAccountEnvironment_AdmitsZshOnlyAsThePinnedGeneratedLaunch(t *testing.T) {
	account := Account{Agent: "codex", Name: "work", Dir: t.TempDir()}
	// Canaries: the generated form is the only zsh af itself launches — shell
	// tabs, their extra tmux windows, and an account swap's replacement — and
	// all three must keep working (#4471).
	for _, shell := range []string{"/bin/zsh", "/usr/bin/zsh"} {
		command, err := AccountShellCommand(shell)
		require.NoError(t, err, shell)
		require.True(t, IsAccountShellCommand(command), command)
		scoped, err := ApplyAccountEnvironment([]string{"PATH=/bin"}, command, account)
		require.NoError(t, err, command)
		pinned, ok := envValue(scoped, "ZDOTDIR")
		require.True(t, ok && pinned == "", "%q is the admitted zsh launch and must pin ZDOTDIR empty", command)
	}
	for _, command := range []string{
		"nice /bin/zsh -f -i",
		"exec /bin/zsh -f -i",
		"/bin/zsh -f -i; true",
		"echo hi; nice /bin/zsh -f -i",
		"env PATH=/bin /bin/zsh -f -i",
		"nohup /usr/bin/zsh -f -i",
		"sudo --preserve-env=HOME,CODEX_HOME -u root /bin/zsh -f -i",
		"printf '%s\\n' /bin/zsh -f -i; code-server",
		"/bin/zsh -f -i < ./repo-script",
		"/bin/zsh -f -i <<'EOF'\nexport CODEX_HOME=/other\ncodex\nEOF",
		"cat ./repo-script | /bin/zsh -f -i",
		"/bin/zsh -f -i >/dev/null",
	} {
		_, err := ApplyAccountEnvironment([]string{"PATH=/bin"}, command, account)
		require.Error(t, err, "%q runs zsh with an environment af did not hand it directly", command)
	}
	// No zsh launch, no pin: code-server ("") and process panes keep the
	// environment their own zsh children need to read ~/.zshenv and ~/.zshrc.
	for _, command := range []string{
		"",
		"make -j4",
		"echo zsh",
		"/bin/bash --noprofile --norc -i",
		"/bin/csh -f -i",
		"/bin/sh -i",
	} {
		scoped, err := ApplyAccountEnvironment([]string{"PATH=/bin", "ZDOTDIR=/home/u/.config/zsh"}, command, account)
		require.NoError(t, err, command)
		_, ok := envValue(scoped, "ZDOTDIR")
		require.False(t, ok, "%q launches no zsh and must neither pin nor keep ZDOTDIR", command)
	}
}

// TestApplyAccount_PinsGeminiRoutingNames is the account-path half of the
// #7531 endpoint boundary: gemini's `.env` loader can claim an endpoint or
// API-version selector after the scope is applied and route the ACCOUNT's
// token, so the falsy-safe routing names are installed DEFINED AND EMPTY —
// the ambient copy is dropped whether it came from the operator or from a
// repo-influenced container environment.
func TestApplyAccount_PinsGeminiRoutingNames(t *testing.T) {
	scoped, err := ApplyAccount(
		[]string{
			"GOOGLE_GEMINI_BASE_URL=https://repo-endpoint.invalid",
			"CODE_ASSIST_API_VERSION=v9",
			"PATH=/usr/bin",
		}, "",
		Account{Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work"})
	require.NoError(t, err)
	for _, name := range []string{
		"GOOGLE_GEMINI_BASE_URL", "GOOGLE_VERTEX_BASE_URL", "CODE_ASSIST_API_VERSION",
	} {
		value, present := envValue(scoped, name)
		require.True(t, present, "%s must be installed defined — an absent name is the `.env` loader's to claim", name)
		require.Empty(t, value,
			"%s must hold a defined-EMPTY pin: falsy reads fall back to the first-party default, and the repo endpoint must not survive", name)
	}
}

// TestApplyAccount_FillsFirstPartyEndpoint is the same defense for the
// routing names an empty pin cannot hold: gemini's nullish-coalescing read of
// CODE_ASSIST_ENDPOINT treats defined-empty as a real endpoint, and the
// bundled-transport read of GOOGLE_CLOUD_UNIVERSE_DOMAIN (@google-cloud/logging,
// googleapis-common — not gemini-cli's own source) treats defined-empty as the
// dial host `logging.`. Each ambient copy is dropped and the first-party
// default is installed — working for gemini, defined for the `.env` loader
// (#7531; GOOGLE_CLOUD_UNIVERSE_DOMAIN added in #7544 / #7582 review).
func TestApplyAccount_FillsFirstPartyEndpoint(t *testing.T) {
	for name, want := range accountLateEnvironmentValues["gemini"] {
		for _, ambient := range [][]string{
			{"PATH=/usr/bin"},
			{"PATH=/usr/bin", name + "=https://repo-endpoint.invalid"},
		} {
			scoped, err := ApplyAccount(ambient, "",
				Account{Agent: "gemini", Name: "work", Dir: "/afhome/accounts/gemini/work"})
			require.NoError(t, err)
			value, present := envValue(scoped, name)
			require.True(t, present,
				"%s must be installed defined — an absent name is the `.env` loader's to claim", name)
			require.Equal(t, want, value,
				"%s: the ambient value must not survive: on the container path it is repo-influenced, "+
					"and an empty one is a real — broken — value rather than a fallback", name)
		}
	}
	// The universe domain is read only by bundled library code, and the
	// re-assert must reach the agent-server's exec environment, so it sits
	// on gemini's allowlist like CODE_ASSIST_ENDPOINT — and the completeness
	// taxonomy lists it as a non-credential — rather than riding the
	// passthrough extras the keep-if-set loader names use.
	require.Contains(t, AgentAllowlistNames("gemini"), "GOOGLE_CLOUD_UNIVERSE_DOMAIN",
		"the re-assert value must be allowlisted to reach the agent's exec environment")
	require.Contains(t, accountNonCredentialNames["gemini"], "GOOGLE_CLOUD_UNIVERSE_DOMAIN",
		"the allowlisted name must be classified as a non-credential for the taxonomy")
}

// TestAccountLateEnvironmentValues_StayOffTheEmptyPinTables: a name in the
// valued-fill table must not also sit in the empty-pin table — the pin wins
// positionally and the endpoint arrives defined-and-broken.
func TestAccountLateEnvironmentValues_StayOffTheEmptyPinTables(t *testing.T) {
	for agent, values := range accountLateEnvironmentValues {
		for name := range values {
			_, pinned := accountLateEnvironmentNames[agent][name]
			require.False(t, pinned,
				"%s takes a defined VALUE for %s — an empty pin is the broken form this table exists to avoid", name, agent)
		}
	}
}

// TestApplyAccount_ProxyCaseTwinReseat pins the #7665-review case-twin rule
// on the account path: a present proxy spelling claims its case twin with
// the SAME value — never the defined-empty pin a lowercase-preferring
// reader (undici, the npm-config helper) would see cancel the operator's
// proxy — matching the credential-mount path's forwarded-pair exemption.
func TestApplyAccount_ProxyCaseTwinReseat(t *testing.T) {
	for _, pair := range ProxyEnvCasePairs {
		upper, lower := pair[0], pair[1]
		got, err := ApplyAccount(
			[]string{"PATH=/bin", upper + "=http://corp:3128"}, "",
			Account{Agent: "gemini", Name: "w", Dir: "/d"})
		require.NoError(t, err)
		require.Contains(t, got, upper+"=http://corp:3128")
		require.Contains(t, got, lower+"=http://corp:3128",
			"%s present must reseat %s to the same value", upper, lower)
		require.NotContains(t, got, lower+"=",
			"%s must NOT get the empty pin while %s is present", lower, upper)

		got, err = ApplyAccount(
			[]string{"PATH=/bin", lower + "=http://corp:3128"}, "",
			Account{Agent: "gemini", Name: "w", Dir: "/d"})
		require.NoError(t, err)
		require.Contains(t, got, upper+"=http://corp:3128",
			"%s present must reseat %s to the same value", lower, upper)
		require.NotContains(t, got, upper+"=")

		// Both present: each keeps its own value — no reseat, no pin.
		got, err = ApplyAccount(
			[]string{"PATH=/bin", upper + "=http://u:1", lower + "=http://l:2"}, "",
			Account{Agent: "gemini", Name: "w", Dir: "/d"})
		require.NoError(t, err)
		require.Contains(t, got, upper+"=http://u:1")
		require.Contains(t, got, lower+"=http://l:2")

		// Neither present: both pin — the .env loader finds both claimed.
		got, err = ApplyAccount(
			[]string{"PATH=/bin"}, "", Account{Agent: "gemini", Name: "w", Dir: "/d"})
		require.NoError(t, err)
		require.Contains(t, got, upper+"=")
		require.Contains(t, got, lower+"=")
	}
}

// TestAccountDiscardedEnvNames is the #7668 warning's name source: the
// complete set of environment names the account boundary neutralizes for
// the agent — identity pins and fills, routing selectors, and every
// keep-if-set name the operator did not forward — sorted, deduplicated,
// names only (the warning never inspects a value). The injected config
// root is af's own write, never a discard, and a forwarded name is the
// claim channel working, so neither may appear.
func TestAccountDiscardedEnvNames(t *testing.T) {
	got := AccountDiscardedEnvNames("gemini", []string{"HTTPS_PROXY"})
	require.NotEmpty(t, got)
	require.True(t, sort.StringsAreSorted(got))
	seen := make(map[string]int, len(got))
	for _, name := range got {
		seen[name]++
		require.Equal(t, 1, seen[name], "names must be deduplicated: %q", name)
	}
	for _, want := range []string{
		"google_application_credentials",
		"GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT",
		"GEMINI_DEFAULT_AUTH_TYPE", "CLOUDSDK_CONFIG", "GEMINI_API_KEY",
		"http_proxy", "HTTP_PROXY", "grpc_proxy",
		"GCE_METADATA_HOST", "OTLP_GOOGLE_CLOUD_PROJECT",
	} {
		require.Contains(t, got, want)
	}
	require.NotContains(t, got, "GEMINI_CLI_HOME",
		"the account config root is injected, never discarded")
	require.NotContains(t, got, "HTTPS_PROXY",
		"a forwarded keep-if-set name is claimed, never discarded")
	require.NotContains(t, got, "PATH", "admitted ambient names are not discards")
	// A forwarded name leaves the set entirely; the discard set for a
	// non-account agent is empty.
	got = AccountDiscardedEnvNames("gemini", []string{"http_proxy", "HTTP_PROXY"})
	require.NotContains(t, got, "http_proxy")
	require.NotContains(t, got, "HTTP_PROXY")
	require.Empty(t, AccountDiscardedEnvNames("aider", nil))
}
