package sessionenv

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// AccountLaunchProof carries the facts only af's launcher can know about a
// command: the exact agent executable it selected and the exact argument words
// it authored. Neither is inferred from command spelling at the credential
// boundary.
type AccountLaunchProof struct {
	TrustedExecutable string
	GeneratedArgs     []string
}

type accountCommandValidationError struct {
	message string
}

func (e *accountCommandValidationError) Error() string {
	return e.message
}

func accountCommandValidationErrorf(format string, args ...any) error {
	return &accountCommandValidationError{message: fmt.Sprintf(format, args...)}
}

// IsAccountCommandValidationError reports whether err came from the
// command-shape half of the account boundary. Provisioners use this to add
// runtime-specific context without changing the priority of earlier account
// refusals such as cloud authentication mode.
func IsAccountCommandValidationError(err error) bool {
	var target *accountCommandValidationError
	return errors.As(err, &target)
}

// GenerateAccountLaunchProof describes the change from base to final. A nil
// trustedBaseArgs means only words appended after base are af-authored. A
// non-nil slice also trusts an absolute base executable and the named trailing
// base words. Relative executable spellings are resolved again from the pane's
// workdir, so their arguments can be declared but their identity cannot. Any
// other base arguments stay undeclared.
//
// When the positional extension (GeneratedArgsBetween) cannot describe the
// rewrite — an insertion that lands words mid-command, the shape a codex resume
// splice produces when the base already carries af's own flag (#5433) — and
// trustedBaseArgs records the base's af-authored declaration, the proof merges
// that recorded declaration through GeneratedArgsByInsertion the same way the
// tmux-level rewrite path (rewriteProgramCmdByAf) keeps its pane declaration
// across the same splice. Without it the swap would treat af's own words
// (af's resume splice operands and the injected flag) as undeclared user
// arguments and the account boundary would refuse the swap.
//
// A base whose exec builtin carries the `--` separator declares nothing, for the
// same reason ValidateAccountCommand refuses it: dash runs no such command, so a
// proof about it would describe a pane that exits 127 (#3557). Producer and
// consumer share stripExecPrefix so neither can drift into accepting it alone.
func GenerateAccountLaunchProof(base, final string, trustedBaseArgs []string) (AccountLaunchProof, bool) {
	added, ok := GeneratedArgsBetween(base, final)
	if !ok {
		// GeneratedArgsBetween fails when the rewrite is an insertion rather
		// than a positional extension: a contiguous block of new words landed
		// amid the base's words instead of after them (a codex resume splice
		// ahead of af's own startup flag, #5433, or that startup flag ahead of
		// the user's own, #8382). Re-derive the declaration as a splice the way
		// rewriteProgramCmdByAf does at the tmux layer: GeneratedArgsByInsertion
		// verifies the base's post-executable words are the declared ones plus
		// arguments a user may give an account-scoped agent, and splices the
		// inserted block into the declaration at the point it landed. A base
		// holding any other undeclared word proves nothing, so the refusal stays:
		// this never vouches for user-authored words, and the allowed ones are
		// left out of the declaration for the boundary to judge itself.
		merged, mergeOK := GeneratedArgsByInsertion(base, final, trustedBaseArgs)
		if !mergeOK {
			return AccountLaunchProof{}, false
		}
		// The insertion branch is reached with a pane-recorded declaration
		// (trustedBaseArgs from the pane fallback) or with a user's own override,
		// so the executable provenance is the caller's, not the base's first word:
		// an untrusted absolute override records an empty TrustedExecutable
		// deliberately, and inferring the path here would launder a
		// repository-controlled executable into the account boundary's trust. The
		// caller seeds the recorded provenance; this function does not infer it
		// from the base string.
		return AccountLaunchProof{GeneratedArgs: merged}, true
	}
	proof := AccountLaunchProof{GeneratedArgs: added}
	if trustedBaseArgs == nil {
		return proof, true
	}

	words, ok := accountBaseWords(base)
	if !ok {
		return AccountLaunchProof{}, false
	}
	if len(words) < len(trustedBaseArgs)+1 {
		return AccountLaunchProof{}, false
	}
	if !slices.Equal(words[len(words)-len(trustedBaseArgs):], trustedBaseArgs) {
		// Not the base's tail. A codex pane launched with the user's own allowed
		// flags records af's words AHEAD of them (#8382), so the declaration still
		// describes the base when only such flags surround it. Words appended
		// after those flags would split af's block in two, which no declaration
		// can describe. The executable is not trusted here: only a pane reaches
		// this, and its caller carries the pane's own recording.
		if len(added) > 0 || !commandDeclares(base, trustedBaseArgs) {
			return AccountLaunchProof{}, false
		}
		return AccountLaunchProof{GeneratedArgs: slices.Clone(trustedBaseArgs)}, true
	}
	proof.GeneratedArgs = append(append([]string(nil), trustedBaseArgs...), added...)
	if filepath.IsAbs(words[0]) {
		proof.TrustedExecutable = words[0]
	}
	return proof, true
}

