package config

// HookCredentialsConfig is the [hook_credentials] table — the opt-in that lets
// a session provisioned by remote_hooks provision_cmd borrow the daemon's
// GitHub push credentials (#5571). The licence is re-checked on every
// credential request for the session's own project: nothing is stored on the
// sandbox, argv or logs, and access ends at kill, archive and reap.
//
// The table is global + personal-project only, never checked-in repo config —
// whose GitHub authority a machine may borrow is identity policy, the same
// boundary account_handoff and limit_account_candidates follow (#3174), and a
// checked-in [hook_credentials] is a load error exactly as push_credentials is
// today. It is also deliberately roomier than its one leaf: the parallel W7.3
// lane adds `agent` to this same table, so the table exists to hold both.
type HookCredentialsConfig struct {
	// Push opts this project's provision_cmd hook sandboxes into push
	// credentials: the provision-time clone authenticates a private https
	// origin, and the live session can `git push` and run `gh` as the operator
	// through the session's scoped callback. Off by default.
	Push bool `toml:"push" json:"push"`
}

// defaultHookCredentialsConfig returns the compiled table — what an absent
// [hook_credentials] resolves to: no credential is lent.
func defaultHookCredentialsConfig() HookCredentialsConfig {
	return HookCredentialsConfig{Push: false}
}
