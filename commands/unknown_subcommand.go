package commands

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Execute runs af's command tree on args. It is Execute on root, plus the one
// check cobra does not make: a word after a command group that names none of
// its subcommands is an error, for every group in the tree (#8842).
//
// Cobra checks that only for the root (legacyArgs: `af bogus` fails). A group
// without a Run — `af mail`, `af sessions`, `af config` — goes to its help and
// exits 0 whatever follows it: execute() returns flag.ErrHelp for any command
// that is not Runnable before Args is ever consulted, so neither an Args
// validator nor a pre-run hook on the group can see the stray word. So
// `af mail handle <id>` printed the help of `af mail` and exited 0, and agents
// sending its output to /dev/null had no sign that nothing happened.
//
// The check runs here, once, before cobra executes, so a group added later is
// covered without opting in. A bare group (`af mail`) and `af mail --help`
// still print their help and exit 0. Giving every group a RunE instead would
// make cobra treat each group as a command of its own: its help and the
// generated CLI reference would gain an "af mail [flags]" usage line, and the
// root's pre-run hook would start running for a bare group.
func Execute(root *cobra.Command, args []string) error {
	root.SetArgs(args)
	// Cobra adds its own `help` and `completion` commands inside Execute; add
	// them first (both calls are idempotent) so `af completion bogus` is
	// checked like any other group.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd(args...)
	if cmd, err := unknownSubcommand(root, args); err != nil {
		if jsonModeOf(cmd, args) {
			return jsonWrapError(cmd, true, err)
		}
		cmd.PrintErrln(cmd.ErrPrefix(), err.Error())
		cmd.PrintErrf("Run '%v --help' for usage.\n", cmd.CommandPath())
		return err
	}
	return root.Execute()
}

// unknownSubcommand returns the group args resolve to and an error naming
// the first positional word after it, when that group has no Run of its own.
// Anything cobra already handles — an unknown root command, an unknown or
// malformed flag, --help, a runnable command (which validates its own args) —
// returns nil and is left to cobra, so its messages are unchanged.
func unknownSubcommand(root *cobra.Command, args []string) (*cobra.Command, error) {
	cmd, rest, err := root.Find(args)
	if err != nil || cmd == nil || cmd.Runnable() || !cmd.HasSubCommands() {
		return nil, nil
	}
	words, ok := positionalArgs(cmd, rest)
	if !ok || len(words) == 0 {
		return nil, nil
	}
	return cmd, fmt.Errorf("unknown command %q for %q%s", words[0], cmd.CommandPath(), suggestionsFor(cmd, words[0]))
}

// suggestionsFor is cobra's own findSuggestions (unexported), so a mistyped
// word under a group reads exactly as one under the root does.
func suggestionsFor(cmd *cobra.Command, word string) string {
	if cmd.DisableSuggestions {
		return ""
	}
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2
	}
	var sb strings.Builder
	if suggestions := cmd.SuggestionsFor(word); len(suggestions) > 0 {
		sb.WriteString("\n\nDid you mean this?\n")
		for _, s := range suggestions {
			fmt.Fprintf(&sb, "\t%v\n", s)
		}
	}
	return sb.String()
}

// positionalArgs splits rest into its positional words with pflag's own
// parser, on a copy of cmd's flags (its own and the persistent ones it
// inherits) whose values are throwaway sinks: parsing the real flag set here
// would set it once now and again in cobra's execute, and a slice flag would
// collect every value twice. ok is false when the parse fails (an unknown
// flag) or asks for help, so cobra reports or honours it as before: --help
// beside a stray word is help, as it is beside a known one. Help is checked
// both ways because cobra registers the flag on a command only when that
// command first executes — in a fresh process it is an unknown flag here.
func positionalArgs(cmd *cobra.Command, rest []string) (words []string, ok bool) {
	fs := flagSinks(cmd)
	if err := fs.Parse(rest); err != nil {
		return nil, false
	}
	if f := fs.Lookup("help"); f != nil && f.Value.String() == "true" {
		return nil, false
	}
	return fs.Args(), true
}

// jsonModeOf reports whether args asked cmd for --json, read from the same
// throwaway parse (the real flag is not parsed until cobra executes).
func jsonModeOf(cmd *cobra.Command, args []string) bool {
	_, rest, err := cmd.Root().Find(args)
	if err != nil {
		return false
	}
	fs := flagSinks(cmd)
	if fs.Parse(rest) != nil {
		return false
	}
	f := fs.Lookup("json")
	return f != nil && f.Value.String() == "true"
}

func flagSinks(cmd *cobra.Command) *pflag.FlagSet {
	fs := pflag.NewFlagSet(cmd.CommandPath(), pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	add := func(f *pflag.Flag) {
		if fs.Lookup(f.Name) != nil {
			return
		}
		copied := *f
		copied.Value = &flagSink{typ: f.Value.Type()}
		fs.AddFlag(&copied)
	}
	cmd.LocalFlags().VisitAll(add)
	cmd.InheritedFlags().VisitAll(add)
	return fs
}

// flagSink is a pflag.Value that only records what it was set to. Copying
// the flag keeps NoOptDefVal, which is what tells pflag a boolean flag takes
// no value; the type name is kept for the same reason.
type flagSink struct {
	typ, val string
}

func (s *flagSink) String() string     { return s.val }
func (s *flagSink) Set(v string) error { s.val = v; return nil }
func (s *flagSink) Type() string       { return s.typ }
