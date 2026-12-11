package tmux

import "strings"

// devinProcessModelFlag selects where devin runs a session: in its background
// daemon (the default since devin 3000.13.4) or inside the launched CLI itself.
const devinProcessModelFlag = "--process-model"

// EnsureDevinInProcess appends "--process-model in-process" to a devin launch
// command, so the session runs inside the pane's own devin process rather than
// in devin's background daemon. af applies it to ACCOUNT-SCOPED devin launches
// only (#5571), for two measured reasons:
//
//   - The daemon listens on $XDG_DATA_HOME/devin/cli/daemon/daemon.sock, and an
//     account scope IS that data home. A sandbox's scope sits under a
//     title-derived session dir, so the socket path passes the platform's
//     unix-socket limit for an ordinary title, and devin 3000.17.16 then refuses
//     to start: "the devin daemon socket path has N bytes and the limit on this
//     platform is M bytes … pass --process-model=in-process".
//   - The daemon is "shared by `devin` commands and started if needed", and
//     `devin daemon stop` is the way devin daemon --help documents it ending;
//     af's teardown sends no such command, so a daemon could keep serving the
//     account after teardown removed the scope it was synced into.
//
// The flag outranks devin's own process_model setting ("Overrides the
// `process_model` setting, or the default, for this run"), so a user's
// settings cannot move a scoped session back into a daemon.
//
// The same two guards as EnsureDevinWorkspaceTrustSuppressed, for the same
// reasons: a non-devin command (a program_overrides entry pointing "devin" at
// another binary) is returned unchanged, and a command that already names the
// flag is left alone rather than given a second copy.
func EnsureDevinInProcess(command string) string {
	if DetectAgentFromCommand(command) != ProgramDevin {
		return command
	}
	if strings.Contains(command, devinProcessModelFlag) {
		return command
	}
	return command + " " + devinProcessModelFlag + " in-process"
}
