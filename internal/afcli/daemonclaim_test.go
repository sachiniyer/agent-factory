package afcli

import (
	"testing"
)

// withSubcommands installs source as the recognizer's view of the real tree
// for one test and restores whatever was registered before.
func withSubcommands(t *testing.T, source func() []Subcommand) {
	t.Helper()
	previous := RegisterSubcommands(source)
	t.Cleanup(func() { RegisterSubcommands(previous) })
}

// fixtureTree stands in for commands' registration: a few of af's real
// top-level verbs, one with an alias.
func fixtureTree() []Subcommand {
	return []Subcommand{
		{Name: "mail"},
		{Name: "sessions", Aliases: []string{"session"}},
		{Name: "daemon"},
		{Name: "help"},
	}
}

func TestDaemonClaimOfKnownSubcommands(t *testing.T) {
	withSubcommands(t, fixtureTree)

	for _, tc := range []struct {
		name string
		argv []string
		want DaemonClaim
	}{
		// #8411: a subcommand's own flags are its business — a pane running
		// one is a client, never a daemon, and must not block its own kill.
		{"a mail verb with its own flag", []string{"af", "mail", "send", "--to", "v"}, DaemonClaimNo},
		{"sessions watch with --timeout", []string{"af", "sessions", "watch", "t", "--timeout", "5m"}, DaemonClaimNo},
		{"an alias routes like its command", []string{"af", "session", "watch", "--timeout", "5m"}, DaemonClaimNo},
		{"a subcommand after a root flag and its value", []string{"af", "--daemon-url", "http://x", "mail", "--flag", "v"}, DaemonClaimNo},
		// --daemon is a local root flag: a subcommand never parses it.
		{"--daemon after a subcommand", []string{"af", "mail", "--daemon"}, DaemonClaimNo},
		{"--daemon before a subcommand", []string{"af", "--daemon", "mail"}, DaemonClaimNo},
		{"the real help command", []string{"af", "help", "--daemon"}, DaemonClaimNo},

		// Unchanged: the daemon itself.
		{"af --daemon", []string{"af", "--daemon"}, DaemonClaimYes},
		{"af --daemon -- x", []string{"af", "--daemon", "--", "x"}, DaemonClaimYes},
		{"a known name after -- is the root's tail", []string{"af", "--daemon", "--", "mail"}, DaemonClaimYes},

		// Unchanged: what this build cannot decide.
		{"an unknown command with a flag", []string{"af", "unknowncmd", "--x"}, DaemonClaimUndecidable},
		{"an unknown positional under --daemon", []string{"af", "x", "--daemon"}, DaemonClaimUndecidable},
		{"an unknown root flag", []string{"af", "--bogus", "--daemon"}, DaemonClaimUndecidable},
		{"an unknown root flag alone", []string{"af", "--bogus"}, DaemonClaimUndecidable},
		{"an unknown root flag swallows the next word", []string{"af", "--bogus", "mail", "--daemon"}, DaemonClaimUndecidable},
		{"pre-cobra marker", []string{"af", "__upgrade-recovery", "--daemon"}, DaemonClaimUndecidable},

		// Unchanged: decided refusals at root.
		{"an unknown positional without --daemon", []string{"af", "x"}, DaemonClaimNo},
		{"bare af", []string{"af"}, DaemonClaimNo},
		{"--daemon=false", []string{"af", "--daemon=false"}, DaemonClaimNo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DaemonClaimOf(tc.argv); got != tc.want {
				t.Fatalf("DaemonClaimOf(%q) = %v, want %v", tc.argv, got, tc.want)
			}
		})
	}
}

// The set of names is whatever the real tree registers, not a list in this
// package: with nothing registered a subcommand is unknown and the claim stays
// Undecidable, and a name only becomes decidable once the registered source
// yields it.
func TestDaemonClaimOfSubcommandsComeFromRegisteredTree(t *testing.T) {
	argv := []string{"af", "mail", "send", "--to", "v"}

	withSubcommands(t, nil)
	if got := DaemonClaimOf(argv); got != DaemonClaimUndecidable {
		t.Fatalf("with no tree registered, DaemonClaimOf(%q) = %v, want Undecidable", argv, got)
	}

	calls := 0
	RegisterSubcommands(func() []Subcommand {
		calls++
		return []Subcommand{{Name: "sessions"}}
	})
	if got := DaemonClaimOf(argv); got != DaemonClaimUndecidable {
		t.Fatalf("with a tree lacking mail, DaemonClaimOf(%q) = %v, want Undecidable", argv, got)
	}
	if calls == 0 {
		t.Fatal("DaemonClaimOf never consulted the registered tree")
	}

	RegisterSubcommands(func() []Subcommand { return []Subcommand{{Name: "mail"}} })
	if got := DaemonClaimOf(argv); got != DaemonClaimNo {
		t.Fatalf("with mail registered, DaemonClaimOf(%q) = %v, want No", argv, got)
	}
}
