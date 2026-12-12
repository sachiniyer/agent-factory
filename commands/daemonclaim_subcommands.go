package commands

import (
	"sync"

	"github.com/sachiniyer/agent-factory/internal/afcli"
)

// The daemon-claim recognizer routes a known subcommand name through cobra's
// own Find, so it needs this build's real top-level commands (#8411). They are
// read from rootCmd itself — never a hand-kept list — the same way
// DefineRootFlags shares the root flags.
//
// The walk is lazy because commands join rootCmd from many files' init
// functions, and cobra adds its help and completion commands only inside
// Execute; the recognizer runs inside af's RunE, after both. It is serialized
// because rootCmd.Commands() sorts the slice in place on first use after a
// command is added, and the reap path may ask from several goroutines at once.
func init() {
	afcli.RegisterSubcommands(realSubcommands)
}

var realSubcommandsMu sync.Mutex

func realSubcommands() []afcli.Subcommand {
	realSubcommandsMu.Lock()
	defer realSubcommandsMu.Unlock()
	var subs []afcli.Subcommand
	for _, c := range rootCmd.Commands() {
		subs = append(subs, afcli.Subcommand{
			Name:    c.Name(),
			Aliases: append([]string(nil), c.Aliases...),
		})
	}
	return subs
}
