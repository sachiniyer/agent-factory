package afcli

import "sync/atomic"

// Subcommand is one top-level command of af's real cobra tree, as the
// daemon-claim recognizer needs it: the name cobra's Find routes on, and
// the aliases it routes on too.
type Subcommand struct {
	Name    string
	Aliases []string
}

// subcommandSource yields the real tree's top-level commands. afcli cannot
// import commands (commands imports afcli for DefineRootFlags — a cycle),
// so commands registers the source, the same inversion as DefineRootFlags:
// the definitions live with the real tree, and the recognizer reads them
// rather than a hand-written list that would drift (#8411).
var subcommandSource atomic.Pointer[func() []Subcommand]

// RegisterSubcommands installs the source of af's real top-level commands
// for DaemonClaimOf. commands calls it once from init with a function that
// walks its root command; a later call replaces the source (tests use that,
// and restore the previous one). nil clears it, and a build that never
// registers one — a test binary that does not link commands — decides as
// if the tree had no subcommands, the conservative pre-#8411 behavior.
func RegisterSubcommands(source func() []Subcommand) (previous func() []Subcommand) {
	var next *func() []Subcommand
	if source != nil {
		next = &source
	}
	if old := subcommandSource.Swap(next); old != nil {
		return *old
	}
	return nil
}

func registeredSubcommands() []Subcommand {
	source := subcommandSource.Load()
	if source == nil {
		return nil
	}
	return (*source)()
}
