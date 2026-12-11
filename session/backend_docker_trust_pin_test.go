package session

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// #7889: af's own provisioning execs inherit the container env where
// `-e SSL_CERT_FILE=` stands because `docker run` cannot unset an image ENV.
// The exec helpers re-exec each script under `env -i` (the #8014 N6
// allowlist) so no image or repository name reaches af's provisioning
// git unless af pinned it or the operator forwarded it — the pinned
// path-valued trust names keep the sibling-guarded ambient rule #8017
// N9 documents rather than tightens: a member whose sibling is empty or
// absent is unset, and a name still defined after the guard passes its
// ambient value — so an account-path image pair still reaches af's git
// (the image already owns its CA store; dropping it would break
// corporate-CA images passthrough cannot remedy, since it forwards a
// host value). Each clause is spelled with `case`, never `[ -n ]`,
// so nothing image-defined can shadow a builtin ahead of the wall
// (#8017 N12).
func TestTrustPathUnpinnedScriptUnsetsPinnedTrustNames(t *testing.T) {
	p := &dockerProvisioner{credentialMounts: []string{"mount"}}
	got := p.trustPathUnpinnedScript("git clone https://example.invalid/r.git")
	if !strings.Contains(got, `case $SSL_CERT_FILE in "") unset SSL_CERT_DIR;; esac`) {
		t.Fatalf("SSL_CERT_DIR's ambient unset must stay conditioned on the file slot being empty: %q", got)
	}
	if !strings.Contains(got, `case $SSL_CERT_DIR in "") unset SSL_CERT_FILE;; esac`) {
		t.Fatalf("SSL_CERT_FILE's ambient unset must stay conditioned on the dir slot being empty: %q", got)
	}
	// The ambient survivors re-admit a name still defined after the
	// guard — an image pair, an af blank beside a defined sibling, or a
	// forwarded sibling's partner — via the `${NAME+${#NAME}}` fd
	// frames' conditional length.
	for _, name := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		survivor := fmt.Sprintf(`${%s+${#%s}}`, name, name)
		if !strings.Contains(got, survivor) {
			t.Fatalf("the defined-after-guard %s must pass its ambient value: %q", name, got)
		}
	}
	// The env -i wall makes every other withheld name absent — no per-name
	// unset needed: an image value can only survive as an af keep/pinned
	// literal or a forwarded fd line, and neither exists for these.
	if !strings.Contains(got, "exec env -i ") {
		t.Fatalf("the preamble must exec under the env -i allowlist: %q", got)
	}
	for _, name := range sessionenv.TrustStripNames() {
		if strings.Contains(got, " "+name+"=") {
			t.Fatalf("the allowlist must emit no literal or pass for %s — no defined or resolved value is safe for it: %q", name, got)
		}
	}
	// And the env-config injection names are absent the same way: an
	// image GIT_CONFIG_COUNT would animate whatever indexed pairs the
	// image ships for af's credentialed git.
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		if strings.Contains(got, name+"=") {
			t.Fatalf("the allowlist must emit nothing for %s — an image count animates the image's own config pairs: %q", name, got)
		}
	}
	// The config lockdown (#7891 R1): af's own git reads only files af
	// created — system config off, global pointed at the af-owned file,
	// both redirect names absent.
	for _, clause := range []string{
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'",
	} {
		if !strings.Contains(got, clause) {
			t.Fatalf("the preamble must pin every unclaimed config slot — missing %q: %q", clause, got)
		}
	}
	// The unclaimed redirect names ride only as af's own -e emission —
	// the ambient pass resolves af's re-asserted value, never the
	// image's: after stripping the `NAME ${#NAME}`/`$NAME` fd frame the
	// name must leave no literal arg behind.
	for _, name := range []string{"GIT_CONFIG_SYSTEM", "XDG_CONFIG_HOME"} {
		withoutPasses := strings.NewReplacer(
			name+" ${#"+name+"}", "", "$"+name, "").Replace(got)
		if strings.Contains(withoutPasses, name+"=") {
			t.Fatalf("the unclaimed redirect name %s may carry only af's -e emission — no literal arg: %q", name, got)
		}
	}
	if !strings.HasPrefix(got, "case $SSL_CERT_FILE in ") {
		t.Fatalf("the sibling-guarded ambient unsets must lead the script: %q", got)
	}
	if strings.Contains(got, "[ -n ") {
		t.Fatalf("no pre-wall clause may use the `[` builtin — a bash-as-sh image's BASH_FUNC_[ import would shadow it and run image code: %q", got)
	}
	if !strings.HasSuffix(got, "git clone https://example.invalid/r.git'") {
		t.Fatalf("the operator's script must run verbatim behind the re-exec: %q", got)
	}
}