// commandDeclares reports whether command is an agent invocation whose arguments
// are the declared words in one block, with only allowed user arguments around
// it: the argument half of the account boundary, asked of a base command.
func commandDeclares(command string, declared []string) bool {
	executable, args, ok := accountCommandArguments(command)
	return ok && accountArgumentsProven(filepath.Base(executable), args, declared)
}

// accountCommandArguments splits a provable command into its agent executable
// and the words after it, seeing through the `exec` and `env` wrappers the
// account boundary models.
func accountCommandArguments(command string) (executable string, args []string, ok bool) {
	call, ok := singleSimpleCall(command)
	if !ok || !callIsLiteral(call) || len(call.Assigns) > 0 {
		return "", nil, false
	}
	idx, ok := commandExecutableIndex(call.Args)
	if !ok {
		return "", nil, false
	}
	words, ok := literalCommandArgs(call.Args)
	if !ok {
		return "", nil, false
	}
	return words[idx], words[idx+1:], true
}

// accountBaseWords parses base the way the account boundary proves a launch: a
// single literal simple call whose `exec` builtin prefix (and its never-portable
// `--` separator) is stripped, returning the resulting flat word list. Shared
// by the positional-extension and insertion branches of GenerateAccountLaunchProof
// so the executable-trust and trailing-arg decisions cannot drift apart. An
// empty result or ok=false means the base is not a provable simple call and
// nothing can be declared from it.
func accountBaseWords(base string) ([]string, bool) {
	call, ok := singleSimpleCall(base)
	if !ok || !callIsLiteral(call) || len(call.Assigns) > 0 {
		return nil, false
	}
	stripped, execSeparator := stripExecPrefix(call.Args)
	if execSeparator {
		return nil, false
	}
	words, ok := literalCommandArgs(stripped)
	if !ok || len(words) == 0 {
		return nil, false
	}
	return words, true
}

// ValidateAccountCommand applies the command-shape half of the account
// boundary before launch.
func ValidateAccountCommand(command string, account Account) error {
	proof := commandProof{
		agent:             account.Agent,
		trustedExecutable: account.TrustedExecutable,
		generated:         account.GeneratedArgs,
	}
	overrides, provable := commandOverridesName(command, proof)
	if overrides {
		return accountCommandValidationErrorf(
			"account %q cannot scope agent %q: its program sets an identity variable itself, which overrides the account directory",
			account.Name, account.Agent)
	}
	if provable {
		return nil
	}
	if CommandUsesExecSeparator(command) {
		return accountCommandValidationErrorf(
			"account %q cannot scope agent %q: its program begins with `exec --`, and af runs that program through "+
				"/bin/sh, where the separator is not portable; dash — /bin/sh on Debian and Ubuntu — gives its exec "+
				"builtin no options, so it takes `--` as the command name and the pane exits 127 with "+
				"`exec: --: not found`. Remove the `--`: af accepts the same program written `exec <agent> …`",
			account.Name, account.Agent)
	}
	if args, ok := undeclaredAccountArguments(command, proof); ok {
		return accountCommandValidationErrorf(
			"account %q cannot scope agent %q: its resolved program contains undeclared arguments %s; an argument can "+
				"move a session to another identity, so this program could not be proven safe. An account-scoped %s accepts "+
				"%s. Remove the rest from the agent's command (program_overrides) · %s",
			account.Name, account.Agent, quoteArguments(args), account.Agent,
			accountAllowedArgumentsClause(account.Agent), accountArgumentsDocsURL)
	}
	return accountCommandValidationErrorf(
		"account %q cannot scope agent %q: its program could not be proven to be a direct %s invocation free of "+
			"identity assignments, and an unverifiable program is not evidence that the account would be used%s",
		account.Name, account.Agent, account.Agent, programPathHint(command, account))
}

