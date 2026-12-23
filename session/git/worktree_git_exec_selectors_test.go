package git

import (
	"slices"
	"strings"
	"testing"
)

// afGitScopedEnvironment must drop GIT_EXEC_PATH and GIT_PROXY_COMMAND when
// they arrive claimed-but-hostless (the image's ENV value admitted by a
// session_env_passthrough claim the host carried no value for). Both are
// program-executing selectors — GIT_EXEC_PATH is the directory git resolves
// every helper (ssh, git-remote-https, git-upload-pack) from first, and
// GIT_PROXY_COMMAND is exec'd verbatim as the connect proxy for git://
// origins — so an image value under either runs af's credentialed
// fetch/push with image-authored programs, exactly the property the
// trust-family names (#7891 N2) and the SSH/askpass selectors (#8002 N1)
// are already scoped against. Before #8189 neither name was on the old
// deny-list, so an image value passed through verbatim into af's own git
// cmd.Env; since #8193 the allowlist drops them with every other
// unforwarded name.
func TestAfGitScopedEnvironmentDropsExecClassSelectors(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	// AF_GIT_FORWARDED unset: claimed-but-hostless shape — no host value
	// exempts either name, so the image's ENV value must not reach af's git.
	in := []string{
		"HOME=/af-home",
		"GIT_EXEC_PATH=/image/libexec",
		"GIT_PROXY_COMMAND=/image/conn-proxy",
		// Control arm: names the families already cover behave as documented.
		"GIT_SSH_COMMAND=sh /workspace/.x", // selector: dropped, re-pinned to ssh
		"GIT_SSL_NO_VERIFY=1",              // trust: dropped outright
	}
	got := afGitScopedEnvironment(in)

	for _, bad := range []string{
		"GIT_EXEC_PATH=/image/libexec",
		"GIT_PROXY_COMMAND=/image/conn-proxy",
		"GIT_SSL_NO_VERIFY=1",
		"GIT_SSH_COMMAND=sh /workspace/.x",
	} {
		if slices.Contains(got, bad) {
			t.Fatalf("an image value for a scoped name must never reach af's own git: %q present in %v", bad, got)
		}
	}
	// The exec-class names have no safe default across images (no hardcoded
	// GIT_EXEC_PATH is correct), so they must be DROPPED, not re-pinned to a
	// default — mirroring GIT_SSH_VARIANT's treatment, not the SSH/askpass
	// pairs' default-backstop.
	for _, name := range []string{"GIT_EXEC_PATH", "GIT_PROXY_COMMAND"} {
		for _, entry := range got {
			entryName, _, _ := strings.Cut(entry, "=")
			if entryName == name {
				t.Fatalf("an unclaimed exec-class selector must be dropped outright, not re-pinned: %s present in %v", name, got)
			}
		}
	}
	// Control arm: the SSH selector is still pinned to af's ssh default, and
	// HOME (an allowlisted name) survives — the drop machinery is working
	// exactly as designed for every covered name.
	for _, want := range []string{"GIT_SSH_COMMAND=ssh", "HOME=/af-home"} {
		if !slices.Contains(got, want) {
			t.Fatalf("the covered names must still behave as documented — missing %q: %v", want, got)
		}
	}
}

// A host-valued operator forward (AF_GIT_FORWARDED) is the exemption arm: an
// operator who genuinely needs a custom helper directory or connect proxy
// delivers it with a host value + mount, and the drop arm must keep the
// operator's value — the same forwarded-or-dropped rule the SSH pairs and the
// trust-family names already follow. This is what makes the drop correct
// over a naive pin: a real claim survives.
func TestAfGitScopedEnvironmentKeepsForwardedExecClassSelectors(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "GIT_EXEC_PATH,GIT_PROXY_COMMAND")
	in := []string{
		"GIT_EXEC_PATH=/operator/libexec",
		"GIT_PROXY_COMMAND=/operator/conn-proxy",
		// An unclaimed image value under a DIFFERENT name is still dropped.
		"GIT_SSL_NO_VERIFY=1",
	}
	got := afGitScopedEnvironment(in)
	for _, want := range []string{
		"GIT_EXEC_PATH=/operator/libexec",
		"GIT_PROXY_COMMAND=/operator/conn-proxy",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("a forwarded exec-class selector must keep the operator's value — missing %q: %v", want, got)
		}
	}
	if slices.Contains(got, "GIT_SSL_NO_VERIFY=1") {
		t.Fatalf("an unforwarded trust name must still be dropped when another name is forwarded: %v", got)
	}
	// A forwarded name must NOT be double-appended with a default — exactly
	// one entry for each forwarded name.
	for _, name := range []string{"GIT_EXEC_PATH", "GIT_PROXY_COMMAND"} {
		count := 0
		for _, entry := range got {
			entryName, _, _ := strings.Cut(entry, "=")
			if entryName == name {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("a forwarded exec-class selector must appear exactly once in the output, got %d for %s: %v", count, name, got)
		}
	}
}

