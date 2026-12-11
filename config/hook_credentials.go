package config

// HookCredentialsConfig is the [hook_credentials] table — the opt-ins that let
// a session provisioned by remote_hooks provision_cmd borrow credentials it
// could not otherwise hold (#5571).
//
//   - agent: the session's registered account is synced into a per-session
//     scope on the host (W7.3's account sync, the same mechanism a listed ssh
//     host uses): credentials are copied in at provision, refreshes are
//     reconciled back to the registry while the session lives, and the scope
//     is removed at teardown. Off by default.
//   - push: the daemon's GitHub push credentials — nothing is stored on the
//     sandbox, argv or logs, and access ends at kill, archive and reap. Off by
//     default.
//
// The licences are re-checked live at every send or credential request for the
// session's own project, exactly like the listed-host licence is re-checked
// against the host list: flipping a key off withholds the next send, and
// reads/removals still work so the credentials already placed can leave the
// machine.
//
// The table is global + personal-project only, never checked-in repo config —
// whose credentials a machine may borrow is identity policy, the same
// boundary account_handoff and limit_account_candidates follow (#3174), and a
// checked-in [hook_credentials] is a load error exactly as push_credentials is
// today.
type HookCredentialsConfig struct {
	// Agent opts this project's provision_cmd hook sandboxes into carrying the
	// session's account (the --account pick or the default_accounts default):
	// W7.3's per-session synced scope, applied to the host provision_cmd
	// returns. Off by default.
	Agent bool `toml:"agent" json:"agent"`
	// Push opts this project's provision_cmd hook sandboxes into push
	// credentials: the provision-time clone authenticates a private https
	// origin, and the live session can `git push` and run `gh` as the operator
	// through the session's scoped callback. Off by default.
	Push bool `toml:"push" json:"push"`
}

// defaultHookCredentialsConfig returns the compiled table — what an absent
// [hook_credentials] resolves to: no credential is lent.
func defaultHookCredentialsConfig() HookCredentialsConfig {
	return HookCredentialsConfig{Agent: false, Push: false}
}
