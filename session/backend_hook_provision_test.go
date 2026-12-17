package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

const provisionKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIProvisionedHostKey"

// The record is one JSON object and nothing else — the #2862 contract, adopted
// from this contract's first line rather than dragged onto it later.
func TestParseHookProvisionRecordAcceptsOnlyTheRecord(t *testing.T) {
	good := `{"host":"10.0.0.7","user":"af","port":2222,"host_key":"` + provisionKey + `"}`
	record, _, violation := parseHookProvisionRecord(good + "\n")
	require.NotNil(t, record)
	require.Nil(t, violation)
	assert.Equal(t, "10.0.0.7", record.Host)
	assert.Equal(t, "af", record.User)
	assert.Equal(t, 2222, record.Port)

	for name, stdout := range map[string]string{
		"prose before":    "provisioning…\n" + good + "\n",
		"prose after":     good + "\nprovisioned\n",
		"a second record": good + "\n" + good + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			r, _, v := parseHookProvisionRecord(stdout)
			assert.Nil(t, r, "stdout carrying more than the record must yield none")
			require.NotNil(t, v, "and must report the violation so the error can quote it")
		})
	}
}

// host_key is REQUIRED and the parse is what makes that fail closed: a record
// without one never reaches the pinning code at all.
func TestParseHookProvisionRecordRequiresHostAndKey(t *testing.T) {
	for name, body := range map[string]string{
		"no host_key":    `{"host":"10.0.0.7"}`,
		"empty host_key": `{"host":"10.0.0.7","host_key":"  "}`,
		"no host":        `{"host_key":"` + provisionKey + `"}`,
		"unknown field":  `{"host":"10.0.0.7","host_key":"` + provisionKey + `","url":"http://x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			record, sawJSON, violation := parseHookProvisionRecord(body + "\n")
			assert.Nil(t, record)
			assert.True(t, sawJSON, "it printed JSON, so the error must be about SHAPE not absence")
			assert.Nil(t, violation, "a wrong-shaped record is not a stdout violation")
		})
	}
}

// THE host-key answer. A machine created seconds ago has no known_hosts entry,
// and none of af's three postures can help: strict refuses, accept-new is TOFU
// where every session is a first contact, insecure invites the MITM that would
// see the bearer token. The script vouches for the key out of band, af pins it
// for this session, and verification becomes real rather than trust-on-sight.
func TestHookProvisionPinsExactlyTheKeyTheScriptVouchedFor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hook-hosts", "sess")

	path, err := hookProvisionKnownHosts(dir, "10.0.0.7", 0, provisionKey)
	require.NoError(t, err)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.7 "+provisionKey+"\n", string(body),
		"exactly one key, for exactly this host — that is what makes StrictHostKeyChecking a verification")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// A non-default port is part of the known_hosts identity and OpenSSH spells it
// "[host]:port". Getting it wrong fails as "unknown host", which sends the
// operator hunting for the wrong problem.
func TestHookProvisionKnownHostsUsesOpenSSHPortSyntax(t *testing.T) {
	dir := t.TempDir()
	path, err := hookProvisionKnownHosts(dir, "10.0.0.7", 2222, provisionKey)
	require.NoError(t, err)
	body, _ := os.ReadFile(path)
	assert.True(t, strings.HasPrefix(string(body), "[10.0.0.7]:2222 "), "got %q", string(body))

	// Port 22 is the default and must NOT be bracketed, or it would never match.
	plain, err := hookProvisionKnownHosts(t.TempDir(), "10.0.0.7", 22, provisionKey)
	require.NoError(t, err)
	body22, _ := os.ReadFile(plain)
	assert.True(t, strings.HasPrefix(string(body22), "10.0.0.7 "), "got %q", string(body22))
}

// The composed invocation is what makes the pin load-bearing. Each option is
// here for a reason and a regression in any of them silently weakens the check.
func TestHookProvisionSSHCommandPinsVerification(t *testing.T) {
	cmd := hookProvisionSSHCommand("/af/known_hosts", &hookProvisionRecord{
		Host: "10.0.0.7", User: "af", Port: 2222, HostKey: provisionKey,
	})

	assert.Contains(t, cmd, `UserKnownHostsFile="/af/known_hosts"`,
		"verification must use the pinned file, double-quoted at the ssh config layer so a spaced path stays one file")
	assert.Contains(t, cmd, "StrictHostKeyChecking=yes", "with strict checking, or the pin decides nothing")
	assert.Contains(t, cmd, "GlobalKnownHostsFile=/dev/null",
		"or a system-wide entry for a recycled address could satisfy the check instead of our key")
	assert.Contains(t, cmd, "BatchMode=yes", "an unattended provision must fail rather than hang on a prompt")
	assert.Contains(t, cmd, "KnownHostsCommand=none",
		"ssh_config KnownHostsCommand is consulted IN ADDITION to both files, so an operator's Host block "+
			"could otherwise supply a key and satisfy verification without our pin deciding anything")
	assert.Contains(t, cmd, "RemoteCommand=none",
		"the transport always passes its own remote script via \"$@\" in buildRunCommand, so a config "+
			"RemoteCommand makes ssh refuse outright: \"Cannot execute command-line and remote command.\" "+
			"— every provision step AND the live-teardown sandbox sub-reap would fail")
	assert.Contains(t, cmd, "-p 2222")
	assert.Contains(t, cmd, "'af@10.0.0.7'")
}

// EVERY -o option hookProvisionSSHCommand emits, so a new one cannot be added
// without a reviewer pricing its version cost — the same guard
// TestSSHCommandEmitsOnlyLongEstablishedOptions holds for backend=ssh.
//
// backend=ssh takes the reduction `-F none`, so its allowlist is belt-and-braces;
// THIS command deliberately reads the operator's ssh_config, so per-directive
// pinning is the only instrument and the allowlist is the guardrail against the
// "false on the next release" rot ssh_command.go warns about (OpenSSH adds
// keywords across releases, and a pin is a promise to have thought of all of
// them). It fails on an addition OR a removal: an addition is an unpriced version
// floor, and a removal is a lost guarantee — e.g. the RemoteCommand=none pin this
// test was added alongside.
func TestHookProvisionSSHCommandEmitsOnlyKnownOptions(t *testing.T) {
	// Options the command may emit, each with the OpenSSH release that introduced
	// it. The binding floor is OpenSSH 8.5 — KnownHostsCommand (8.5, 2021) sets it,
	// and every other option predates that, so none of them adds version cost.
	allowed := map[string]string{
		"UserKnownHostsFile":    "1.2",
		"GlobalKnownHostsFile":  "1.2",
		"KnownHostsCommand":     "8.5",
		"RemoteCommand":         "7.6",
		"StrictHostKeyChecking": "1.2",
		"BatchMode":             "1.2",
		"ForwardAgent":          "1.2",
	}

	// BOTH shapes: a full record emits `-p` and `user@host`; a minimal one emits
	// neither. The -o set is the same either way, and exercising both keeps the
	// allowlist honest against a future option gated on the port or user branch.
	records := []*hookProvisionRecord{
		{Host: "10.0.0.7", User: "af", Port: 2222, HostKey: provisionKey},
		{Host: "h.invalid", HostKey: provisionKey},
	}
	for _, rec := range records {
		cmd := hookProvisionSSHCommand("/af/known_hosts", rec)
		emitted := map[string]bool{}
		fields := strings.Fields(cmd)
		for i, f := range fields {
			if f != "-o" || i+1 >= len(fields) {
				continue
			}
			name, _, _ := strings.Cut(strings.Trim(fields[i+1], "'"), "=")
			emitted[name] = true
			_, ok := allowed[name]
			assert.True(t, ok,
				"hookProvisionSSHCommand emits -o %s=…, which is not in the priced allowlist. Every option costs "+
					"a MINIMUM OpenSSH VERSION: `KnownHostsCommand` (8.5) already sets the binding floor, and an "+
					"unrecognised -o aborts option parsing rather than warning (#3092). Add it here with the "+
					"release that introduced it, or drop it.", name)
		}
		// The reverse direction: every priced option must actually be emitted, or a
		// pin silently went missing — the failure mode this test exists to catch.
		for name := range allowed {
			assert.True(t, emitted[name],
				"hookProvisionSSHCommand no longer emits -o %s=…, which is in the allowlist. A removal is a lost "+
					"guarantee, not a cleanup — re-add it or update the allowlist with the reason.", name)
		}
	}
}

// No user and no port is the common case and must not emit empty flags.
func TestHookProvisionSSHCommandMinimalRecord(t *testing.T) {
	cmd := hookProvisionSSHCommand("/af/kh", &hookProvisionRecord{Host: "h.invalid", HostKey: provisionKey})
	assert.NotContains(t, cmd, "-p ")
	assert.Contains(t, cmd, "'h.invalid'")
	assert.NotContains(t, cmd, "@")
}

// A record may spell the port either way; both must reach the same pin.
func TestHookProvisionHostPortAcceptsEitherSpelling(t *testing.T) {
	h, p, err := hookProvisionHostPort(&hookProvisionRecord{Host: "10.0.0.7:2222"})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.7", h)
	assert.Equal(t, 2222, p)

	h, p, err = hookProvisionHostPort(&hookProvisionRecord{Host: "10.0.0.7", Port: 2222})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.7", h)
	assert.Equal(t, 2222, p)

	h, p, err = hookProvisionHostPort(&hookProvisionRecord{Host: "10.0.0.7"})
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.7", h)
	assert.Zero(t, p)
}

// The two contracts are alternatives. Setting both is refused rather than
// silently preferring one, because the other's absence would then look like a
// working config.
func TestHookProvisionAndLaunchAreMutuallyExclusive(t *testing.T) {
	h := newHookState(t, "exit 0", "")
	p := newHookProvisioner(h, "both contracts")
	p.hooks.ProvisionCmd = "./provision.sh"
	require.Error(t, p.hooks.Validate())
	assert.Contains(t, p.hooks.Validate().Error(), "alternatives, not layers")
}

// Codex 3726147295: the documented config is `provision_cmd =
// "./.agent-factory/hooks/provision.sh"`, and the daemon runs hooks with a cwd
// unrelated to the repo. A relative value that is not resolved fails to exec.
func TestProvisionCmdResolvesAgainstTheRepoRoot(t *testing.T) {
	root := t.TempDir()
	resolved := config.RemoteHooks{
		ProvisionCmd: "./.agent-factory/hooks/provision.sh",
		DeleteCmd:    "./.agent-factory/hooks/delete.sh",
	}.ResolveCommandPathsForTest(root)

	assert.Equal(t, filepath.Join(root, ".agent-factory/hooks/provision.sh"), resolved.ProvisionCmd,
		"a relative provision_cmd must resolve against the repo root, like launch_cmd and delete_cmd")
	assert.Equal(t, filepath.Join(root, ".agent-factory/hooks/delete.sh"), resolved.DeleteCmd)
}

// Codex 3726147299: the session's identity is the HOOK's. Recording it as
// `sandbox` would persist only SandboxRuntimeCleanupData, so archive/restore
// would route to sandboxRuntime and demand the unrelated global sandbox_ssh
// instead of re-running provision_cmd — and a kill tombstone restored after a
// crash would carry no delete_cmd, leaking the provisioned machine.
func TestProvisionedSessionKeepsTheHookBackendIdentity(t *testing.T) {
	p := newHookProvisioner(hookState{}, "identity")
	p.hooks.DeleteCmd = "/bin/echo"
	p.hooks.ProvisionCmd = "/bin/echo"

	backend := p.provisionedBackend(nil)
	assert.Equal(t, "remote", backend.Type(),
		"a provision_cmd session must persist as a hook session, or restore looks for sandbox_ssh")

	provider, ok := backend.(runtimeCleanupProvider)
	require.True(t, ok, "a provisioned session must stage a cleanup handle, or its machine leaks after a crash")
	data := provider.runtimeCleanupData()
	require.NotNil(t, data)
	require.NotNil(t, data.Hook, "the tombstone must carry delete_cmd, or the machine leaks after a crash")
	assert.Equal(t, "/bin/echo", data.Hook.DeleteCmd)
	assert.Nil(t, data.Sandbox, "and must NOT be a sandbox handle")
}

// Codex 3726241029: Validate guarantees exactly one provisioning command, so
// probing launch_cmd unconditionally ran lookPath("") for every provision-only
// repo and reported the hook backend unavailable — hiding the preferred contract
// from every picker (web, TUI, `af sessions backends`).
func TestProvisionOnlyHooksAreReportedUsable(t *testing.T) {
	h := newHookState(t, "exit 0", "")
	cfg := &config.ResolvedConfig{RemoteHooks: &config.RemoteHooks{
		ProvisionCmd: h.launch, // an executable script standing in for provision_cmd
		DeleteCmd:    h.delete,
	}}
	repo := t.TempDir()

	err := BackendConfigError(BackendHook, cfg)
	require.NoError(t, err, "a provision-only config is complete")

	// The availability probe must inspect provision_cmd, not an empty launch_cmd.
	reason := BackendUnusableReason(BackendHook, cfg, repo)
	if reason != nil {
		assert.NotContains(t, reason.Error(), "launch_cmd",
			"a provision-only repo must never be told its (deliberately absent) launch_cmd is the problem")
	}
}

// sshGOutput holds a canned `ssh -G` body the mock returns, so a test states the
// effective destination as ssh_config would resolve it without running ssh.
func sshGOutput(body string) func(string, []string) (string, error) {
	return func(string, []string) (string, error) { return body, nil }
}

// THE bug (#2847): this transport deliberately reads the operator's ssh_config,
// and a `Host` block can rewrite the destination's known_hosts lookup name with
// `HostName`. A pin written under the record's verbatim host is then never
// consulted, and host-key verification fails on every dial — so the pin must be
// keyed on the config-resolved name. hookProvisionPinTarget runs `ssh -G` (the
// same resolution the free-form sandbox backend uses via
// sandboxSSHEffectiveHost, which exists because "a config can remap its
// destination with HostName") and returns the resolved name+port.
func TestHookProvisionPinTargetResolvesAHostNameRewrite(t *testing.T) {
	restore := SetSSHPrintConfigForTest(sshGOutput("hostname 127.0.0.1\nport 22\n"))
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "alias.example", HostKey: provisionKey})
	require.True(t, resolved, "ssh -G reported a hostname, so the pin is resolved")
	assert.Equal(t, "127.0.0.1", host, "the pin must be keyed on the config-resolved HostName, not the record's verbatim host")
	assert.Equal(t, 22, port, "the resolved default port is reported")
}

