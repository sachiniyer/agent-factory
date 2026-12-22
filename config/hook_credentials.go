package config

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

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
//   - push_token_file / push_token_command: where the token push lends comes
//     from (#8655). Unset, it is the daemon box's own GitHub login; set, it is
//     ONLY this source, read at each credential request, and a source that
//     cannot be read refuses the request rather than falling back to that
//     login. A source alone lends nothing: push stays the opt-in.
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
	// PushTokenFile names a file on the daemon box holding the one token line
	// push lends instead of the daemon's own GitHub login (#8655). An absolute
	// path; the file must be a regular file owned by the daemon's user, mode
	// 0600 or stricter.
	PushTokenFile string `toml:"push_token_file,omitempty" json:"push_token_file,omitempty"`
	// PushTokenCommand is a command (run with sh -c on the daemon box, like
	// move_cmd) whose stdout is the one token line push lends instead of the
	// daemon's own GitHub login (#8655).
	PushTokenCommand string `toml:"push_token_command,omitempty" json:"push_token_command,omitempty"`
}

// The two token-source leaves, by their dotted setting names — the names every
// refusal, doctor line and log line uses.
const (
	PushTokenFileSetting    = "hook_credentials.push_token_file"
	PushTokenCommandSetting = "hook_credentials.push_token_command"
)

// defaultHookCredentialsConfig returns the compiled table — what an absent
// [hook_credentials] resolves to: no credential is lent.
func defaultHookCredentialsConfig() HookCredentialsConfig {
	return HookCredentialsConfig{Agent: false, Push: false}
}

// PushTokenSource is the configured token source for lent push credentials:
// the dotted setting that names it and its value (a path or a command). ok is
// false when neither leaf is set — push then lends the daemon box's own login.
// On a resolved table at most one leaf is set (resolveHookPushTokenSource); on
// a raw layer both being set is the load error validateHookCredentials raises.
func (h HookCredentialsConfig) PushTokenSource() (setting, value string, ok bool) {
	if v := strings.TrimSpace(h.PushTokenFile); v != "" {
		return PushTokenFileSetting, v, true
	}
	if v := strings.TrimSpace(h.PushTokenCommand); v != "" {
		return PushTokenCommandSetting, v, true
	}
	return "", "", false
}

// validateHookCredentials applies the table's per-file rules: one token source
// per file, and a token file named by an absolute path (the daemon reads it
// from no particular working directory).
func validateHookCredentials(h HookCredentialsConfig) error {
	file, command := strings.TrimSpace(h.PushTokenFile), strings.TrimSpace(h.PushTokenCommand)
	if file != "" && command != "" {
		return fmt.Errorf("[hook_credentials] sets both push_token_file and push_token_command: name one token source — clear the other with `af config set %s ''` or `af config set %s ''` (add --project <path> for a project's file)", PushTokenFileSetting, PushTokenCommandSetting)
	}
	if file != "" && !filepath.IsAbs(file) {
		return fmt.Errorf("%s must be an absolute path, got %q", PushTokenFileSetting, file)
	}
	return nil
}

