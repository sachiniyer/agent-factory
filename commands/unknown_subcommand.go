package commands

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// Execute runs af's command tree on args, and turns a word after a command
// group that names none of its subcommands into an error, for every group in
// the tree (#8842).
//
// Cobra checks that only for the root (legacyArgs: `af bogus` fails). A group
// without a Run — `af mail`, `af sessions`, `af config` — goes to its help and
// exits 0 whatever follows it: execute() returns flag.ErrHelp for any command
// that is not Runnable before Args is ever consulted, so neither an Args
// validator nor a pre-run hook on the group can see the stray word. So
// `af mail handle <id>` printed the help of `af mail` and exited 0, and agents
// sending its output to /dev/null had no sign that nothing happened.
//
// By the time execute() returns flag.ErrHelp it has parsed the group's real
// flags, so the stray word is in its Flags().Args(). The root's help func
// (wrapped in init below) prints nothing in exactly that case, and the error
// is reported here once ExecuteC returns. A bare group (`af mail`) and
// `af mail --help` still print their help and exit 0; an unknown flag stays
// cobra's flag error. Giving every group a RunE instead would make cobra treat
// each group as a command of its own: its help and the generated CLI reference
// would gain an "af mail [flags]" usage line, and the root's pre-run hook
// would start running for a bare group.
func Execute(root *cobra.Command, args []string) error {
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	if err != nil || !isUnknownSubcommand(cmd) {
		return err
	}
	word := cmd.Flags().Arg(0)
	err = fmt.Errorf("unknown command %q for %q%s", word, cmd.CommandPath(), suggestionsFor(cmd, word))
	if jsonModeRequested(cmd) {
		return jsonWrapError(cmd, true, err)
	}
	cmd.PrintErrln(cmd.ErrPrefix(), err.Error())
	cmd.PrintErrf("Run '%v --help' for usage.\n", cmd.CommandPath())
	return err
}

// isUnknownSubcommand reports whether cobra sent cmd to its help only
// because it is a group without a Run and a positional word followed it,
// rather than because help was asked for: by --help, or by `help` as the first
// word (`af mail help`), which printed the group's help before #8842 and
// still does. A group with a real `help` subcommand never gets here, since
// cobra resolves that subcommand instead.
func isUnknownSubcommand(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Runnable() || !cmd.HasSubCommands() || cmd.Flags().NArg() == 0 || cmd.Flags().Arg(0) == "help" {
		return false
	}
	help, _ := cmd.Flags().GetBool("help")
	return !help
}

// The help func is inherited, and no command in af's tree sets its own, so
// wrapping the root's reaches every group.
func init() {
	help := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if isUnknownSubcommand(cmd) {
			return // Execute reports the error instead.
		}
		help(cmd, args)
	})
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