// A config HostKeyAlias REPLACES the known_hosts lookup key, so the pin must be
// keyed on the alias — pinning under the resolved hostname would be just as
// unreachable as pinning under the record's verbatim host. OpenSSH uses the alias
// VERBATIM for that lookup (no [alias]:port decoration on a non-default port), so
// the port is suppressed and the resolver reports 0 — the bare alias is what ssh
// looks up.
func TestHookProvisionPinTargetPrefersHostKeyAlias(t *testing.T) {
	restore := SetSSHPrintConfigForTest(sshGOutput("hostname 127.0.0.1\nport 2222\nhostkeyalias pinned-alias\n"))
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "alias.example", Port: 2222, HostKey: provisionKey})
	require.True(t, resolved)
	assert.Equal(t, "pinned-alias", host, "HostKeyAlias overrides the lookup name, so the pin uses it")
	assert.Equal(t, 0, port, "OpenSSH uses the alias verbatim without port decoration, so the pin is the bare alias")
}

// A config `Port` directive for a port-0 record changes the dialed port; the pin
// must be bracketed with it (the [host]:port spelling OpenSSH looks up). A bare-host
// pin would only be found via the no-port fallback, which does NOT run once the
// [host]:port entry exists — so getting this wrong fails verification.
func TestHookProvisionPinTargetResolvesAConfigPort(t *testing.T) {
	restore := SetSSHPrintConfigForTest(sshGOutput("hostname alias.example\nport 2222\n"))
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "alias.example", HostKey: provisionKey})
	require.True(t, resolved)
	assert.Equal(t, "alias.example", host, "no HostName rewrite, so the record's host stands")
	assert.Equal(t, 2222, port, "the config Port directive is reported for a port-0 record")
}