// An operator-forwarded trust name is claimed by session_env_passthrough
// and the clone needs that forwarded CA to reach a private-CA remote —
// the preamble never unsets a name carrying the operator's forwarded
// VALUE; it may appear only as the sibling condition guarding a pinned
// slot's unset or passing its ambient value through the survivor
// (#7891 R6: a passthrough claim the daemon env lacks emits no -e, so
// exempting the claim would let the image's own ENV through — the
// exemption keys on forwardedEnvNames, not the raw list).
func TestTrustPathUnpinnedScriptKeepsForwardedValues(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "/operator/ca.pem")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	if v, ok := os.LookupEnv("GIT_SSL_CAPATH"); ok {
		t.Cleanup(func() { os.Setenv("GIT_SSL_CAPATH", v) })
	}
	os.Unsetenv("GIT_SSL_CAPATH")
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{SessionEnvPassthrough: []string{
			"SSL_CERT_FILE", "GIT_SSL_NO_VERIFY", "GIT_SSL_CAPATH",
		}},
	}
	got := p.trustPathUnpinnedScript("true")
	for _, name := range []string{"SSL_CERT_FILE", "GIT_SSL_NO_VERIFY"} {
		if strings.Contains(got, "unset "+name) {
			t.Fatalf("a trust name forwarded WITH a host value must not be unset: %q", got)
		}
		if !strings.Contains(got, name+" ${#"+name+"}") {
			t.Fatalf("a trust name forwarded WITH a host value must pass the env -i wall: %q", got)
		}
	}
	if strings.Contains(got, "GIT_SSL_CAPATH") {
		t.Fatalf("a claimed-but-hostless passthrough name emits no -e — the image's ENV would survive, so it must emit nothing at all under the allowlist: %q", got)
	}
	if !strings.Contains(got, `case $SSL_CERT_FILE in "") unset SSL_CERT_DIR;; esac`) {
		t.Fatalf("an unforwarded trust name's ambient unset must stay sibling-guarded: %q", got)
	}
	if !strings.Contains(got, `${SSL_CERT_DIR+${#SSL_CERT_DIR}}`) {
		t.Fatalf("an unforwarded trust name must keep its ambient survivor beside the forwarded sibling: %q", got)
	}
}

