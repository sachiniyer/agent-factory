package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

// commandGroups walks the whole tree and returns every command that has
// subcommands and no Run of its own: the commands cobra sends to help for any
// word that follows them (#8842). Walking rather than listing is the point —
// a group added later is checked without anyone adding it here.
func commandGroups(root *cobra.Command) []*cobra.Command {
	var groups []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if sub.HasSubCommands() && !sub.Runnable() {
				groups = append(groups, sub)
			}
			walk(sub)
		}
	}
	walk(root)
	return groups
}

// preserveTree snapshots the state these tests change on the shared rootCmd —
// every flag's value, the Silence* switches the error paths set, cobra's
// suggestion distance, the output writers and args — and puts it all back
// when the test ends, so no other test in the package inherits it.
func preserveTree(t *testing.T, root *cobra.Command) {
	t.Helper()
	type flagState struct {
		f       *pflag.Flag
		value   string
		slice   []string
		changed bool
	}
	type cmdState struct {
		c                           *cobra.Command
		silenceErrors, silenceUsage bool
		suggestionDistance          int
	}
	var flags []flagState
	var cmds []cmdState
	seen := map[*pflag.Flag]bool{}
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		cmds = append(cmds, cmdState{c, c.SilenceErrors, c.SilenceUsage, c.SuggestionsMinimumDistance})
		save := func(f *pflag.Flag) {
			if seen[f] {
				return
			}
			seen[f] = true
			st := flagState{f: f, value: f.Value.String(), changed: f.Changed}
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				st.slice = sv.GetSlice()
			}
			flags = append(flags, st)
		}
		c.Flags().VisitAll(save)
		c.PersistentFlags().VisitAll(save)
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
	t.Cleanup(func() {
		for _, st := range flags {
			if sv, ok := st.f.Value.(pflag.SliceValue); ok {
				_ = sv.Replace(st.slice)
			} else {
				_ = st.f.Value.Set(st.value)
			}
			st.f.Changed = st.changed
		}
		for _, st := range cmds {
			st.c.SilenceErrors, st.c.SilenceUsage = st.silenceErrors, st.silenceUsage
			st.c.SuggestionsMinimumDistance = st.suggestionDistance
		}
		root.SetOut(nil)
		root.SetErr(nil)
		root.SetArgs(nil)
	})
}

// execFresh runs Execute as a fresh process would: one process parses one
// command line, but these tests reuse one tree, whose flag values (a --json,
// a --help) would otherwise carry into the next run.
func execFresh(t *testing.T, root *cobra.Command, args ...string) error {
	t.Helper()
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		reset := func(f *pflag.Flag) {
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				require.NoError(t, sv.Replace(nil))
			} else {
				require.NoError(t, f.Value.Set(f.DefValue))
			}
			f.Changed = false
		}
		c.Flags().VisitAll(reset)
		c.PersistentFlags().VisitAll(reset)
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
	return Execute(root, args)
}

func hasFlag(cmd *cobra.Command, name string) bool {
	return cmd.LocalFlags().Lookup(name) != nil || cmd.InheritedFlags().Lookup(name) != nil
}