// With no config rewrite, `ssh -G` reports the record's own host and port, so the
// pin is unchanged — the resolution must be a no-op for the common case.
func TestHookProvisionPinTargetPassesThroughWhenNoConfigRewrites(t *testing.T) {
	restore := SetSSHPrintConfigForTest(sshGOutput("hostname 10.0.0.7\nport 2222\n"))
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "10.0.0.7", Port: 2222, HostKey: provisionKey})
	require.True(t, resolved)
	assert.Equal(t, "10.0.0.7", host)
	assert.Equal(t, 2222, port)
}

// If `ssh -G` is unavailable or reports no hostname, the resolver falls back to
// the record's own host/port so the connection is still attempted (the prior
// behavior) and reports resolved=false so the caller can warn that a config
// rewrite would defeat the pin.
func TestHookProvisionPinTargetFallsBackWhenSSHGIsUnavailable(t *testing.T) {
	restore := SetSSHPrintConfigForTest(func(string, []string) (string, error) {
		return "", errors.New("ssh: not found")
	})
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "10.0.0.7", Port: 2222, HostKey: provisionKey})
	assert.False(t, resolved, "an ssh -G failure must report unresolved so the caller warns")
	assert.Equal(t, "10.0.0.7", host, "fallback pins under the record's verbatim host")
	assert.Equal(t, 2222, port)
}