// A forwarded git-config-route name exempts ONLY its own slot (#7891 N1,
// the re-review's per-slot rule): forwarding GIT_CONFIG_GLOBAL keeps the
// operator's file but leaves system config off and the XDG redirect
// dropped; forwarding GIT_CONFIG_NOSYSTEM keeps the operator's flag while
// the af-owned global still applies. Only claiming EVERY route name lifts
// the lockdown whole.
func TestTrustPathUnpinnedScriptLockdownIsPerSlot(t *testing.T) {
	newP := func(names ...string) *dockerProvisioner {
		return &dockerProvisioner{
			credentialMounts: []string{"mount"},
			spec:             ProvisionSpec{SessionEnvPassthrough: names},
		}
	}

	// Forwarded GIT_CONFIG_GLOBAL: only the global slot is claimed.
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	got := newP("GIT_CONFIG_GLOBAL").trustPathUnpinnedScript("true")
	if !strings.Contains(got, "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatalf("forwarding GIT_CONFIG_GLOBAL claims only the global slot — NOSYSTEM must still pin: %q", got)
	}
	for _, name := range []string{"GIT_CONFIG_SYSTEM", "XDG_CONFIG_HOME"} {
		withoutPasses := strings.NewReplacer(
			name+" ${#"+name+"}", "", "$"+name, "").Replace(got)
		if strings.Contains(withoutPasses, name+"=") {
			t.Fatalf("the unclaimed %s may carry only af's -e emission — no literal arg: %q", name, got)
		}
	}
	if !strings.Contains(got, "GIT_CONFIG_GLOBAL ${#GIT_CONFIG_GLOBAL}") {
		t.Fatalf("the claimed global slot must pass the operator's file through the wall: %q", got)
	}
	if strings.Contains(got, " GIT_CONFIG_GLOBAL=") {
		t.Fatalf("the claimed global slot must keep the operator's file — af must not pin its own: %q", got)
	}

	// Forwarded GIT_CONFIG_NOSYSTEM: the flag is the operator's, every file
	// slot stays af's.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	got = newP("GIT_CONFIG_NOSYSTEM").trustPathUnpinnedScript("true")
	if !strings.Contains(got, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'") {
		t.Fatalf("forwarding GIT_CONFIG_NOSYSTEM claims only the flag — af's global must still pin: %q", got)
	}
	for _, name := range []string{"GIT_CONFIG_SYSTEM", "XDG_CONFIG_HOME"} {
		withoutPasses := strings.NewReplacer(
			name+" ${#"+name+"}", "", "$"+name, "").Replace(got)
		if strings.Contains(withoutPasses, name+"=") {
			t.Fatalf("the unclaimed %s may carry only af's -e emission — no literal arg: %q", name, got)
		}
	}
	if !strings.Contains(got, "GIT_CONFIG_NOSYSTEM ${#GIT_CONFIG_NOSYSTEM}") {
		t.Fatalf("the claimed NOSYSTEM slot must pass the operator's value through the wall: %q", got)
	}
	if strings.Contains(got, " GIT_CONFIG_NOSYSTEM=") {
		t.Fatalf("the claimed NOSYSTEM slot must keep the operator's value — af must not pin its own: %q", got)
	}

	// Forwarded GIT_CONFIG_SYSTEM: the claimed file would still lose to an
	// ambient or pinned NOSYSTEM, so that name is absent entirely rather
	// than af's =1 asserted over the operator's claim.
	t.Setenv("GIT_CONFIG_SYSTEM", "/operator/gitconfig")
	got = newP("GIT_CONFIG_SYSTEM").trustPathUnpinnedScript("true")
	if !strings.Contains(got, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'") {
		t.Fatalf("the unclaimed global slot stays af's when SYSTEM is claimed: %q", got)
	}
	if !strings.Contains(got, "GIT_CONFIG_SYSTEM ${#GIT_CONFIG_SYSTEM}") {
		t.Fatalf("the claimed system slot must pass through the wall: %q", got)
	}
	if strings.Contains(got, "GIT_CONFIG_NOSYSTEM") {
		t.Fatalf("an ambient NOSYSTEM must be absent so the claimed system file is read: %q", got)
	}

	// Forwarded XDG_CONFIG_HOME with the global slot unclaimed: on
	// credential-mount the claim is undeliverable (af re-asserts
	// XDG_CONFIG_HOME to the session home after run_args), so the name is
	// dropped from the claim set entirely — af's file stays the global and
	// the redirect would otherwise point at the image-controlled home's
	// git/config (#7891 F15). On the ACCOUNT path the forward does reach
	// the container, so the claim holds there: GIT_CONFIG_GLOBAL redirects
	// at the claimed file — an export replaces the XDG global too, so af's
	// own file would silently shadow it (Codex on #7891 N1).
	t.Setenv("XDG_CONFIG_HOME", "/operator/xdg")
	got = newP("XDG_CONFIG_HOME").trustPathUnpinnedScript("true")
	if !strings.Contains(got, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'") {
		t.Fatalf("an undeliverable XDG claim must not exempt its slot — af's global must still pin: %q", got)
	}
	// The name is still af's own -e re-assert (`-e XDG_CONFIG_HOME=<session
	// home>/.config`), so it rides the wall only as af's ambient pass —
	// resolving af's value, never the operator's undeliverable file.
	withoutXDGPass := strings.NewReplacer(
		"XDG_CONFIG_HOME ${#XDG_CONFIG_HOME}", "", "$XDG_CONFIG_HOME", "").Replace(got)
	if strings.Contains(withoutXDGPass, "XDG_CONFIG_HOME") {
		t.Fatalf("an undeliverable XDG claim must not exempt its slot — only af's -e pass may name it: %q", got)
	}
	if strings.Contains(got, "${XDG_CONFIG_HOME%/}/git/config") {
		t.Fatalf("the XDG redirect must never point at the image-controlled home: %q", got)
	}
	got = (&dockerProvisioner{
		spec: ProvisionSpec{
			Account:               sessionenv.Account{Agent: "gemini", Dir: "/acct"},
			SessionEnvPassthrough: []string{"XDG_CONFIG_HOME"},
		},
	}).trustPathUnpinnedScript("true")
	if !strings.Contains(got, `__af_g=${XDG_CONFIG_HOME%/}/git/config`) ||
		!strings.Contains(got, "GIT_CONFIG_GLOBAL ${#__af_g}") {
		t.Fatalf("an XDG-only claim must redirect af's global at the claimed XDG file where the forward is deliverable: %q", got)
	}
	os.Unsetenv("XDG_CONFIG_HOME")

	// Every DELIVERABLE route name claimed on credential-mount: the XDG
	// slot can never be claimed there (the forward never reaches the
	// container), so af emits nothing for it while the other slots pass.
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", "/operator/xdg")
	got = newP("GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "XDG_CONFIG_HOME").
		trustPathUnpinnedScript("true")
	for _, clause := range []string{
		" GIT_CONFIG_NOSYSTEM=", " GIT_CONFIG_GLOBAL=", "af-gitconfig",
	} {
		if strings.Contains(got, clause) {
			t.Fatalf("claiming the deliverable route names exempts their slots — %q must not appear: %q", clause, got)
		}
	}
	// XDG_CONFIG_HOME cannot be claimed on credential-mount — but af's own
	// -e re-assert still emits it, so the only spelling allowed inside the
	// wall is af's ambient pass resolving af's session-home value.
	withoutXDGPass = strings.NewReplacer(
		"XDG_CONFIG_HOME ${#XDG_CONFIG_HOME}", "", "$XDG_CONFIG_HOME", "").Replace(got)
	if strings.Contains(withoutXDGPass, "XDG_CONFIG_HOME") {
		t.Fatalf("XDG_CONFIG_HOME cannot be claimed on credential-mount — only af's -e pass may name it: %q", got)
	}
	for _, name := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM"} {
		if !strings.Contains(got, name+" ${#"+name+"}") {
			t.Fatalf("a deliverable route claim must pass through the wall: %q", got)
		}
	}

	// On the account path every route name claimed lifts the lockdown
	// whole — XDG is deliverable there, so the ambient environment IS the
	// operator's claim and every name passes.
	got = (&dockerProvisioner{
		spec: ProvisionSpec{
			Account:               sessionenv.Account{Agent: "gemini", Dir: "/acct"},
			SessionEnvPassthrough: afGitConfigRouteNames,
		},
	}).trustPathUnpinnedScript("true")
	if strings.Contains(got, "af-gitconfig") {
		t.Fatalf("claiming every route name lifts the lockdown on the account path — af's file must not pin: %q", got)
	}
	for _, name := range afGitConfigRouteNames {
		if !strings.Contains(got, name+" ${#"+name+"}") {
			t.Fatalf("claiming every route name lifts the lockdown — %s must pass through the wall: %q", name, got)
		}
	}

	// A claimed route name that emits no -e (hostless) does NOT claim: the
	// lockdown still applies so af's git cannot read the image's files.
	for _, name := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "XDG_CONFIG_HOME"} {
		os.Unsetenv(name)
	}
	got = newP("GIT_CONFIG_GLOBAL").trustPathUnpinnedScript("true")
	if !strings.Contains(got, "GIT_CONFIG_GLOBAL='/root/.af-gitconfig'") {
		t.Fatalf("a hostless config-route claim must not exempt even its own slot: %q", got)
	}
}

