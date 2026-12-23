package git

import (
	"slices"
	"strings"
	"testing"
)

// #8193 S2: inside the lockdown af's own git admits a name only when the
// operator forwarded it with a host value (AF_GIT_FORWARDED) or it is on the
// explicit afGitAmbientNames allowlist. A deny-list grew one name per bug;
// these are the names the review found still reaching af's credentialed git
// through a hostless session_env_passthrough claim on the image's ENV value.
var afGitImageOnlyNames = []string{
	"GIT_TRACE", "GIT_TRACE2", "GIT_TRACE2_EVENT", "GIT_TRACE_PACKET",
	"GIT_CURL_VERBOSE", "GIT_TRACE_REDACT", "GIT_ALLOW_PROTOCOL",
	"LD_PRELOAD", "LD_LIBRARY_PATH", "OPENSSL_CONF", "OPENSSL_MODULES",
	"SSLKEYLOGFILE", "GNUTLS_KEYLOGFILE", "KRB5_CONFIG", "KRB5CCNAME",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"GH_TOKEN", "SSH_AUTH_SOCK",
}

func TestAfGitScopedEnvironmentAdmitsOnlyForwardedOrAllowlisted(t *testing.T) {
	in := []string{
		"PATH=/usr/bin", "HOME=/af-home",
		"GIT_AUTHOR_NAME=agent", "GIT_COMMITTER_EMAIL=agent@example.invalid",
	}
	for _, name := range afGitImageOnlyNames {
		in = append(in, name+"=/image/"+name)
	}
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "")
	got := afGitScopedEnvironment(in)
	for _, name := range afGitImageOnlyNames {
		if envHasName(got, name) {
			t.Fatalf("an unforwarded, unlisted name must not reach af's git: %s in %v", name, envNames(got))
		}
	}
	for _, want := range in[:4] {
		if !slices.Contains(got, want) {
			t.Fatalf("an allowlisted name must keep its value: %s missing from %v", strings.SplitN(want, "=", 2)[0], envNames(got))
		}
	}

	// The same names forwarded with a host value are the operator's claim.
	t.Setenv(afGitForwardedEnvName, strings.Join(afGitImageOnlyNames, ","))
	got = afGitScopedEnvironment(in)
	for _, name := range afGitImageOnlyNames {
		if !slices.Contains(got, name+"=/image/"+name) {
			t.Fatalf("a forwarded name must keep the forwarded value: %s missing from %v", name, envNames(got))
		}
	}
}

// #8193 S1: a proxy spelling reaches af's credentialed git only if the
// operator forwarded it or its case twin with a host value. A forwarded
// spelling claims its twin with the operator's value, so neither an image
// value on the twin outranks the claim nor does a lowercase-only reader
// (curl's http_proxy) lose the operator's proxy.
func TestAfGitScopedEnvironmentProxyTwinTakesForwardedValue(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "HTTPS_PROXY,http_proxy,NO_PROXY,no_proxy")
	got := afGitScopedEnvironment([]string{
		"HTTPS_PROXY=http://operator:3128", "https_proxy=http://image:1",
		"http_proxy=http://operator:3129", "HTTP_PROXY=http://image:2",
		"NO_PROXY=op.example", "no_proxy=op.lower",
		"ALL_PROXY=socks5://image:3",
	})
	for _, want := range []string{
		"HTTPS_PROXY=http://operator:3128", "https_proxy=http://operator:3128",
		"http_proxy=http://operator:3129", "HTTP_PROXY=http://operator:3129",
		"NO_PROXY=op.example", "no_proxy=op.lower",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("a forwarded proxy and its twin must carry the operator's value — missing %s from %v", strings.SplitN(want, "=", 2)[0], envNames(got))
		}
	}
	for _, name := range []string{"https_proxy", "HTTP_PROXY", "NO_PROXY", "no_proxy", "HTTPS_PROXY", "http_proxy"} {
		if n := envCount(got, name); n != 1 {
			t.Fatalf("%s must appear exactly once, got %d in %v", name, n, envNames(got))
		}
	}
	if envHasName(got, "ALL_PROXY") || envHasName(got, "all_proxy") {
		t.Fatalf("an unforwarded proxy pair must not reach af's git: %v", envNames(got))
	}
}

// The S1 reproduction through the real pipeline: an image ENV HTTPS_PROXY
// with nothing forwarded and no claim at all survives sessionenv.Filter
// (commonNames), and a hostless claim admits GIT_TRACE and LD_PRELOAD.
// None may reach cmd.Env of af's own credentialed git.
func TestGitCommandEnvironmentDropsUnforwardedImageNames(t *testing.T) {
	t.Setenv(afGitConfigEnvName, "/af-home/.af-gitconfig")
	t.Setenv(afGitForwardedEnvName, "")
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "GIT_TRACE", "LD_PRELOAD", "GIT_ALLOW_PROTOCOL"} {
		t.Setenv(name, "/image/"+name)
	}
	g := &GitWorktree{}
	if err := g.SetHookEnvironment([]string{"GIT_TRACE", "LD_PRELOAD", "GIT_ALLOW_PROTOCOL"}); err != nil {
		t.Fatalf("SetHookEnvironment: %v", err)
	}
	final := repoLocalGitEnvironment(g.gitCommandEnvironment())
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "GIT_TRACE", "LD_PRELOAD", "GIT_ALLOW_PROTOCOL"} {
		if envHasName(final, name) {
			t.Fatalf("an image-only name must not reach af's credentialed git: %s in %v", name, envNames(final))
		}
	}
	if !envHasName(final, "PATH") {
		t.Fatalf("PATH must still reach af's git: %v", envNames(final))
	}
}

// envNames returns only the names of environ, so a failure message never
// prints a value — the pipeline tests read the real os.Environ(), which on
// a developer machine or CI runner can hold tokens (#8193 S4).
func envNames(environ []string) []string {
	names := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		names = append(names, name)
	}
	return names
}

func envCount(environ []string, name string) int {
	n := 0
	for _, entry := range environ {
		if entryName, _, _ := strings.Cut(entry, "="); entryName == name {
			n++
		}
	}
	return n
}
