package session

// #8014 Codex rounds 3-4 and #8017 N11: the `env -i` wall must carry
// every container-env assignment af itself emits — empty and nonempty,
// loader-synthesized, indexed-pair, pinned — plus every operator
// forward, and nothing else. These tests replay the real assembled
// preamble and diff the REAL captured `docker run` argv against the
// wall's carry set in both directions, so a future af emitter the wall
// cannot see turns a test red instead of silently dropping.

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// afEmissionNames is the name set of af's -e emission entries — bare
// `NAME` forwards and `NAME=`/`NAME=value` assignments all cut at the
// first `=`.
func afEmissionNames(entries []string) map[string]bool {
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "=")
		names[name] = true
	}
	return names
}

func TestProvisionPreambleCarriesAfBlankedValues(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.sslVerify")
	if old, was := os.LookupEnv("GIT_CONFIG_VALUE_0"); was {
		require.NoError(t, os.Unsetenv("GIT_CONFIG_VALUE_0"))
		t.Cleanup(func() { os.Setenv("GIT_CONFIG_VALUE_0", old) })
	}
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "gemini", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		},
	}}
	// The -e assembly really does emit af's blank for the hostless pair —
	// pin that contract too, since the wall's fix keys on it.
	require.Contains(t, p.containerEnvironmentNames(), "GIT_CONFIG_VALUE_0=",
		"the account loader must blank the forwarded-but-unset pair member")
	got := replayPreambleEnv(t, p,
		gitIdentityCommand("/workspace", "af", "af@example.invalid"),
		[]string{
			// What `docker run -e` leaves ambient: the operator's two
			// host-valued forwards plus af's own defined-empty blank.
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.sslVerify",
			"GIT_CONFIG_VALUE_0=",
			"HOME=/af-home",
		})
	require.Contains(t, got, "GIT_CONFIG_COUNT=1")
	require.Contains(t, got, "GIT_CONFIG_KEY_0=http.sslVerify")
	require.Contains(t, got, "GIT_CONFIG_VALUE_0=",
		"af's own defined-empty pair blank must survive the wall — "+
			"a live count+key with no value fails every git invocation")
}

// TestProvisionPreambleCarriesAfSynthesizedProxyTwin pins the Codex
// round-4 finding on #8014 verbatim: on a gemini account session that
// forwards HTTP_PROXY and http_proxy with only the uppercase name
// host-set, the account loader synthesizes `-e http_proxy=<operator
// value>` — a NONEMPTY af-generated assignment the blanked leg never
// saw — while forwardedEnvNames excludes the host-unset name. Before
// the emissions leg the wall dropped it, so HTTP clones bypassed the
// operator's proxy on proxy-only networks. The replay's ambient is
// exactly what `docker run -e` leaves: the bare uppercase forward
// resolved to the operator's value plus af's own -e spelling for the
// synthesized lowercase twin.
func TestProvisionPreambleCarriesAfSynthesizedProxyTwin(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://operator-proxy:3128")
	if old, was := os.LookupEnv("http_proxy"); was {
		require.NoError(t, os.Unsetenv("http_proxy"))
		t.Cleanup(func() { os.Setenv("http_proxy", old) })
	}
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "gemini", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"HTTP_PROXY", "http_proxy"},
	}}
	// The loader really does synthesize af's nonempty lowercase twin —
	// pin the contract the wall keys on.
	require.Contains(t, p.containerEnvironmentNames(), "http_proxy=http://operator-proxy:3128",
		"the account loader must reseat the forwarded twin with the operator's value")
	got := replayPreambleEnv(t, p,
		gitCloneCommand("https://example.invalid/o/r.git", "/workspace", true),
		[]string{
			// `docker run -e` leaves: the operator's uppercase forward
			// and af's own -e spelling for the synthesized twin.
			"HTTP_PROXY=http://operator-proxy:3128",
			"http_proxy=http://operator-proxy:3128",
			"HOME=/af-home",
		})
	require.Contains(t, got, "HTTP_PROXY=http://operator-proxy:3128",
		"the operator's forwarded proxy must reach af's git")
	require.Contains(t, got, "http_proxy=http://operator-proxy:3128",
		"af's synthesized lowercase twin must reach af's git — dropping it bypasses the operator proxy")
}

