package afcli

import (
	"io"

	"github.com/spf13/cobra"
)

// DaemonClaim is af's own verdict on an argv tail: does this argv run the
// daemon? The daemon-claim recognizer asks it of a LIVE process's argv —
// where the process still exists, something IS running — so "cobra decides
// not" and "this build cannot decide" are different answers (#7496 R1).
type DaemonClaim int

const (
	// DaemonClaimNo: cobra's decision is decided and is NOT the daemon — a
	// parse the CLI completes that does not reach the root RunE with
	// --daemon (help or version printed, daemon=false, a decided exit).
	// Whatever a live process under this argv is, af itself never made it a
	// daemon this way, so the claim is refused.
	DaemonClaimNo DaemonClaim = iota
	// DaemonClaimYes: cobra reaches the root RunE with --daemon — the argv
	// af itself runs a daemon under.
	DaemonClaimYes
	// DaemonClaimUndecidable: this build cannot decide. An unknown flag or
	// a tail it cannot resolve — a positional before "--" may name a
	// subcommand the recognizer's root does not carry, rerouting the parse
	// under a different flag set, and a flag a NEWER af build adds is
	// unknowable to this one. The claim is neither granted nor refused: on
	// the reap path it is protected and blocking (never Not, #7496 R1); on
	// the stop and kill paths it is not-ours.
	DaemonClaimUndecidable
)

// DaemonClaimOf is the daemon-claim recognizer: it runs args' tail through
// af's REAL root-flag definitions on a throwaway cobra command whose RunE
// only records that cobra reached it, so the verdict is cobra's own decision
// — Find, the flag parse, the help/version early-outs, and Args validation —
// not a hand-mirrored subset (#7496 R1: the previous mirrors missed explicit
// bool shorthand values, last-value-wins on a repeated --help, and then the
// post-"--" tail pflag leaves to Args, which root's nil Args validator —
// ArbitraryArgs — accepts, running the daemon on `af --daemon -- x`).
//
// The throwaway carries one stub per top-level command of this build's REAL
// tree (RegisterSubcommands; commands registers it from its root), so
// cobra's own Find routes a known subcommand name — wherever it sits among
// the root flags — exactly as the installed binary does (#8411). A route to
// any subcommand is a decided No: --daemon is a LOCAL root flag
// (DefineRootFlags registers it on the local set, and commands/root.go
// passes rootCmd.Flags() as that set), so no subcommand ever parses it, and
// only the root RunE reads it. `af mail send --to x`, `af sessions watch t
// --timeout 5m` and `af mail --daemon` are all clients. Before #8411 the
// throwaway had no tree, so a subcommand's own flags were "unknown" and
// those panes read Undecidable — protected and blocking on the reap path,
// so they blocked their own session's kill.
//
// A positional before "--" that names NO command of this build still cannot
// be resolved: a newer af may route it to a subcommand this one lacks, or
// it is stray text ArbitraryArgs ignores while the daemon runs. Either way
// this build cannot tell, and the answer is Undecidable rather than a guess
// — a pflag-only parse would have called `af --daemon -- x` "not a daemon"
// on NArg() > 0 and unprotected a REAL daemon.
func DaemonClaimOf(args []string) DaemonClaim {
	if len(args) < 1 {
		return DaemonClaimNo
	}
	var program, upgradeTxn, daemonURL, token string
	var daemon, help, version bool
	ran := false
	root := &cobra.Command{
		Use: "af",
		// Non-empty so cobra exercises its real --version early-out — the
		// same path the real root takes with its ldflags-stamped Version.
		Version: "claim-recognizer",
		RunE: func(*cobra.Command, []string) error {
			ran = true
			return nil
		},
		// The throwaway's root accepts any positional, as it did when it
		// had no subcommands (cobra's legacyArgs only rejects a root
		// positional once a tree exists). An unknown positional keeps
		// reaching the RunE, and the pre-"--" check below keeps it
		// Undecidable under --daemon and No without it — unchanged.
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	// Only the real tree's commands route: no throwaway-only completion
	// command, and help is the real one when the real tree has it.
	root.CompletionOptions.DisableDefaultCmd = true
	for _, sub := range registeredSubcommands() {
		if sub.Name == "" {
			continue
		}
		stub := &cobra.Command{
			Use:     sub.Name,
			Aliases: sub.Aliases,
			// The stub only marks the route; its flags are the real
			// command's business, and none of them is the root's --daemon.
			DisableFlagParsing: true,
			Run:                func(*cobra.Command, []string) {},
		}
		if sub.Name == "help" {
			root.SetHelpCommand(stub)
			continue
		}
		root.AddCommand(stub)
	}
	DefineRootFlags(root.Flags(), root.PersistentFlags(), RootFlagBinds{
		Program:            &program,
		Daemon:             &daemon,
		UpgradeTransaction: &upgradeTxn,
		DaemonURL:          &daemonURL,
		Token:              &token,
		Help:               &help,
		Version:            &version,
	})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(args[1:])
	executed, err := root.ExecuteC()
	fs := root.Flags()
	switch {
	case executed != root:
		// cobra's Find routed to a command of the real tree: a client, never
		// the root RunE, so never --daemon (a local root flag; see above).
		return DaemonClaimNo
	case ran && daemon && !help && !version:
		// A positional BEFORE "--" is the one thing the throwaway cannot
		// resolve: cobra's Find would have rerouted to a same-named
		// subcommand and never reached the root RunE, while a positional
		// after "--" can never be a command (stripFlags stops there) and
		// is decided daemon.
		preDash := fs.ArgsLenAtDash()
		if preDash < 0 {
			preDash = fs.NArg()
		}
		if preDash > 0 {
			return DaemonClaimUndecidable
		}
		return DaemonClaimYes
	case ran || err == nil:
		// The root ran with daemon false, or cobra completed without the
		// root RunE at all (help, version): decided, and not a daemon.
		return DaemonClaimNo
	default:
		// The parse itself failed — an unknown flag or a malformed value.
		// A live process this build cannot classify may still be a daemon
		// built by an af whose flag set differs, so this is never Not.
		return DaemonClaimUndecidable
	}
}