// Without a credential carried there are no claims to hold off — the
// script must be byte-identical so the preamble cannot perturb a plain
// session's image-supplied TLS config (a corporate-CA image is the
// operator's own choice there).
func TestTrustPathUnpinnedScriptNoPinsIsIdentity(t *testing.T) {
	p := &dockerProvisioner{}
	const script = "chmod +x /opt/af/bin/af"
	if got := p.trustPathUnpinnedScript(script); got != script {
		t.Fatalf("a session carrying no credential must pass its script through verbatim: %q", got)
	}
}

// Account-scoped sessions share the hole — the clone runs the same
// execSessionSh children and installs the same credential helper — so the
// preamble fires there too (#7891 widened to the shared surface).
func TestTrustPathUnpinnedScriptAppliesOnAccountSessions(t *testing.T) {
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/acct"},
	}}
	got := p.trustPathUnpinnedScript("git fetch origin")
	if !strings.Contains(got, "exec env -i ") {
		t.Fatalf("an account session's provisioning git must run under the env -i allowlist: %q", got)
	}
	if strings.Contains(got, "GIT_SSL_NO_VERIFY") {
		t.Fatalf("an account session's provisioning git must not see an image GIT_SSL_NO_VERIFY — it emits nothing for it: %q", got)
	}
}