// programPathHint names the fix when the program's executable is written with a
// path. executableIsAgent accepts a bare name resolved through PATH — the
// operator's configuration — and an absolute path only when it is af's own
// detected executable, so `~/bin/claude` and `/home/me/bin/claude` are both
// refused. The default message gives no hint for that, and "use an absolute
// path" would be the wrong advice.
func programPathHint(command string, account Account) string {
	call, ok := singleSimpleCall(command)
	if !ok {
		return ""
	}
	args, _ := stripExecPrefix(call.Args)
	if len(args) == 0 {
		return ""
	}
	var executable strings.Builder
	for _, part := range args[0].Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			executable.WriteString(p.Value)
		case *syntax.SglQuoted:
			executable.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, nested := range p.Parts {
				if lit, ok := nested.(*syntax.Lit); ok {
					executable.WriteString(lit.Value)
				}
			}
		}
	}
	text := executable.String()
	if !strings.Contains(text, "/") && !strings.HasPrefix(text, "~") {
		return ""
	}
	if account.TrustedExecutable != "" && text == account.TrustedExecutable {
		return "" // the path is accepted; the refusal has another cause
	}
	return fmt.Sprintf("; the program is written with a path (%s), which an account-scoped agent does not accept — "+
		"use the bare command name `%s` and put its directory on PATH (a leading ~ is not expanded, and an absolute path is refused too)",
		text, account.Agent)
}

// ValidateAccountEnvironmentCommand protects a shell/process sibling's selected
// account environment without requiring the sibling command to be the agent.
// A direct identity assignment would run after the boundary and override it, so
// it is refused just as it is for the agent pane itself.
func ValidateAccountEnvironmentCommand(command string, account Account) error {
	if isAccountShellCommand(command) {
		return nil
	}
	configVar, supported := SupportsAccounts(account.Agent)
	if !supported {
		return nil
	}
	// The gate protects every name whose value can select an identity —
	// AccountIdentityNames covers the credential and config names plus the
	// agent's late-environment pins (a repository `.env` or an inherited
	// routing name could re-point the selected account through those, e.g.
	// gemini's CODE_ASSIST_ENDPOINT / GOOGLE_*_BASE_URL).
	overrideNames := accountScopedNames(account.Agent, configVar)
	for _, name := range AccountIdentityNames(account.Agent) {
		overrideNames[name] = struct{}{}
	}
	for _, selector := range AgentAuthSelectors(account.Agent) {
		overrideNames[selector] = struct{}{}
	}
	for name := range accountShellStartupNames {
		overrideNames[name] = struct{}{}
	}
	// The payload verdict runs before the mutation walk for the same
	// reason it does inside the gate: it refuses `-c`-carried failures in
	// linear time, before the walk can spend its shadowed-child budget on
	// argv the payload check already judges.
	switch decodedShellPayloadVerdict(command, overrideNames, accountEnvironmentMaxPayloadDepth) {
	case shellPayloadMutates:
		return accountCommandValidationErrorf(
			"account %q cannot scope sibling environment for agent %q: its command decodes a `-c` command "+
				"string that sets an identity or shell-startup variable itself, which can override the "+
				"account directory",
			account.Name, account.Agent)
	case shellPayloadFeeds:
		return accountCommandValidationErrorf(
			"account %q cannot scope sibling environment for agent %q: its command decodes a `-c` command "+
				"string that gives an interactive shell input other than the terminal (a pipe, input "+
				"redirection, here-document, or coprocess), and that shell would run the supplied text "+
				"as commands, which can override the account directory",
			account.Name, account.Agent)
	case shellPayloadUnproven:
		return accountCommandValidationErrorf(
			"account %q cannot scope sibling environment for agent %q: its command carries a `-c` command "+
				"string af cannot prove — nested past the decode bound, or one the gate cannot read; run "+
				"the payload's contents directly or without the option that hides them",
			account.Name, account.Agent)
	}
	if commandMutatesAccountEnvironment(command, overrideNames) {
		if option, ok := accountEnvironmentInvalidSetOptionName(command); ok {
			return accountCommandValidationErrorf(
				"account %q cannot scope sibling environment for agent %q: its command gives `set` the "+
					"option name %q, but %q is not a bash `set -o`/`set +o` option name; bash aborts its "+
					"option scan at an unrecognized name, so af cannot prove what the shell did with the "+
					"rest of the `set` line. Use a recognized bash option name such as pipefail or errexit",
				account.Name, account.Agent, option, option)
		}
		if accountEnvironmentArithmeticNonConstant(command, overrideNames) {
			return accountCommandValidationErrorf(
				"account %q cannot scope sibling environment for agent %q: its command contains shell arithmetic "+
					"whose operand is not a numeric constant — `(( x ))`, `let x`, `[[ x -eq 0 ]]`, `${arr[x]}`, "+
					"and similar forms all re-evaluate a stored variable's value as fresh arithmetic, so af cannot "+
					"prove what the expression evaluates to or whether it rewrites an identity or shell-startup "+
					"variable. Use a literal numeric operand or move the arithmetic out of the agent invocation string",
				account.Name, account.Agent)
		}
		return accountCommandValidationErrorf(
			"account %q cannot scope sibling environment for agent %q: its command sets an identity or shell-startup variable itself, which can override the account directory",
			account.Name, account.Agent)
	}
	if commandFeedsProvenShell(command, accountEnvironmentMaxPayloadDepth) {
		return accountCommandValidationErrorf(
			"account %q cannot scope sibling environment for agent %q: its command gives an interactive shell input "+
				"other than the terminal (a pipe, input redirection, here-document, or coprocess), and that shell would "+
				"run the supplied text as commands, which can override the account directory; start the shell without "+
				"redirecting its input",
			account.Name, account.Agent)
	}
	return nil
}