// A forwarded GIT_EXEC_PATH does NOT exempt GIT_PROXY_COMMAND and vice versa:
// the two names are independent selectors, so forwarding one keeps the
// operator's value for that name while the other (unclaimed) image value is
// still dropped. This mirrors the per-slot exemption semantics the
// trust-family route names already follow.
func TestAfGitScopedEnvironmentForwardExemptionIsPerName(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "GIT_EXEC_PATH")
	in := []string{
		"GIT_EXEC_PATH=/operator/libexec", // forwarded — kept
		"GIT_PROXY_COMMAND=/image/proxy",  // unclaimed — dropped
	}
	got := afGitScopedEnvironment(in)
	if !slices.Contains(got, "GIT_EXEC_PATH=/operator/libexec") {
		t.Fatalf("the forwarded GIT_EXEC_PATH must keep the operator's value: %v", got)
	}
	if slices.Contains(got, "GIT_PROXY_COMMAND=/image/proxy") {
		t.Fatalf("forwarding GIT_EXEC_PATH must not exempt the unclaimed GIT_PROXY_COMMAND image value: %v", got)
	}
	for _, entry := range got {
		entryName, _, _ := strings.Cut(entry, "=")
		if entryName == "GIT_PROXY_COMMAND" {
			t.Fatalf("an unclaimed GIT_PROXY_COMMAND must be dropped outright, not re-pinned: %v", got)
		}
	}
}

// Without the lockdown marker (AF_GIT_CONFIG unset) the environment passes
// through unchanged — plain sessions and the host daemon's git are untouched,
// exactly as the existing selector and trust-family pass-through tests assert.
func TestAfGitScopedEnvironmentUnmarkedKeepsExecClassSelectors(t *testing.T) {
	in := []string{
		"GIT_EXEC_PATH=/image/libexec",
		"GIT_PROXY_COMMAND=/image/conn-proxy",
	}
	if got := afGitScopedEnvironment(in); !slices.Equal(got, in) {
		t.Fatalf("without the marker env the environment must pass through unchanged: %v", got)
	}
}

// The end-to-end pipeline every af-run credentialed git in the container goes
// through — gitCommandEnvironment (which composes afGitScopedEnvironment with
// the env filter and the LC_ALL/GIT_TERMINAL_PROMPT pins) feeding
// repoLocalGitEnvironment (whose repositoryPathEnvironment strip is the LAST
// hop before cmd.Env) — must NOT deliver an image's GIT_EXEC_PATH or
// GIT_PROXY_COMMAND into the final cmd.Env. This is the report's mechanical
// reproduction: before the fix, GIT_EXEC_PATH=/image/libexec and
// GIT_PROXY_COMMAND=/image/conn-proxy both reached the final environment
// while the covered names behaved as documented.
//
// The claimed-but-hostless admission path is modelled exactly: the operator's
// session_env_passthrough claim is the HookEnvironment extras list, so
// sessionenv.Filter admits the names from os.Environ() (the image ENV value
// the container env holds); AF_GIT_FORWARDED is unset, so af's own git sees
// no host value for them — exactly the shape afGitScopedEnvironment must drop.
// repositoryPathEnvironment does not strip either name (its strip list covers
// repository-local selectors like GIT_DIR, GIT_CONFIG, GIT_OBJECT_DIRECTORY),
// so afGitScopedEnvironment is the only layer that can keep them out of
// cmd.Env — which it now does.
func TestGitCommandEnvironmentAndRepoLocalPipelineDropsExecClassSelectors(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	// AF_GIT_FORWARDED unset: claimed-but-hostless — the host carried no value
	// for these names, so the image's ENV value (set below) is what the claim
	// admits, and af's git must not honour it.
	t.Setenv("GIT_EXEC_PATH", "/image/libexec")
	t.Setenv("GIT_PROXY_COMMAND", "/image/conn-proxy")
	// Control arm: a covered selector admitted by commonNames, whose image
	// value the scoping must drop and re-pin to af's ssh default.
	t.Setenv("GIT_SSH_COMMAND", "sh /image/.x")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")

	g := &GitWorktree{}
	if err := g.SetHookEnvironment([]string{
		"GIT_EXEC_PATH", "GIT_PROXY_COMMAND", "GIT_SSL_NO_VERIFY",
	}); err != nil {
		t.Fatalf("SetHookEnvironment: %v", err)
	}
	scoped := g.gitCommandEnvironment()
	// gitCommandEnvironment = afGitScopedEnvironment(Filter(os.Environ())).
	// The admission path is proven non-vacuous by the sibling
	// TestGitCommandEnvironmentAndRepoLocalPipelineKeepsForwardedExecClassSelectors,
	// which uses the same HookEnvironment claim and shows the names survive
	// when AF_GIT_FORWARDED exempts them. Here AF_GIT_FORWARDED is unset, so
	// the only difference is the scoping drop — the image values must be gone.
	for _, bad := range []string{
		"GIT_EXEC_PATH=/image/libexec",
		"GIT_PROXY_COMMAND=/image/conn-proxy",
		"GIT_SSL_NO_VERIFY=1",
		"GIT_SSH_COMMAND=sh /image/.x",
	} {
		if slices.Contains(scoped, bad) {
			t.Fatalf("gitCommandEnvironment must not carry an image exec-class value into af's git: %q in %v", bad, envNames(scoped))
		}
	}
	for _, name := range []string{"GIT_EXEC_PATH", "GIT_PROXY_COMMAND"} {
		if envHasName(scoped, name) {
			t.Fatalf("gitCommandEnvironment must drop an unclaimed exec-class selector outright (no default pin): %s in %v", name, envNames(scoped))
		}
	}
	// The SSH selector is pinned to af's ssh default here — the scoping
	// machinery is active in the pipeline, so the exec-class drop is not
	// passing vacuously.
	if !slices.Contains(scoped, "GIT_SSH_COMMAND=ssh") {
		t.Fatalf("gitCommandEnvironment must pin the unclaimed SSH selector to af's default: %v", envNames(scoped))
	}

	// The final cmd.Env hop: repoLocalGitEnvironment strips repository-local
	// selectors but NOT GIT_EXEC_PATH/GIT_PROXY_COMMAND, so the scoped drop
	// is the only thing keeping them out of cmd.Env. An image value must be
	// absent AND no default was ever appended under either name.
	final := repoLocalGitEnvironment(scoped)
	for _, bad := range []string{
		"GIT_EXEC_PATH=/image/libexec",
		"GIT_PROXY_COMMAND=/image/conn-proxy",
		"GIT_SSL_NO_VERIFY=1",
		"GIT_SSH_COMMAND=sh /image/.x",
	} {
		if slices.Contains(final, bad) {
			t.Fatalf("repoLocalGitEnvironment must not deliver an image exec-class value to cmd.Env: %q in %v", bad, envNames(final))
		}
	}
	for _, name := range []string{"GIT_EXEC_PATH", "GIT_PROXY_COMMAND"} {
		if envHasName(final, name) {
			t.Fatalf("an unclaimed exec-class selector must be absent from the final cmd.Env: %s in %v", name, envNames(final))
		}
	}
	// The control-arm pin survives the repository-local strip (it is not a
	// repository-local selector), so af's ssh default is what cmd.Env carries.
	if !slices.Contains(final, "GIT_SSH_COMMAND=ssh") {
		t.Fatalf("the pinned SSH selector default must survive into cmd.Env: %v", envNames(final))
	}
}

