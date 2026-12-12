package commands

import (
	"testing"

	"github.com/sachiniyer/agent-factory/internal/afcli"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/stretchr/testify/require"
)

// #8411: the recognizer's subcommand set is af's REAL tree. Every top-level
// command rootCmd carries — and every alias — must decide a pane running it
// with a flag the recognizer has never seen as a client (No), never
// Undecidable, which on the reap path is protected and blocks the pane's own
// session kill. A command added to rootCmd is covered with no edit here.
func TestDaemonClaimKnowsEveryRealSubcommand(t *testing.T) {
	names := 0
	for _, c := range rootCmd.Commands() {
		for _, name := range append([]string{c.Name()}, c.Aliases...) {
			names++
			argv := []string{"af", name, "--a-flag-only-the-subcommand-knows", "v"}
			require.Equal(t, afcli.DaemonClaimNo, proctree.ArgvDaemonClaim(argv),
				"a pane running %q must be a decided client", argv)
			argv = []string{"af", name, "--daemon"}
			require.Equal(t, afcli.DaemonClaimNo, proctree.ArgvDaemonClaim(argv),
				"--daemon is a local root flag; %q never runs the daemon", argv)
		}
	}
	require.NotZero(t, names, "rootCmd carries no subcommands — the walk is broken")

	// And the registered source is exactly the real tree, name for name.
	var want []string
	for _, c := range rootCmd.Commands() {
		want = append(want, c.Name())
	}
	var got []string
	for _, s := range realSubcommands() {
		got = append(got, s.Name)
	}
	require.Equal(t, want, got)

	// A name the tree does not carry stays undecidable — a newer build may
	// route it.
	require.Equal(t, afcli.DaemonClaimUndecidable,
		proctree.ArgvDaemonClaim([]string{"af", "not-an-af-command", "--x"}))
}