// Unforwarded, every trust spelling stays pinned (#7889 R2): the five
// bundle names are falsy-safe for their measured readers — node ignores
// NODE_EXTRA_CA_CERTS=”, requests falls through REQUESTS_CA_BUNDLE=” to
// CURL_CA_BUNDLE, curl falls from CURL_CA_BUNDLE=” to its compiled CAfile,
// codex treats CODEX_CA_CERTIFICATE=” as unset, grpc-js skips
// GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=” — so defined-empty holds the
// repo/image claim off while staying inert, and SSL_CERT_FILE/SSL_CERT_DIR
// resolve to a real store at the shim.
func TestCredentialMountPinnedNames_AllTrustNamesStayPinned(t *testing.T) {
	for _, row := range []struct{ agent, name string }{
		// The shared routing names pin on every credential-mount agent.
		{"opencode", "SSL_CERT_FILE"}, {"opencode", "SSL_CERT_DIR"},
		{"opencode", "NODE_EXTRA_CA_CERTS"}, {"opencode", "REQUESTS_CA_BUNDLE"},
		{"opencode", "CURL_CA_BUNDLE"},
		// Per-agent tables and the gemini-bundle pin carry the rest.
		{"codex", "CODEX_CA_CERTIFICATE"},
		{"gemini", "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH"},
	} {
		if pinned := credentialMountPinnedNames(row.agent, []string{"OPERATOR_THING"}); !slices.Contains(pinned, row.name) {
			t.Fatalf("%s: unforwarded trust name %s must stay pinned", row.agent, row.name)
		}
	}
}

// A forwarded trust name exempts ONLY itself (#7889 R3 — no transitive
// exemption: the falsy-safe siblings' defined-empty pins are inert for
// their readers, so nothing needs reseating to keep the operator's CA
// ahead).
func TestCredentialMountPinnedNames_ForwardedTrustNameExemptsOnlyItself(t *testing.T) {
	pinned := credentialMountPinnedNames("opencode", []string{"SSL_CERT_FILE"})
	if slices.Contains(pinned, "SSL_CERT_FILE") {
		t.Fatal("the forwarded name itself must leave the pin set")
	}
	for _, name := range []string{
		"SSL_CERT_DIR", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE",
	} {
		if !slices.Contains(pinned, name) {
			t.Fatalf("%s must stay pinned when only SSL_CERT_FILE is forwarded", name)
		}
	}
}

