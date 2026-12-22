package daemon

import "fmt"

// HostPickSurface names one wire field a host pick rides on and the Ping bit
// that says the daemon honors it there. A daemon that predates a field drops it
// silently — the session or task would then run on the repo's default backend, on
// a different machine than the one the user pinned it to — so EVERY client (CLI,
// TUI, web) checks the bit before it sends the field, and refuses when the daemon
// does not affirm it (#5571 W6.3).
type HostPickSurface struct {
	// Ignored says what an older daemon would do with a pick it drops.
	Ignored string
	// Bit reads the capability from a Ping reply.
	Bit func(PingResponse) bool
}

var (
	// HostPickOnCreate: CreateSessionRequest.Host.
	HostPickOnCreate = HostPickSurface{
		Ignored: "create the session on the repo's default backend",
		Bit:     func(r PingResponse) bool { return r.HostPick },
	}
	// HostPickOnDeliver: DeliverPromptRequest.Host (send-prompt --create).
	HostPickOnDeliver = HostPickSurface{
		Ignored: "create the session on the repo's default backend",
		Bit:     func(r PingResponse) bool { return r.DeliverHostPick },
	}
	// HostPickOnTask: Task.Host / TaskUpdate.Host.
	HostPickOnTask = HostPickSurface{
		Ignored: "store the task without a host, so every run would use the repo's default backend",
		Bit:     func(r PingResponse) bool { return r.TaskHost },
	}
)

// Require returns nil only when the daemon affirmed the capability. label is how
// the caller's surface names the pick ("--host" on the CLI, "the host pick" in
// the TUI). A Ping that could not be answered (pingErr) refuses too: "could not
// verify" must never mean "send it anyway".
//
// The probe error is quoted, not wrapped (#5968): the probe is a READ, and
// nothing was sent, so a caller classifying the returned error as a mutation
// outcome must not inherit the read's uncertainty (a timeout or a lost response
// would otherwise read as "the write may have landed" and discard the draft).
func (s HostPickSurface) Require(label string, resp PingResponse, pingErr error, host string) error {
	if pingErr != nil {
		return fmt.Errorf("%s %q was not sent: could not confirm the daemon supports host picks: %v", label, host, pingErr)
	}
	if s.Bit(resp) {
		return nil
	}
	version := resp.Version
	if version == "" {
		version = "an unknown version that predates version reporting"
	} else {
		version = "v" + version
	}
	return fmt.Errorf("the daemon (%s) does not support %s here: it would ignore %q and %s. "+
		"Upgrade it and run `af daemon restart`, then retry; nothing was created or changed", version, label, host, s.Ignored)
}

// RequireTaskDeliverMail returns nil only when the daemon affirmed it stores
// a task's deliver mode. A daemon that predates the field would drop "mail"
// and every run would keep typing its prompt into the target's composer —
// the exact behavior the user opted out of — so "could not verify" refuses
// too, like a host pick.
func RequireTaskDeliverMail(label string, resp PingResponse, pingErr error) error {
	if pingErr != nil {
		return fmt.Errorf("%s mail was not sent: could not confirm the daemon supports mail delivery for tasks: %v", label, pingErr)
	}
	if resp.TaskDeliverMail {
		return nil
	}
	version := resp.Version
	if version == "" {
		version = "an unknown version that predates version reporting"
	} else {
		version = "v" + version
	}
	return fmt.Errorf("the daemon (%s) does not support %s mail: it would store the task without it, so every run would keep typing its prompt into the session. "+
		"Upgrade it and run `af daemon restart`, then retry; nothing was created or changed", version, label)
}