// `ssh -G` reporting no hostname is the second fallback path (a parse that
// yields nothing). The pin stays on the record's own host too.
func TestHookProvisionPinTargetFallsBackWhenSSHGReportsNoHostname(t *testing.T) {
	restore := SetSSHPrintConfigForTest(sshGOutput("port 2222\n"))
	defer restore()

	host, port, resolved := hookProvisionPinTarget(&hookProvisionRecord{Host: "10.0.0.7", Port: 2222, HostKey: provisionKey})
	assert.False(t, resolved)
	assert.Equal(t, "10.0.0.7", host)
	assert.Equal(t, 2222, port)
}

// The resolver must pass `ssh -G` the SAME destination the composed command
// dials — the -p flag (so a record port overrides a config Port) and the
// user@host target — or it would resolve a different destination than the dial
// looks up. This captures the args the mock received.
func TestHookProvisionPinTargetPassesTheDialDestinationToSSHG(t *testing.T) {
	var seenArgs []string
	restore := SetSSHPrintConfigForTest(func(_ string, args []string) (string, error) {
		seenArgs = append([]string(nil), args...)
		return "hostname 10.0.0.7\nport 2222\n", nil
	})
	defer restore()

	_, _, _ = hookProvisionPinTarget(&hookProvisionRecord{Host: "alias.example", Port: 2222, User: "af", HostKey: provisionKey})
	require.Equal(t, []string{"-p", "2222", "af@alias.example"}, seenArgs,
		"ssh -G must see the record port (-p overrides a config Port) and the user@host target")

	// A port-0 record passes no -p, leaving the choice to ssh_config.
	seenArgs = nil
	_, _, _ = hookProvisionPinTarget(&hookProvisionRecord{Host: "alias.example", HostKey: provisionKey})
	require.Equal(t, []string{"alias.example"}, seenArgs,
		"a port-0 record must not pass -p, so a config Port directive can take effect")
}