// #7889 R2: a forwarded operator CA must WIN its reader chain — no af-set
// value may sit ahead of it. This is proven through the exec shim itself,
// not pin-set membership (#7895): each row re-execs this test binary with
// the pane's real argv — os.Args[1] = sessionenv.ExecMarker dispatches
// through sessionenv.HandleInternalExec (installed by this package's
// TestMain, exactly as main.go installs it) into the real execInvocation —
// carrying the operator's forwarded value in the extras slot the way
// session_env_passthrough delivers it and the REAL
// credentialMountPinnedNames output as the pin list. The environment the
// shim's final syscall.Exec installs is what the agent inherits, so the
// assertion walks the chain in the order the reader consults it and
// requires the forwarded name to be the first non-empty read.
//
// What this catches that membership never could: the falsy-safe spellings
// must stay defined-empty-pinned PRECISELY because their empty read falls
// through — a mutation re-adding CURL_CA_BUNDLE,
// GRPC_DEFAULT_SSL_ROOTS_FILE_PATH or CODEX_CA_CERTIFICATE to
// trustPathPinCandidates resolves that name to a platform bundle AHEAD of
// the forwarded member in its chain and the row fails (#7890's R2
// regression).
func TestForwardedOperatorCAWinsEveryReaderChain(t *testing.T) {
	// The reader chains, in consult order. Each row forwards one member and
	// asserts it is the chain's first non-empty name in the shim's env; the
	// other members ride the pin list, so the row also proves each stays a
	// falsy-safe defined-empty rather than resolving into the chain.
	chains := []struct {
		reader string
		agent  string // whose credential-mount pin table applies
		names  []string
	}{
		// curl consults CURL_CA_BUNDLE before SSL_CERT_FILE for --cacert;
		// an empty CURL_CA_BUNDLE is skipped (compiled CAfile next).
		{"curl", "opencode", []string{"CURL_CA_BUNDLE", "SSL_CERT_FILE"}},
		// requests: `REQUESTS_CA_BUNDLE or CURL_CA_BUNDLE or verify`.
		{"requests", "opencode", []string{"REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"}},
		// grpc-js's GRPC_DEFAULT_SSL_ROOTS_FILE_PATH replaces node's roots
		// where NODE_EXTRA_CA_CERTS was meant only to add.
		{"grpc-js", "gemini", []string{"GRPC_DEFAULT_SSL_ROOTS_FILE_PATH", "NODE_EXTRA_CA_CERTS"}},
		// codex's custom_ca.rs reads CODEX_CA_CERTIFICATE before rustls's
		// SSL_CERT_FILE.
		{"codex", "codex", []string{"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE"}},
		// OpenSSL and rustls-native-certs both load the file slot before
		// the hashed dir.
		{"OpenSSL", "opencode", []string{"SSL_CERT_FILE", "SSL_CERT_DIR"}},
		{"rustls", "opencode", []string{"SSL_CERT_FILE", "SSL_CERT_DIR"}},
	}
	const operatorCA = "/operator/corp-ca.pem"
	for _, c := range chains {
		for _, forward := range c.names {
			pins := credentialMountPinnedNames(c.agent, []string{forward})
			if slices.Contains(pins, forward) {
				t.Fatalf("%s chain: forwarded %s must leave the pin set", c.reader, forward)
			}
			// The pane argv WrapCommand emits: marker, agent, the extras
			// count and names (the operator's claim), the pins count and
			// names, then the command — env dumps the shim's final
			// environment.
			argv := []string{sessionenv.ExecMarker, c.agent, "1", forward,
				strconv.Itoa(len(pins))}
			argv = append(argv, pins...)
			argv = append(argv, "env")
			// The container env the shim reads: the forwarded value plus
			// every pinned name defined-empty, exactly as `docker run
			// -e NAME=` delivers them — and nothing else: TMUX_PANE
			// absent keeps stampPaneRootPid off the host's tmux, and the
			// unattributed `env` command leaves only common and extras
			// names through the filter, so the forwarded value survives
			// solely on the operator's claim.
			env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", forward + "=" + operatorCA}
			for _, pin := range pins {
				env = append(env, pin+"=")
			}
			cmd := exec.Command(os.Args[0], argv...)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s forwarding %s: the exec shim refused: %v: %s", c.reader, forward, err, out)
			}
			got := make(map[string]string)
			for _, line := range strings.Split(string(out), "\n") {
				if name, value, ok := strings.Cut(line, "="); ok {
					got[name] = value
				}
			}
			first := ""
			for _, name := range c.names {
				if got[name] != "" {
					first = name
					break
				}
			}
			if first != forward {
				t.Fatalf("%s chain %v forwarding %s: the reader's first non-empty name must be the operator's claim; the shim's env gives %s (env %v)", c.reader, c.names, forward, first, got)
			}
		}
	}
}