// Every command group in af's tree, hidden ones and cobra's own completion
// group included, refuses a word that names none of its subcommands: an
// "unknown command" error on stderr, nothing on stdout, and a non-nil error
// (exit 1). With --json, where the group takes it, the error is the
// {data,error} envelope instead. A bare group still prints its help and
// succeeds, and so does `af <group> help`, as before #8842.
func TestEveryCommandGroupRejectsAnUnknownSubcommand(t *testing.T) {
	root := NewRootCommand(Options{Version: "0.0.0-test"})
	preserveTree(t, root)
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	// Cobra's own help and completion commands join the tree inside Execute.
	require.NoError(t, execFresh(t, root, "--help"))

	groups := commandGroups(root)
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, g.CommandPath())
	}
	// A floor, so a walk that finds nothing cannot pass vacuously; and the
	// groups the issue names, so the walk is known to reach them.
	require.GreaterOrEqual(t, len(groups), 10, "groups found: %v", names)
	for _, want := range []string{"af mail", "af sessions", "af config", "af completion"} {
		require.Contains(t, names, want)
	}

	const word = "no-such-subcommand"
	for _, g := range groups {
		path := strings.Fields(g.CommandPath())[1:]
		t.Run(g.CommandPath(), func(t *testing.T) {
			want := fmt.Sprintf("unknown command %q for %q", word, g.CommandPath())

			out.Reset()
			errOut.Reset()
			err := execFresh(t, root, append(append([]string{}, path...), word)...)
			require.EqualError(t, err, want)
			require.Empty(t, out.String(), "nothing on stdout: no help that reads as success")
			require.Equal(t, "Error: "+want+"\nRun '"+g.CommandPath()+" --help' for usage.\n", errOut.String())

			if hasFlag(g, "json") {
				out.Reset()
				errOut.Reset()
				err := execFresh(t, root, append(append([]string{}, path...), word, "--json")...)
				require.EqualError(t, err, want)
				require.Empty(t, out.String())
				var env apiproto.Envelope
				require.NoError(t, json.Unmarshal(errOut.Bytes(), &env),
					"with --json, stderr is the envelope alone: %q", errOut.String())
				require.Nil(t, env.Data)
				require.NotNil(t, env.Error)
				require.Equal(t, want, env.Error.Message)
			}

			for _, helpArgs := range [][]string{path, append(append([]string{}, path...), "help")} {
				out.Reset()
				errOut.Reset()
				require.NoError(t, execFresh(t, root, helpArgs...), "%v is help, not an error", helpArgs)
				require.Contains(t, out.String(), "Available Commands:")
			}
		})
	}
}

// A mistyped subcommand gets cobra's own "Did you mean" lines, exactly as a
// mistyped root command does; flags around the stray word do not hide it;
// and the cases cobra already handles stay cobra's: --help after a stray word
// is still help, and an unknown flag is still a flag error.
func TestUnknownSubcommandEdges(t *testing.T) {
	root := NewRootCommand(Options{Version: "0.0.0-test"})
	preserveTree(t, root)
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	run := func(args ...string) error {
		out.Reset()
		errOut.Reset()
		return execFresh(t, root, args...)
	}

	require.EqualError(t, run("mail", "chek"),
		"unknown command \"chek\" for \"af mail\"\n\nDid you mean this?\n\tcheck\n")

	require.EqualError(t, run("sessions", "--json", "bogus"), `unknown command "bogus" for "af sessions"`,
		"a flag before the stray word does not hide it")

	require.NoError(t, run("mail", "handle", "--help"))
	require.Contains(t, out.String(), "Available Commands:", "--help still wins, as it does for a known command")

	err := run("mail", "--no-such-flag")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown flag: --no-such-flag", "a flag error stays cobra's")
}

// Every `af …` command doctor's advice quotes resolves in the real tree: no
// unknown root command, and no word under a group that names none of its
// subcommands (#8843 review: hosts.go advised `af daemon start`, which never
// existed). Words are read up to the first flag or placeholder.
func TestDoctorAdviceNamesRealCommands(t *testing.T) {
	root := NewRootCommand(Options{Version: "0.0.0-test"})
	quoted := regexp.MustCompile("`af( [^`]*)?`")
	word := regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	files, err := filepath.Glob(filepath.Join("..", "doctor", "*.go"))
	require.NoError(t, err)
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, q := range quoted.FindAllString(string(src), -1) {
			var words []string
			for _, f := range strings.Fields(strings.Trim(q, "`"))[1:] {
				if !word.MatchString(f) {
					break
				}
				words = append(words, f)
			}
			cmd, rest, err := root.Find(words)
			require.NoError(t, err, "%s quotes %s", file, q)
			require.False(t, !cmd.Runnable() && cmd.HasSubCommands() && len(rest) > 0,
				"%s quotes %s: %q is not a subcommand of %q", file, q, strings.Join(rest, " "), cmd.CommandPath())
			checked++
		}
	}
	require.Greater(t, checked, 100, "the scan must actually find doctor's advice")
}