// undeclaredAccountArguments names the words a refusal should blame: those that
// are neither af's nor allowed for this agent. It runs only after
// commandOverridesName has refused the command through accountArgumentsProven,
// so it decides wording and never admission. It reports false when no argument
// is to blame (the executable is), leaving the caller its general refusal.
func undeclaredAccountArguments(command string, proof commandProof) ([]string, bool) {
	if CommandUsesExecSeparator(command) {
		// The refusal is about the separator, not about the arguments behind it.
		return nil, false
	}
	_, args, ok := accountCommandArguments(command)
	if !ok {
		return nil, false
	}
	// Deliberately weaker than the admission rule: af's declared block is removed
	// wherever it stands, so the user's words around it can be named.
	if args, ok = cutWords(args, proof.generated); !ok {
		return nil, false
	}
	refused := refusedAccountArguments(proof.agent, args)
	// A user argument af cannot account for also leaves af's own codex startup
	// flag undeclared, because the launch cannot be described around it. Blaming
	// that flag would send the reader looking for a word they never wrote. Alone,
	// it is the user's.
	if proof.agent == "codex" {
		if rest, found := cutWords(refused, codexStartupArguments); found && len(rest) > 0 {
			refused = rest
		}
	}
	return refused, len(refused) > 0
}

// codexStartupArguments are the words tmux.EnsureCodexUpdateCheckDisabled puts
// on every codex launch. Wording only: they are never accepted on sight.
var codexStartupArguments = []string{"-c", "check_for_update_on_startup=false"}

// cutWords returns words without the first contiguous run of cut, and whether it
// was there. An empty cut removes nothing and is always there.
func cutWords(words, cut []string) ([]string, bool) {
	for start := 0; start+len(cut) <= len(words); start++ {
		if end := start + len(cut); slices.Equal(words[start:end], cut) {
			return slices.Concat(words[:start], words[end:]), true
		}
	}
	return nil, false
}

func quoteArguments(args []string) string {
	quoted := make([]string, len(args))
	for idx, arg := range args {
		quoted[idx] = strconv.Quote(arg)
	}
	return strings.Join(quoted, " ")
}

