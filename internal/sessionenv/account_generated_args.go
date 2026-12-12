package sessionenv

import (
	"path/filepath"
	"slices"

	"mvdan.cc/sh/v3/syntax"

	"github.com/sachiniyer/agent-factory/internal/envcommand"
)

// GeneratedArgsBetween reports the argument words a launcher appended to base to
// reach final, for Account.GeneratedArgs (#3083).
//
// It lives beside the guard that consumes the answer, and that is the point
// rather than convenience. Producer and consumer MUST tokenize identically: if
// the launcher split its own rewrite one way and the guard split the executed
// command another, the declaration would describe something other than what is
// checked, and the disagreement would surface as an unexplained 127 in a pane. So
// both go through singleSimpleCall and literalShellWord, and neither owns a
// second copy of the rules.
//
// This is a statement af makes about its OWN work — "I turned base into final,
// and here is precisely what I added" — computed where both strings are in hand.
// The launcher cannot be asked to remember a list; the two strings are what it
// actually has, and the difference between them is derivable without inspecting
// what the added words MEAN. Nothing here looks at flag names.
//
// It fails closed, and every refusal is a launch that stays refused rather than a
// launch that proceeds unverified:
//
//   - either string not a single simple command, or not fully literal
//   - final not a positional extension of base (a rewrite that changed an
//     existing word rather than appending, which is not what this can describe)
//   - base carrying assignments, or the two disagreeing on the executable
//
// A base equal to final yields no words and true: that is the ordinary
// non-claude launch, where af appends nothing.
func GeneratedArgsBetween(base, final string) ([]string, bool) {
	baseCall, ok := singleSimpleCall(base)
	if !ok || !callIsLiteral(baseCall) || len(baseCall.Assigns) > 0 {
		return nil, false
	}
	finalCall, ok := singleSimpleCall(final)
	if !ok || !callIsLiteral(finalCall) || len(finalCall.Assigns) > 0 {
		return nil, false
	}
	baseWords, ok := literalCommandArgs(baseCall.Args)
	if !ok || len(baseWords) == 0 {
		return nil, false
	}
	finalWords, ok := literalCommandArgs(finalCall.Args)
	if !ok || len(finalWords) < len(baseWords) {
		return nil, false
	}
	// EVERY leading word must be unchanged, not merely the executable. A rewrite
	// that edited one of the user's own arguments while appending is not "af added
	// these", and describing it that way would hand the guard a claim that does not
	// match the command.
	for idx, want := range baseWords {
		if finalWords[idx] != want {
			return nil, false
		}
	}
	added := finalWords[len(baseWords):]
	if len(added) == 0 {
		return nil, true
	}
	// A fresh slice: the caller stores this on an Account that outlives the parse,
	// and handing back a view into finalWords invites an aliasing surprise.
	out := make([]string, len(added))
	copy(out, added)
	return out, true
}

// GeneratedArgsByInsertion is GeneratedArgsBetween's sibling for rewrites that
// are not positional extensions: an af rewrite that lands words mid-command —
// the shape an earlier codex resume splice produced (`codex -c k=v` becoming
// `codex resume --last -c k=v`), and the shape any future mid-command edit
// takes — cannot be described as "appended to the end" (#5238 review). Without
// it the rewrite would be "undescribable" — the declaration cleared, the
// account-scoped resume refused, the pane dead.
//
// The claim it certifies is narrower than a generic diff, on purpose. It answers
// yes only when EVERY word of base after the executable is already declared or
// is one of the closed set of arguments a user may give an account-scoped agent
// (accountAllowedArguments, #8382) — so the inserted block lands among words af
// authored, or beside complete user flags — and the rewrite is a pure insertion:
// a contiguous block of new words with every base word kept, in order.
//
// The merged declaration enumerates af's words ONLY. The user's allowed flags
// are never added to it, so they stay recognisable to the account boundary as
// the user's: `codex --sandbox read-only` becoming `codex -c k=v --sandbox
// read-only` declares `-c k=v` and nothing more.
//
// "The executable" is the real agent's word, located the way the account
// boundary locates it: after a stripped `exec` builtin, or at the command
// operand of a modelled `env` wrapper — the shapes callOverridesName proves
// (#5238 review). A wrapper prefix is the operator's word and only has to be
// IDENTICAL in base and final; `exec codex -c k=v` splicing its `resume
// --last` mid-command certifies the same insertion `codex` alone does.
// Anything the model cannot place — `exec --`, an `env` with no command — is
// a refusal, not a guess.
//
// Same fail-closed contract as GeneratedArgsBetween: a rewrite that replaces,
// drops, or reorders a word, or a base carrying words af never declared, gets a
// refusal — never a guess about which words were af's.
func GeneratedArgsByInsertion(base, final string, declared []string) ([]string, bool) {
	baseCall, ok := singleSimpleCall(base)
	if !ok || !callIsLiteral(baseCall) || len(baseCall.Assigns) > 0 {
		return nil, false
	}
	finalCall, ok := singleSimpleCall(final)
	if !ok || !callIsLiteral(finalCall) || len(finalCall.Assigns) > 0 {
		return nil, false
	}
	execIdx, ok := commandExecutableIndex(baseCall.Args)
	if !ok {
		return nil, false
	}
	baseWords, ok := literalCommandArgs(baseCall.Args)
	if !ok || len(baseWords) == 0 {
		return nil, false
	}
	finalWords, ok := literalCommandArgs(finalCall.Args)
	if !ok || len(finalWords) <= len(baseWords) {
		return nil, false
	}
	// Everything up through the executable is not negotiable.
	for i := 0; i <= execIdx; i++ {
		if finalWords[i] != baseWords[i] {
			return nil, false
		}
	}
	// Every post-executable word of base must be a declared one or part of an
	// allowed user argument — an insertion among any other USER words is
	// unprovable the same way the extension path already treats them. The user's
	// words must survive verbatim at both ends of final, which leaves af's own
	// block between them.
	agent := filepath.Base(baseWords[execIdx])
	baseArgs, finalArgs := baseWords[execIdx+1:], finalWords[execIdx+1:]
	for _, start := range declaredBlockStarts(agent, baseArgs, declared) {
		before, after := baseArgs[:start], baseArgs[start+len(declared):]
		if len(before)+len(after) > len(finalArgs) ||
			!slices.Equal(finalArgs[:len(before)], before) ||
			!slices.Equal(finalArgs[len(finalArgs)-len(after):], after) {
			continue
		}
		if merged, ok := spliceDeclaredArgs(declared, finalArgs[len(before):len(finalArgs)-len(after)]); ok {
			return merged, true
		}
	}
	return nil, false
}