// The forwarded (host-valued) exec-class selector survives the FULL pipeline —
// the passthrough claim admits the name (HookEnvironment), AF_GIT_FORWARDED
// marks it as host-valued so afGitScopedEnvironment exempts it, and
// repoLocalGitEnvironment does not strip it (it is not a repository-local
// selector), so the operator's custom helper directory / connect proxy reaches
// af's credentialed git. This is the escape hatch the operator uses when a
// custom transport program is genuinely needed, and it must not be broken by
// the drop.
func TestGitCommandEnvironmentAndRepoLocalPipelineKeepsForwardedExecClassSelectors(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "GIT_EXEC_PATH,GIT_PROXY_COMMAND")
	t.Setenv("GIT_EXEC_PATH", "/operator/libexec")
	t.Setenv("GIT_PROXY_COMMAND", "/operator/conn-proxy")

	g := &GitWorktree{}
	if err := g.SetHookEnvironment([]string{"GIT_EXEC_PATH", "GIT_PROXY_COMMAND"}); err != nil {
		t.Fatalf("SetHookEnvironment: %v", err)
	}
	scoped := g.gitCommandEnvironment()
	for _, want := range []string{
		"GIT_EXEC_PATH=/operator/libexec",
		"GIT_PROXY_COMMAND=/operator/conn-proxy",
	} {
		if !slices.Contains(scoped, want) {
			t.Fatalf("gitCommandEnvironment must keep the forwarded operator value — missing %q: %v", want, envNames(scoped))
		}
	}
	final := repoLocalGitEnvironment(scoped)
	for _, want := range []string{
		"GIT_EXEC_PATH=/operator/libexec",
		"GIT_PROXY_COMMAND=/operator/conn-proxy",
	} {
		if !slices.Contains(final, want) {
			t.Fatalf("repoLocalGitEnvironment must keep the forwarded operator value into cmd.Env — missing %q: %v", want, envNames(final))
		}
	}
}

// envHasName reports whether environ carries any entry for name (any value,
// including the empty value), without scanning a value's text for a name.
func envHasName(environ []string, name string) bool {
	for _, entry := range environ {
		entryName, _, _ := strings.Cut(entry, "=")
		if entryName == name {
			return true
		}
	}
	return false
}