// accountEnvironmentInvalidSetOptionName reports the unrecognized long option
// name that makes a bare `set -o`/`set +o` (or a cluster containing `o`) fail
// closed in setOptionTaint, when that bare `set` call is the source of the
// taint. It reuses the same option scan, so a refusal can name the offending
// option instead of the generic "sets an identity or shell-startup variable"
// message, which is false for this class — `set -o extendedglob; npm run dev`
// sets no variable at all. A `set` reached only through a wrapper
// (exec/command/env/...) takes the generic refusal unchanged.
func accountEnvironmentInvalidSetOptionName(command string) (string, bool) {
	for _, variant := range []syntax.LangVariant{syntax.LangPOSIX, syntax.LangBash} {
		file, err := syntax.NewParser(syntax.Variant(variant)).Parse(strings.NewReader(command), "")
		if err != nil {
			continue
		}
		var option string
		syntax.Walk(file, func(node syntax.Node) bool {
			call, ok := node.(*syntax.CallExpr)
			if !ok || len(call.Args) < 2 || !isBareName(call.Args[0], "set") {
				return true
			}
			if reason := setOptionTaint(call.Args[1:]); reason.kind == setTaintUnrecognized {
				option = reason.option
				return false
			}
			return true
		})
		if option != "" {
			return option, true
		}
	}
	return "", false
}

// accountEnvironmentArithmeticNonConstant reports whether a sibling refusal
// fired SOLELY because of the inverted arithmetic guard in
// commandMutatesAccountEnvironment — that is, whether the command contains an
// arithmetic context whose operand is not provably a numeric constant (a
// variable reference, parameter expansion, or command substitution inside
// `(( ))`, `$(( ))`, `let`, a numeric `[[ ]]` operator, an `${arr[i]}`
// subscript or `${x:offset:length}` slice, an `arr[i]=v` indexed assignment, or
// a C-style for loop), AND no node-level identity or shell-startup mutation is
// independently reachable by the walk in EITHER parse variant. It reuses the
// same arithmetic scan and the same node walk, so the cause detected here
// matches the cause that fired the refusal.
//
// C is checked across BOTH variants rather than only in the variant where the
// arithmetic guard fires: bash may parse a form whose inverted-guard arm runs
// while POSIX parses the same form so the letMutates/Assignment arms re-derive
// the identity mutation, e.g. `let 'CODEX_HOME[0]=42'; codex` (the bash
// LetClause's arithmetic arm fires; the POSIX bare-`let` CallExpr is caught by
// letMutatesAccountEnvironment). The refusal-message decision needs "did the
// walk find an identity mutation at all", so both variants are inspected.
//
// Used to render a refusal that names the real cause instead of the generic
// "sets an identity or shell-startup variable itself" message, which is false
// for this class: `(( x = 1 )); codex`, `let 'total += 1'`, and
// `x=42; [[ x -eq 0 ]]; codex` set no variable at all. When the walk does
// independently catch an identity or shell-startup mutation (`let
// CODEX_HOME=42; codex`, `let 'CODEX_HOME[0]=42'; codex`, …) the generic
// message is accurate, so this helper returns false and the caller keeps the
// generic refusal.
func accountEnvironmentArithmeticNonConstant(command string, names map[string]struct{}) bool {
	bFires, cFires := false, false
	for _, variant := range []syntax.LangVariant{syntax.LangPOSIX, syntax.LangBash} {
		file, err := syntax.NewParser(syntax.Variant(variant)).Parse(strings.NewReader(command), "")
		if err != nil {
			continue
		}
		if fileHasArithmeticContextWithVariableOperand(file) {
			bFires = true
		}
		if fileMutatesAccountIdentities(file, names) {
			cFires = true
		}
		if bFires && cFires {
			break
		}
	}
	return bFires && !cFires
}

// fileMutatesAccountIdentities reports whether the node walk in
// commandMutatesAccountEnvironment — the walk that runs AFTER the inverted
// arithmetic guard — independently catches an identity or shell-startup
// mutation in this parsed file. It is the same walk; factored here so the
// refusal-message decision can ask "was the inverted guard the SOLE reason?"
// without touching commandMutatesAccountEnvironment's signature.
func fileMutatesAccountIdentities(file syntax.Node, names map[string]struct{}) bool {
	mutates := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if nodeMutatesAccountEnvironment(node, names, nil) {
			mutates = true
			return false
		}
		return true
	})
	return mutates
}
