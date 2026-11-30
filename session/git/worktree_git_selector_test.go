package git

import (
	"slices"
	"testing"
)

// #8002 N1: every git af itself runs in the container — the provisioning
// execs (preamble) AND the agent-server's own pre-agent git — runs the
// four SSH-transport/askpass selectors as the operator's forwarded value
// or af's default. The agent-server's own `git fetch origin`
// (resolveOriginHead) runs under gitCommandEnvironment →
// afGitScopedEnvironment, which before this fix kept all four selector
// names verbatim from the (filtered) container env — an image's
// GIT_SSH_COMMAND exec'd on af's own fetch, measured by the 8012 review
// probe. The fix scopes them the same way the preamble does: a
// host-valued operator claim (AF_GIT_FORWARDED) keeps the operator's
// value; an unclaimed member is dropped; a pair with no claim at all
// takes af's defaults — ssh and /bin/false, the same values the
// credential-mount boundary re-asserts. The agent's panes still receive
// the image's value — this filter is af's git only.
func TestAfGitScopedEnvironmentScopesSelectors(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")

	// Nothing forwarded: every selector takes af's default — the image's
	// GIT_SSH_COMMAND never execs for af's own fetch.
	in := []string{
		"HOME=/af-home",
		"GIT_SSH_COMMAND=sh /workspace/.x",
		"GIT_SSH=/image/ssh",
		"GIT_ASKPASS=/image/askpass",
		"SSH_ASKPASS=/image/ssh-askpass",
		"GIT_SSH_VARIANT=putty",
	}
	got := afGitScopedEnvironment(in)
	for _, want := range []string{
		"GIT_SSH_COMMAND=ssh", "GIT_SSH=ssh",
		"GIT_ASKPASS=/bin/false", "SSH_ASKPASS=/bin/false",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("an unclaimed selector must be pinned to af's default — missing %q: %v", want, got)
		}
	}
	for _, bad := range in[1:] {
		if slices.Contains(got, bad) {
			t.Fatalf("an image's selector value must never reach af's own git: %v", got)
		}
	}

	// A host-valued operator claim keeps the operator's value and drops
	// the unclaimed sibling — an image GIT_SSH_COMMAND cannot outrank a
	// forwarded GIT_SSH (git consults the COMMAND name first).
	t.Setenv(afGitForwardedEnvName, "GIT_SSH")
	in = []string{"GIT_SSH=/operator/ssh", "GIT_SSH_COMMAND=sh /workspace/.x"}
	got = afGitScopedEnvironment(in)
	if !slices.Contains(got, "GIT_SSH=/operator/ssh") {
		t.Fatalf("the forwarded selector is the operator's claim — it must be kept: %v", got)
	}
	for _, bad := range []string{"GIT_SSH_COMMAND=sh /workspace/.x", "GIT_SSH_COMMAND=ssh", "GIT_SSH=ssh"} {
		if slices.Contains(got, bad) {
			t.Fatalf("the unclaimed sibling must be dropped, not re-pinned over the claim: %v", got)
		}
	}
	// The askpass pair stays unclaimed, so af's defaults are pinned there.
	for _, want := range []string{"GIT_ASKPASS=/bin/false", "SSH_ASKPASS=/bin/false"} {
		if !slices.Contains(got, want) {
			t.Fatalf("the unclaimed askpass pair must take af's defaults — missing %q: %v", want, got)
		}
	}

	// The higher-precedence member claimed: the low member drops.
	t.Setenv(afGitForwardedEnvName, "GIT_ASKPASS")
	in = []string{"GIT_ASKPASS=/operator/askpass --flag", "SSH_ASKPASS=/image/ssh-askpass"}
	got = afGitScopedEnvironment(in)
	if !slices.Contains(got, "GIT_ASKPASS=/operator/askpass --flag") {
		t.Fatalf("the forwarded GIT_ASKPASS must be kept: %v", got)
	}
	for _, bad := range []string{"SSH_ASKPASS=/image/ssh-askpass", "SSH_ASKPASS=/bin/false"} {
		if slices.Contains(got, bad) {
			t.Fatalf("the unclaimed askpass sibling must be dropped: %v", got)
		}
	}
}

// The all-route-slots-claimed edge the 8012 review's N1 named: an operator
// who forwards every git-config route name lifts the config lockdown — but
// the SELECTOR scoping must still apply, or an image's GIT_SSH_COMMAND
// reaches af's own fetch through the very claim that satisfied the config
// rule. The runtime now emits AF_GIT_CONFIG unconditionally on
// credential-carrying sessions, so afGitScopedEnvironment is active here.
func TestAfGitScopedEnvironmentScopesSelectorsWhenAllRoutesClaimed(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName,
		"GIT_CONFIG_GLOBAL,GIT_CONFIG_SYSTEM,GIT_CONFIG_NOSYSTEM,XDG_CONFIG_HOME")
	in := []string{
		"GIT_CONFIG_GLOBAL=/operator/global",
		"GIT_CONFIG_SYSTEM=/operator/system",
		"GIT_CONFIG_NOSYSTEM=0",
		"XDG_CONFIG_HOME=/operator/xdg",
		"GIT_SSH_COMMAND=sh /workspace/.x",
	}
	got := afGitScopedEnvironment(in)
	for _, want := range []string{
		"GIT_CONFIG_GLOBAL=/operator/global",
		"GIT_CONFIG_SYSTEM=/operator/system",
		"GIT_CONFIG_NOSYSTEM=0",
		"XDG_CONFIG_HOME=/operator/xdg",
		"GIT_SSH_COMMAND=ssh",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("claimed config routes keep the operator's files; the unclaimed selector still takes af's default — missing %q: %v", want, got)
		}
	}
	if slices.Contains(got, "GIT_SSH_COMMAND=sh /workspace/.x") {
		t.Fatalf("an image's GIT_SSH_COMMAND must never reach af's own git: %v", got)
	}
}

// Without the lockdown marker the environment still passes through
// unchanged — plain sessions (and the host daemon's git) are untouched.
func TestAfGitScopedEnvironmentUnmarkedKeepsSelectors(t *testing.T) {
	in := []string{"GIT_SSH_COMMAND=sh /workspace/.x", "GIT_ASKPASS=/image/askpass"}
	if got := afGitScopedEnvironment(in); !slices.Equal(got, in) {
		t.Fatalf("without the marker env the environment must pass through unchanged: %v", got)
	}
}