// resolveHookPushTokenSource makes the two token-source leaves resolve as ONE
// setting, the project's source winning whole over the global one (#8655).
// The table merges leaf-wise, which gets two cases wrong on its own:
//
//   - a global push_token_file and a personal push_token_command would both
//     survive the merge; the project's command must replace the global file;
//   - a BLANK personal leaf (`push_token_file = ""`, or what
//     `af config set --project … push_token_file ”` writes) would win over
//     the global value and resolve to no source at all — silently lending the
//     daemon's full login to a project whose operator only cleared its own
//     narrow token (security review on #8662). Blank means "not set here":
//     the global source still applies.
//
// So the effective source is the personal layer's non-blank leaf when it has
// one, else the global table's source, and the leaves and their provenance
// are rewritten to say exactly that. Each layer names at most one non-blank
// leaf (validateHookCredentials).
func resolveHookPushTokenSource(res *ResolvedConfig, global *Config) {
	var value *ResolvedValue
	for i := range res.Resolution {
		if res.Resolution[i].Key == "hook_credentials" {
			value = &res.Resolution[i]
			break
		}
	}
	project := SourceProjectPersonal.String()
	fromProject := func(leaf, v string) bool {
		return value != nil && value.Origins[leaf].Layer == project && strings.TrimSpace(v) != ""
	}
	h := &res.HookCredentials
	keep, keptGlobal := "", false
	switch {
	case fromProject("push_token_file", h.PushTokenFile):
		keep = "push_token_file"
		h.PushTokenCommand = ""
	case fromProject("push_token_command", h.PushTokenCommand):
		keep = "push_token_command"
		h.PushTokenFile = ""
	default:
		// No project source: the global table's, whole — or none.
		h.PushTokenFile, h.PushTokenCommand = "", ""
		if global != nil {
			setting, v, ok := global.HookCredentials.PushTokenSource()
			switch {
			case ok && setting == PushTokenFileSetting:
				h.PushTokenFile, keep, keptGlobal = v, "push_token_file", true
			case ok:
				h.PushTokenCommand, keep, keptGlobal = v, "push_token_command", true
			}
		}
	}
	if value == nil {
		return
	}
	for _, leaf := range []string{"push_token_file", "push_token_command"} {
		if leaf != keep {
			delete(value.Origins, leaf)
			continue
		}
		if !keptGlobal {
			continue
		}
		// The kept value is the global one; say so even where a blank
		// personal leaf had been recorded as the winner.
		for _, c := range value.Candidates {
			if c.Layer == SourceGlobal.String() {
				if value.Origins == nil {
					value.Origins = map[string]SourceRef{}
				}
				value.Origins[leaf] = SourceRef{Layer: c.Layer, Path: c.Path, Format: c.Format, KeyPath: "hook_credentials." + leaf}
				break
			}
		}
	}
}

// validatePushTokenFileLeaf is the `af config set hook_credentials.push_token_file`
// check: the same absolute-path rule the loader applies, before anything is
// written. An empty value clears the leaf.
func validatePushTokenFileLeaf(_ string, value string) error {
	value = strings.TrimSpace(value)
	if value != "" && !filepath.IsAbs(value) {
		return fmt.Errorf("%s must be an absolute path, got %q", PushTokenFileSetting, value)
	}
	return nil
}

// PushTokenSourceConfiguredAnywhere reports whether any layer af can see names
// a push token source: the given global table, or any registered project's
// personal file (#8655). It answers the question a credential request asks
// when its session can't be tied to a project config at request time: lending
// the daemon's own login is safe only while NO source is configured, because
// the source the operator named might be the one this session's project
// resolves to. A registry or personal file that can't be read counts as
// configured — the caller can't rule a source out — and so does a scan ctx
// ends first: the file reads are ordinary I/O a stalled mount can hold
// forever, so the scan runs off the caller's goroutine and an unanswered one
// is a refusal, never a wait (Codex P2 on #8662).
func PushTokenSourceConfiguredAnywhere(ctx context.Context, global *Config) bool {
	if global != nil {
		if _, _, ok := global.HookCredentials.PushTokenSource(); ok {
			return true
		}
	}
	if ctx.Err() != nil {
		return true
	}
	done := make(chan bool, 1)
	go func() { done <- personalPushTokenSourceConfigured() }()
	select {
	case configured := <-done:
		return configured
	case <-ctx.Done():
		return true
	}
}

func personalPushTokenSourceConfigured() bool {
	projects, err := ListProjects()
	if err != nil {
		return true
	}
	for _, p := range projects {
		personal, err := LoadProjectConfig(p.ID)
		if err != nil {
			return true
		}
		if personal == nil {
			continue
		}
		if _, _, ok := personal.HookCredentials.PushTokenSource(); ok {
			return true
		}
	}
	return false
}