// spliceDeclaredArgs reports block — af's words in the rewritten command — when
// it is declared plus one contiguous, non-empty insertion. The insertion point
// is the first divergence; every declared word after it must survive verbatim
// as block's tail (insertion only — a rewrite that also replaces or drops words
// is not describable this way).
func spliceDeclaredArgs(declared, block []string) ([]string, bool) {
	if len(block) <= len(declared) {
		return nil, false
	}
	p := 0
	for p < len(declared) && declared[p] == block[p] {
		p++
	}
	tail := declared[p:]
	if !slices.Equal(block[len(block)-len(tail):], tail) {
		return nil, false
	}
	return slices.Clone(block), true
}

// commandExecutableIndex returns the index of the command's executable word —
// the position af and the shell agree the real program starts — for the
// wrapper shapes the account boundary models. A leading `exec` builtin is
// stripped (its `--` separator refuses: dash cannot run it, #3557) and an
// `env` invocation contributes its command operand, located through the same
// envcommand.Parse the boundary uses rather than a second grammar. A bare
// command's executable is its first word.
func commandExecutableIndex(words []*syntax.Word) (int, bool) {
	rest, execSeparator := stripExecPrefix(words)
	if execSeparator || len(rest) == 0 {
		return -1, false
	}
	offset := len(words) - len(rest)
	if isBareName(rest[0], "env") {
		literals, ok := literalCommandArgs(rest[1:])
		if !ok {
			return -1, false
		}
		invocation, err := envcommand.Parse(literals, envcommand.Policy{AllowAssignments: true})
		if err != nil || invocation.CommandIndex < 0 {
			return -1, false
		}
		return offset + 1 + invocation.CommandIndex, true
	}
	return offset, true
}

// CommandExecutableIndex answers "which word is the executable" for callers
// outside this package, through the same parse the account boundary proves
// launches with — a single simple literal call — and the same modeled
// wrapper grammar as commandExecutableIndex above: shell-parsed leading
// assignments, one bare `exec` (its `--` separator refuses), an `env`
// invocation whose operands envcommand.Parse walks. The result is an index
// into the command's flat word sequence — Assigns then Args, in source
// order — which is also the sequence a whitespace tokenizer produces for a
// literal call, so a caller can index its own token list with it.
//
// -1 means the executable is not provably placed and the caller must leave
// the command alone. That covers every shape the boundary refuses or does
// not model — a compound command, a non-literal word, a redirect — and the
// spellings that merely LOOK like the wrappers: `./env codex` and
// `/tmp/exec codex` run a path-qualified file, not GNU env or the exec
// builtin, so their first word IS the executable and a later `codex` is its
// argument (#5238 review).
func CommandExecutableIndex(command string) int {
	call, ok := singleSimpleCall(command)
	if !ok || !callIsLiteral(call) {
		return -1
	}
	idx, ok := commandExecutableIndex(call.Args)
	if !ok {
		return -1
	}
	return len(call.Assigns) + idx
}