// TestProvisionPreambleCarriesEveryAfEmission pins the round-4 property
// end to end and in BOTH directions on BOTH credential paths: every -e
// entry af itself emits into the captured `docker run` argv is one
// containerEnvEmissions produces (a future af emitter the wall would not
// carry turns this red), every such entry reaches af's provisioning git
// with af's own value — empty, nonempty, loader-synthesized,
// indexed-pair or pinned — and nothing else reaches it. The ambient is
// built from the argv's own -e spellings, exactly as docker leaves them.
func TestProvisionPreambleCarriesEveryAfEmission(t *testing.T) {
	// Poison a repository `-e` or an image ENV plants — none of it is in
	// af's emission set, so none of it may ride the wall.
	poison := []string{
		"GIT_TEST_FSMONITOR=/repo/fsmonitor",
		"OPENSSL_CONF=/repo/openssl.cnf",
		"LD_PRELOAD=/repo/preload.so",
		// N9: the kept survivor rule admits an image trust root ONLY at
		// its ambient value — the sweep below fails if it rides in any
		// other way.
		"SSL_CERT_DIR=/image-cts",
		"AF_FOREIGN_NOISE=repo-value",
	}
	assertArm := func(t *testing.T, runArgv []string, mirror *dockerProvisioner) {
		require.NotEmpty(t, runArgv, "no docker run argv was captured")
		// The real run argv is the ground truth of the container-env
		// boundary. Every entry af's emitter list produces must appear
		// verbatim in it, and every -e name in it must be one af emitted
		// — the two directions pin drift between runContainer and the
		// wall's carry set either way.
		var argvEntries []string
		for i, arg := range runArgv {
			if arg == "-e" && i+1 < len(runArgv) {
				argvEntries = append(argvEntries, runArgv[i+1])
			}
		}
		require.NotEmpty(t, argvEntries, "no -e entries were captured in the run argv")
		emissions := mirror.containerEnvEmissions()
		argvSet := make(map[string]bool, len(argvEntries))
		for _, entry := range argvEntries {
			argvSet[entry] = true
		}
		for _, entry := range emissions {
			require.Truef(t, argvSet[entry],
				"containerEnvEmissions emits %q but the run argv never carried it — the emitter list drifted from runContainer", entry)
		}
		afNames := afEmissionNames(emissions)
		for _, entry := range argvEntries {
			name, _, _ := strings.Cut(entry, "=")
			require.Truef(t, afNames[name] || name == "PATH",
				"the run argv carries -e %q, which containerEnvEmissions does not produce — the wall cannot carry an emitter it cannot see", entry)
		}
		// The replay's ambient is what docker -e leaves: valued entries
		// as spelled, defined-empty entries empty, a bare NAME resolving
		// its forwarded host value — here a sentinel, since the pass
		// must carry whatever ambient holds.
		expected := map[string]string{}
		// ambientVals tracks the last-wins ambient value per name —
		// the ambient survivor leg passes exactly that for a trust pin.
		ambientVals := map[string]string{}
		var ambient []string
		// af's own keep literals outrank the -e entry for the same name
		// — the literals sit in `env -i`'s argv and the emission leg
		// skips them — so an af -e for a pinned name resolves the pin's
		// value, which is also af's own. Which literal actually stands is
		// claim-dependent (a claimed GIT_CONFIG_SYSTEM suppresses the
		// NOSYSTEM pin and its -e blank wins), so read them off the real
		// preamble rather than re-deriving each rule.
		keepValues := map[string]string{}
		{
			var head string
			for _, clause := range strings.Split(
				mirror.trustPathUnpinnedScript("true"), "; ") {
				if i := strings.Index(clause, "exec env -i "); i >= 0 {
					head = clause[i+len("exec env -i "):]
					break
				}
			}
			for _, tok := range strings.Fields(head) {
				// Literal args only — a "$NAME" pass or a
				// "${XDG_CONFIG_HOME%/}" redirect is claim-shaped and
				// resolved ambient-side, never an override for an af -e.
				if name, v, ok := strings.Cut(strings.Trim(tok, `"`), "="); ok &&
					!strings.Contains(v, "$") {
					keepValues[name] = strings.Trim(v, "'")
				}
			}
		}
		for _, entry := range argvEntries {
			name, value, hasEq := strings.Cut(entry, "=")
			switch {
			case name == "PATH":
				// af's image-PATH re-assert names a container path that
				// does not exist on the host — the replay keeps the stub
				// PATH so `git` resolves; the keep pass carries it.
				expected[name] = ""
				continue
			case !hasEq:
				// A bare NAME is a host-valued forward — the pass
				// carries whatever ambient resolves, here a sentinel.
				expected[name] = name + ".forwarded-sentinel"
				ambient = append(ambient, name+"="+expected[name])
				ambientVals[name] = expected[name]
				continue
			case keepValues[name] != "":
				expected[name] = keepValues[name]
			case name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR":
				// The ambient survivor leg decides presence — expected
				// is the ambient value, checked separately below.
				expected[name] = ""
			default:
				expected[name] = value
			}
			ambient = append(ambient, entry)
			ambientVals[name] = value
		}
		for _, entry := range poison {
			name, value, _ := strings.Cut(entry, "=")
			ambientVals[name] = value
		}
		got := replayPreambleEnv(t, mirror,
			gitIdentityCommand("/workspace", "af", "af@example.invalid"),
			append(ambient, poison...))
		gotMap := make(map[string]string, len(got))
		for _, entry := range got {
			name, value, _ := strings.Cut(entry, "=")
			gotMap[name] = value
		}
		trustPins := sessionenv.TrustPathPinNames()
		for name, want := range expected {
			switch {
			case slices.Contains(trustPins, name):
				// The ambient survivor rule (#8017 N9, kept): the name
				// is absent when its sibling was empty, else it passes
				// exactly its ambient value — never a literal arg.
				if v, present := gotMap[name]; present {
					require.Equalf(t, ambientVals[name], v,
						"the trust pin %s may only pass its ambient value: %v", name, got)
				}
			case name == "PATH":
				_, present := gotMap[name]
				require.Truef(t, present,
					"af's %s emission must reach af's git: %v", name, got)
			default:
				require.Equalf(t, want, gotMap[name],
					"af's -e emission %s=%q must reach af's git exactly as af emitted it: %v", name, want, got)
			}
		}
		// Nothing else may pass: every name in af's git env is an af
		// emission, an af pin/keep default, an ambient-surviving trust
		// pin, or shell noise the re-exec adds — the poisoned names are
		// absent by the same sweep.
		allowed := afEmissionNames(emissions)
		for _, name := range []string{
			"PATH", "HOME", "LC_ALL", "GIT_TERMINAL_PROMPT",
			"GIT_SSH_COMMAND", "GIT_SSH", "GIT_ASKPASS", "SSH_ASKPASS",
			"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL",
			// The re-exec'd /bin/sh adds its own book-keeping names to
			// the dump — not ambient, not af, not a leak.
			"PWD", "SHLVL", "OLDPWD", "_",
		} {
			allowed[name] = true
		}
		for name := range gotMap {
			if slices.Contains(trustPins, name) &&
				gotMap[name] == ambientVals[name] {
				// The ambient survivor leg: an image or af-emitted trust
				// pin reaches af's git with exactly its ambient value —
				// the rule this test pins (#8017 N9, kept).
				continue
			}
			require.Truef(t, allowed[name],
				"%s reached af's git but af never emitted -e for it and it is not an af pin: %v", name, got)
		}
	}

	mountScripts, mountArgv, mountMirror := provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil)
	require.NotEmpty(t, mountScripts)
	assertArm(t, mountArgv, mountMirror)
	acctScripts, acctArgv, acctMirror := provisionDockerAccountCapturingExecs(t, "gemini", nil)
	require.NotEmpty(t, acctScripts)
	assertArm(t, acctArgv, acctMirror)

	// A passthrough matrix row fires every conditional emitter the nil
	// arm cannot reach (#8017 N11): bare forwards, the loader's hostless
	// blanks and proxy-twin synthesis, the claimed config routes that
	// suppress af's valued -e and keep literals, the forwarded trust pin,
	// the reassert-suppressed name, the count/pair machinery, and the
	// AF_GIT_FORWARDED marker. The complementary arm — unforwarded
	// SHELL/GIT_CONFIG_* emitting af's valued -e — is the nil row above.
	richPassthrough := []string{
		"HTTP_PROXY", "http_proxy", "SHELL",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		"SSL_CERT_FILE", "CODE_ASSIST_ENDPOINT", "GH_TOKEN", "GIT_SSH",
	}
	t.Setenv("HTTP_PROXY", "http://operator-proxy:3128")
	os.Unsetenv("http_proxy") // claimed-but-hostless: af synthesizes the twin
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	t.Setenv("GIT_CONFIG_SYSTEM", "/operator/system.gitconfig")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraHeader")
	// Defined-empty parses on the host (the helpers run real git) but is
	// no host value to af — the loader's claimed-but-hostless pair blank
	// and the count neutralizer fire on it.
	t.Setenv("GIT_CONFIG_VALUE_0", "")
	t.Setenv("SSL_CERT_FILE", "/operator/ca.pem")
	t.Setenv("CODE_ASSIST_ENDPOINT", "http://operator-endpoint")
	t.Setenv("GH_TOKEN", "operator-token")
	t.Setenv("GIT_SSH", "/operator/ssh")
	richMountScripts, richMountArgv, richMountMirror := provisionDockerCapturingExecs(t, tmux.ProgramGemini, richPassthrough)
	require.NotEmpty(t, richMountScripts)
	assertArm(t, richMountArgv, richMountMirror)
	richAcctScripts, richAcctArgv, richAcctMirror := provisionDockerAccountCapturingExecs(t, "gemini", richPassthrough)
	require.NotEmpty(t, richAcctScripts)
	assertArm(t, richAcctArgv, richAcctMirror)
}
