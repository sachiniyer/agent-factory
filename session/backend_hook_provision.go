package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
)

// The provisioning-hook contract (#2847): a hook that returns an ssh HOST, not
// an endpoint.
//
// WHY THIS EXISTS. `launch_cmd` makes the script own TRANSPORT as the price of
// owning provisioning: it must start an `af agent-server`, capture its bearer
// token, keep a tunnel alive, and echo a URL. Nearly every wound in this area
// came from that second job — #2845's undecidable stdout, and the whole token
// redaction series (#2684, #2687, #2690, #2748, #2771), which exists only
// because a SECRET travels through a script's stdout, argv, logs and errors.
//
// `provision_cmd` splits the two. The script makes a machine and says how to
// reach it; af does the rest with the sandbox transport (#2476 PR2). What that
// deletes, rather than mitigates:
//
//   - No bearer token ever enters a script. A host address and a host PUBLIC key
//     are not secrets, so redaction stops being load-bearing on this path.
//   - No tunnel to background, so the reap-the-launch-tree machinery is not
//     load-bearing either.
//   - No `af agent-server` lifecycle in user code — af already clones, streams
//     its own binary, starts the server and reads the banner.
//
// `launch_cmd` REMAINS the escape hatch. Some targets have no sshd (certain k8s
// pods, serverless runners, WebSocket-only PaaS) and returning a URL is their
// only option. This is a safe default plus an override, not a replacement.

// hookProvisionRecord is the single JSON object provision_cmd prints on stdout.
//
// Like the endpoint record it replaces, stdout carries this and NOTHING else —
// the #2862 contract, adopted here from the first line rather than retrofitted,
// so "is this the record?" is a parse and never a guess.
type hookProvisionRecord struct {
	// Host is the address af connects to. Required.
	Host string `json:"host"`
	// User is the ssh login. Optional — empty defers to the ssh binary's own
	// resolution, which for this transport means the operator's ~/.ssh/config.
	User string `json:"user,omitempty"`
	// Port is the ssh port. Optional — 0 means ssh's default.
	Port int `json:"port,omitempty"`
	// HostKey is the sandbox's PUBLIC host key in authorized_keys form
	// ("ssh-ed25519 AAAA…"). REQUIRED, and the heart of the contract — see
	// hookProvisionKnownHosts.
	HostKey string `json:"host_key"`
	// WorkspaceSeed names an existing git checkout ON THE PROVISIONED HOST
	// (#5571 W11): af adopts it as the session's workspace instead of
	// cold-cloning origin — the point of a snapshot that already has the
	// project and its build outputs. Optional; empty is the ordinary clone.
	// Verification before it is used lives in session/sandbox_seed.go and
	// refuses a path that is missing, relative, unwritable, not a work tree,
	// on a different origin, or carrying uncommitted changes.
	WorkspaceSeed string `json:"workspace_seed,omitempty"`
}

// parseHookProvisionRecord reads provision_cmd's stdout, which by contract holds
// one JSON object and nothing else.
//
// Deliberately the same discipline as parseHookEndpoint: decode exactly one
// value, refuse anything with content on either side of it. #2845 proved that a
// stdout shared with a tunnel makes "which of these is the record?" undecidable;
// this contract is new, so it starts where that one had to be dragged.
func parseHookProvisionRecord(stdout string) (*hookProvisionRecord, bool, *hookStdoutViolation) {
	open := 0
	for open < len(stdout) && isJSONSpace(stdout[open]) {
		open++
	}
	if open >= len(stdout) {
		return nil, false, nil
	}
	decoder := json.NewDecoder(strings.NewReader(stdout[open:]))
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, false, &hookStdoutViolation{offending: stdout[open:]}
	}
	valueEnd := open + int(decoder.InputOffset())
	tail := valueEnd
	for tail < len(stdout) && isJSONSpace(stdout[tail]) {
		tail++
	}
	if tail < len(stdout) {
		return nil, true, &hookStdoutViolation{offending: stdout[tail:]}
	}

	var record hookProvisionRecord
	decodeStrict := json.NewDecoder(strings.NewReader(string(raw)))
	decodeStrict.DisallowUnknownFields()
	if err := decodeStrict.Decode(&record); err != nil {
		return nil, true, nil
	}
	if strings.TrimSpace(record.Host) == "" || strings.TrimSpace(record.HostKey) == "" {
		return nil, true, nil
	}
	return &record, true, nil
}

// hookProvisionKnownHosts writes a known_hosts file holding EXACTLY the one key
// this session's sandbox presented, and returns its path.
//
// This is the answer to the problem that blocked the whole idea: a VM created
// seconds ago has no known_hosts entry, and the resulting prompt is precisely
// what an unattended provision cannot answer. None of af's three postures works
// for it — `strict` refuses an unknown host outright; `accept-new` is
// trust-on-first-use where EVERY session is a first contact, so its one-time
// window is open every time, and its append-only store later REFUSES a
// legitimate VM once a name or IP is recycled; `insecure` is a standing
// invitation to a man-in-the-middle that would see the bearer token.
//
// The way out is that the provisioning script is the only party with an
// AUTHENTIC channel to the key — it is talking to the provider's control plane,
// which af cannot reach. It either reads the key back (AWS console output, GCP
// guest attributes) or, better, injects one it generated via cloud-init before
// first boot. So the script returns it, af pins it for this session only, and
// `StrictHostKeyChecking=yes` against a file containing exactly that key is a
// VERIFICATION rather than a trust-on-first-use.
//
// Fails closed: a record with no key never reaches here, because the parse
// rejects it.
func hookProvisionKnownHosts(dir, host string, port int, hostKey string) (string, error) {
	// Through the home guard: hookProvisionSessionDir builds this from
	// config.GetConfigDir, so it is inside the AF home and is created on the
	// session-launch path, ahead of the create's persist (#3850).
	if err := config.MkdirAllUnderAFHome(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create the per-session host-key directory %q: %w", dir, err)
	}
	path := filepath.Join(dir, HookHostsPinFileName)
	// A non-default port is part of the known_hosts identity, and OpenSSH spells
	// it "[host]:port". Getting this wrong makes verification fail with a message
	// about an unknown host rather than about the port.
	entryHost := host
	if port != 0 && port != 22 {
		entryHost = "[" + host + "]:" + strconv.Itoa(port)
	}
	line := entryHost + " " + strings.TrimSpace(hostKey) + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		return "", fmt.Errorf("cannot write the per-session known_hosts %q: %w", path, err)
	}
	return path, nil
}

// hookProvisionSSHCommand composes the ssh invocation for a provisioned host.
//
// It pins verification to the per-session file and turns strict checking ON.
// That combination is what makes this safe on a host with no prior history:
// there is exactly one acceptable key, af put it there, and the script vouched
// for it out of band.
//
// GlobalKnownHostsFile=/dev/null is not belt-and-braces — without it OpenSSH
// still consults /etc/ssh/ssh_known_hosts, so a system-wide entry for a recycled
// address could satisfy the check instead of the key we actually pinned.
func hookProvisionSSHCommand(knownHostsPath string, record *hookProvisionRecord) string {
	parts := []string{
		"ssh",
		// Two-layer quoting, same discipline as ssh_command.go (see sshConfigQuote):
		// this command runs through the shared `sh -c '<sshCmd> "$@"'` wrapper, so
		// shellQuote alone is consumed by the outer shell before ssh sees the value,
		// and ssh re-splits a bare UserKnownHostsFile value on whitespace. An AF
		// home containing a space (the hook store lives under AF home) would
		// otherwise never be the file hookProvisionKnownHosts just wrote.
		"-o", shellQuote("UserKnownHostsFile=" + sshConfigQuote(knownHostsPath)),
		"-o", "GlobalKnownHostsFile=/dev/null",
		// ssh_config(5) consults KnownHostsCommand IN ADDITION to both files, so an
		// operator's matching Host block could hand OpenSSH a different key and
		// satisfy verification without our pin ever deciding anything.
		//
		// KEPT HERE ON PURPOSE, having been deleted from the backend=ssh command for
		// making that backend unusable below OpenSSH 8.5 (#3092). The two calls are
		// not the same: ssh_command.go passes `-F none`, so no config file is read and
		// nothing could install such a helper — the option guarded nothing there. THIS
		// command deliberately DOES read the operator's ssh_config, so the helper is
		// genuinely reachable and this option is the only thing between a `Host` block
		// and af's per-session pin. Deleting it by symmetry would trade a version floor
		// for a key-substitution hole.
		//
		// The cost is real and now documented rather than left to be rediscovered:
		// hook provisioning that returns a host_key needs OpenSSH >= 8.5 on the daemon
		// host. See docs/remote-hooks.md.
		"-o", "KnownHostsCommand=none",
		// The transport always supplies its own remote script — buildRunCommand runs
		// `sh -c '<sshCmd> "$@"' af-sandbox <script>`, so every step (mktemp, git
		// clone, cat > file, nohup af …) reaches ssh as a command-line remote command.
		// ssh_config's RemoteCommand is the ONE directive that makes ssh refuse that
		// combination outright: "Cannot execute command-line and remote command.", at
		// option parsing, before any af command reaches the remote. That is total
		// transport breakage — every provision step AND the live-teardown sandbox sub-
		// reap fail — for a directive THIS command cannot exclude with `-F none`,
		// because it deliberately reads the operator's ssh_config (for User resolution
		// and key verification — see KnownHostsCommand above). ssh_command.go names
		// RemoteCommand as the #1 directive `-F none` exists to exclude on backend=ssh:
		// "af always supplies its own remote script, and ssh refuses the combination
		// outright … Every provision AND every reap fails." This command is in exactly
		// that situation, so the pin is the only thing between a matching `Host` block
		// and the whole transport ceasing to run.
		//
		// All-upside, unlike the other config-injected directives this command leaves
		// unpinned (SendEnv, which stays unpinned deliberately: -o cannot clear it —
		// list options accumulate, and only -F none would exclude it — and it needs
		// AcceptEnv on the remote sshd to take effect at all, while accountScrubEnv
		// re-scopes the account identity vars inside the launch env regardless):
		// RemoteCommand=none is the documented
		// default (no command), the transport never wants a config-injected one, and
		// no hook workflow depends on it — af's commands are one-shot scripts, not
		// interactive sessions. It arrived in OpenSSH 7.6, beneath the 8.5 floor
		// KnownHostsCommand=none above already requires, so it costs no version.
		"-o", "RemoteCommand=none",
		// ForwardAgent=yes under a broad Host block would hand the operator's
		// ssh-agent signing oracle to whatever machine the repo's provision_cmd
		// chose to return — a trust shape listed hosts never carry, since the
		// operator names those. af's remote scripts never need agent forwarding.
		"-o", "ForwardAgent=no",
		"-o", "StrictHostKeyChecking=yes",
		// The script vouches for the key, so there is nobody to ask. Refuse
		// rather than hang forever on a prompt no unattended provision can answer.
		"-o", "BatchMode=yes",
	}
	if record.Port != 0 {
		parts = append(parts, "-p", strconv.Itoa(record.Port))
	}
	target := record.Host
	if user := strings.TrimSpace(record.User); user != "" {
		target = user + "@" + target
	}
	parts = append(parts, shellQuote(target))
	return strings.Join(parts, " ")
}

// newHookSandboxProvisioner builds the transport this hook provisions onto.
//
// It is a seam, and a narrow one: a test overrides it to observe the ssh command
// provisionHost ACTUALLY composed. Without that, every assertion about the
// composed command has to restate provisionHost's own normalization, and then
// provisionHost can stop doing it while the test stays green — which is exactly
// the gap this closes. Production leaves it alone.
var newHookSandboxProvisioner = func(spec ProvisionSpec, sshCmd, afBin, program string) *sandboxProvisioner {
	return &sandboxProvisioner{
		spec:    spec,
		sshCmd:  sshCmd,
		afBin:   afBin,
		program: program,
		// Errors from the shared transport must name THIS backend. An operator whose
		// provision_cmd clone failed should not be sent to look up sandbox_ssh.
		backendLabel: string(BackendHook),
	}
}

// hookProvisionPinnedRecord normalizes a record for pinning: the port is split
// out of Host when it was spelled there, and the returned copy carries the split
// values. Extracted so the connection tests traverse THIS handoff rather than
// repeating the assignment — a test that restates it would pass even if
// provisionHost stopped doing it.
func hookProvisionPinnedRecord(record *hookProvisionRecord) (pinned hookProvisionRecord, host string, port int, err error) {
	host, port, err = hookProvisionHostPort(record)
	if err != nil {
		return hookProvisionRecord{}, "", 0, err
	}
	pinned = *record
	pinned.Host, pinned.Port = host, port
	return pinned, host, port, nil
}

// hookProvisionHostPort resolves a record's address through the SHARED resolver —
// the same one backend=ssh uses — so a record cannot reach a different port
// depending on which backend read it (#3044). Port 0 means unspecified, which
// leaves the choice to the ssh binary.
func hookProvisionHostPort(record *hookProvisionRecord) (string, int, error) {
	return resolveSSHHostPort(record.Host, record.Port)
}

// hookProvisionPinTarget resolves, through `ssh -G`, the host name and port
// OpenSSH will use for the known_hosts lookup when dialing record — because THIS
// transport deliberately reads the operator's ssh_config (no -F none), and a
// matching `Host` block can rewrite that lookup name with `HostName` (or override
// it entirely with `HostKeyAlias`). A pin written under the record's own host is
// then never consulted, so host-key verification fails on every dial of the
// session (#2847) — the symptom reads like a wrong-key/MITM alarm on a machine
// created seconds ago, rather than pointing at the config directive that caused
// it.
//
// This is the same OpenSSH behavior the free-form sandbox backend already
// accounts for via sandboxSSHEffectiveHost ("a config can remap its destination
// with HostName"); the hook transport, which ALSO reads the config, got neither
// the resolution nor the documentation.
//
// args mirror hookProvisionSSHCommand's destination spelling — the -p flag (so a
// record port overrides a config Port) and the user@host target — so `ssh -G`
// resolves exactly what the dial will look up. The -o pins the composed command
// emits (KnownHostsCommand, RemoteCommand, …) do not change hostname/port/
// hostkeyalias resolution, so they are not passed: ssh_config's Host/Match
// patterns key on the destination name and -p alone for those three.
//
// The DIAL target is unchanged: the composed command still dials record.Host so
// ssh_config's User/ProxyJump/HostName carry on resolving the connection. Only
// the PIN's lookup name is resolved, to the name ssh will actually check.
//
// On any failure to resolve (ssh -G unavailable, no hostname reported), the
// record's own host/port is returned unchanged so the connection is still
// attempted with the verbatim pin — the prior behavior — and resolved is false
// so the caller can warn that a config rewrite would defeat the pin. A bare
// `HostKeyAlias` blanket in the composed command is NOT the fix: setting it
// disables OpenSSH's no-port fallback, so a port-0 record whose port comes from
// the operator's config would fail the [alias]:port lookup with no retry. The
// sibling Port directive does NOT cause this: a bare-host pin is found via the
// no-port fallback ssh runs whenever HostKeyAlias is unset — only a NAME rewrite
// (HostName; an operator-set HostKeyAlias) makes the pin unreachable.
func hookProvisionPinTarget(record *hookProvisionRecord) (host string, port int, resolved bool) {
	host, port = record.Host, record.Port
	args := []string{}
	if record.Port != 0 {
		args = append(args, "-p", strconv.Itoa(record.Port))
	}
	target := record.Host
	if user := strings.TrimSpace(record.User); user != "" {
		target = user + "@" + target
	}
	args = append(args, target)
	ctx, cancel := context.WithTimeout(context.Background(), machineLookupTimeout)
	defer cancel()
	out, err := sshPrintConfig(ctx, "ssh", args)
	if err != nil {
		return host, port, false
	}
	effHost, effPort, alias := "", port, ""
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch strings.ToLower(k) {
		case "hostname":
			effHost = strings.TrimSpace(v)
		case "port":
			if p, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil && p != 0 {
				effPort = p
			}
		case "hostkeyalias":
			alias = strings.TrimSpace(v)
		}
	}
	// HostKeyAlias, when set, REPLACES the hostname as the known_hosts lookup key,
	// so the pin must be keyed on it instead — pinning under the resolved hostname
	// would be just as unreachable as pinning under the verbatim record host.
	// OpenSSH uses the alias VERBATIM: unlike a plain hostname, it does NOT spell
	// the lookup as [alias]:port on a non-default port, so decorating the pin with
	// the port would make it never match and verification would fail. Suppress the
	// port here so hookProvisionKnownHosts writes the bare alias — the exact
	// spelling ssh looks up. (This also keeps the prior behavior for a record whose
	// host equals its HostKeyAlias with a config-supplied Port: a bare pin, not a
	// bracketed one.)
	if alias != "" {
		effHost = alias
		effPort = 0
	}
	if effHost == "" {
		return host, port, false
	}
	return effHost, effPort, true
}

// provisionHostOrReap runs the ssh-host contract end to end, reaping via
// delete_cmd on any failure exactly as the endpoint contract does.
//
// The reap gate is deliberately the SAME one #1955 established for launch_cmd:
// once provision_cmd has STARTED, a sandbox may exist, and "it failed" is not
// evidence that nothing was created.
func (p *hookProvisioner) provisionHostOrReap() (ProvisionResult, error) {
	p.resolveAuthSelectors()
	res, err := p.provisionHost()
	if err == nil {
		return res, nil
	}
	p.quiesceLaunchGroup()
	if reapErr := p.reap(); reapErr != nil {
		return ProvisionResult{}, fmt.Errorf("%w\n\n%s", errors.Join(err, reapErr), p.orphanWarning(reapErr))
	}
	return ProvisionResult{}, err
}

func (p *hookProvisioner) provisionHost() (ProvisionResult, error) {
	// Refuse BEFORE running the script. GitHub is the durable store, so a repo
	// with no origin cannot be cloned onto the sandbox — and running provision_cmd
	// first would create a billable machine to serve a clone guaranteed to fail.
	// The sandbox runtime rejects this up front for the same reason.
	if p.spec.CloneURL == "" {
		return ProvisionResult{}, missingOriginError(BackendHook, p.spec.RepoRoot)
	}
	if p.spec.RecordHookCleanup != nil {
		cleanup := p.cleanupData()
		cleanup.HasKnownHostsDir = true
		if err := p.spec.RecordHookCleanup(&RuntimeCleanupData{Hook: cleanup}); err != nil {
			return ProvisionResult{}, fmt.Errorf("backend=hook: recording the sandbox's cleanup identity before provision_cmd: %w", err)
		}
	}
	record, err := p.runProvisionCmd()
	if err != nil {
		return ProvisionResult{}, err
	}

	pinned, host, port, err := hookProvisionPinnedRecord(record)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: provision_cmd returned an unusable address: %w", err)
	}
	// The machine this session's transport logs in to, recorded the way a listed
	// host's target is (accountSendLicence, #7342): there is no listed name to
	// re-resolve — provision_cmd made this machine for this session — so the
	// record's own host/port/user is the whole identity. The live licence check
	// below asks the OTHER half of the ssh question: does the project still opt
	// in (hook_credentials.agent). Asked before the transport exists, so a
	// refused send never runs a remote command — the same refuse-before-contact
	// ordering sshProvisionHost keeps.
	if port == 0 {
		port = sshDefaultPort
	}
	p.spec.AccountSyncTarget = accountSyncTarget{
		Host: strings.ToLower(host),
		Port: port,
		User: strings.TrimSpace(record.User),
	}
	if p.spec.Account.Dir != "" {
		if lerr := accountSendLicence(p.spec); lerr != nil {
			return ProvisionResult{}, fmt.Errorf("backend=hook: %w", lerr)
		}
	}
	dir, err := hookProvisionSessionDir(p.slug)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: %w", err)
	}
	// No failed provision returns a teardown closure to own this directory, so
	// establish its fallback owner before the call that creates it. Keeping one
	// guard around the rest of the function means a new error return below cannot
	// silently add another leak. The guard stays armed through
	// reapProvisionFailure: that reap stops the transport first, but may still need
	// this pin while it does so. It is disarmed only at the successful handoff to
	// the teardown closure below.
	removeKnownHostsOnFailure := true
	defer func() {
		if removeKnownHostsOnFailure {
			_ = os.RemoveAll(dir)
		}
	}()
	// The pin must be written under the name ssh will actually look up in
	// known_hosts, not the record's own host. THIS command deliberately reads the
	// operator's ssh_config (no -F none), so a `Host` block can rewrite that lookup
	// name with `HostName` (or override it with `HostKeyAlias`) — and a pin under
	// the record's verbatim host is then never consulted, failing host-key
	// verification on every dial of the session (#2847). Only the PIN's lookup
	// name is resolved: the dial still goes to record.Host so ssh_config's
	// User/ProxyJump/HostName carry on resolving the connection. See
	// hookProvisionPinTarget, which mirrors the sandbox backend's
	// sandboxSSHEffectiveHost resolution.
	pinHost, pinPort, pinResolved := hookProvisionPinTarget(&pinned)
	if !pinResolved {
		log.WarningLog.Printf("backend=hook: could not resolve the ssh_config-effective destination for the per-session host-key pin (ssh -G failed or reported no hostname); pinning under the record's own host %q. A ssh_config HostName that rewrites %q would make host-key verification fail on every dial of this session — see docs/remote-hooks.md",
			pinHost, pinned.Host)
	}
	if pinPort == 0 {
		pinPort = sshDefaultPort
	}
	knownHosts, err := hookProvisionKnownHosts(dir, pinHost, pinPort, record.HostKey)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: %w", err)
	}
	afBin, err := sshSelfBinary()
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("backend=hook: cannot locate the af binary to stream onto the sandbox: %w", err)
	}
	// Everything below the transport is the sandbox runtime's, unchanged: mktemp,
	// clone, stream `af`, start the agent-server, read its banner, tunnel, and an
	// identity-checked reap. That reuse is the whole point of splitting
	// provisioning from transport.
	sp := newHookSandboxProvisioner(p.spec, hookProvisionSSHCommand(knownHosts, &pinned), afBin, p.program)
	sp.sandboxBinary = p.sandboxBinary
	if p.spec.MoveOverlay == "" {
		sp.spec.WorkspaceSeed = strings.TrimSpace(record.WorkspaceSeed)
	}
	res, err := sp.provision()
	if err != nil {
		// sp owns LOCAL state the hook cleanup cannot touch: a tunnel child whose
		// ssh/ProxyCommand may be alive without ever opening the forward. delete_cmd
		// destroys the machine but not that process group, so reap it here exactly
		// as sandboxRuntime.Provision does.
		return ProvisionResult{}, sp.reapProvisionFailure(err)
	}
	// delete_cmd owns the MACHINE, so the session's teardown reaps the workspace
	// first and then destroys the host.
	//
	// A successful delete_cmd is CONCLUSIVE and outranks an unknown workspace
	// reap. The workspace lives on a machine that no longer exists, so preserving
	// ErrWorkspaceStateUnknown there would retain a row whose later reaps can only
	// fail against a deleted host while the latched hook reap returns nil —
	// leaving the session stuck in cleanup forever. Only a delete_cmd that did NOT
	// confirm can leave the outcome unknown.
	sandboxTeardown := res.Teardown
	teardown := func() error {
		var sandboxErr error
		if sandboxTeardown != nil {
			sandboxErr = sandboxTeardown()
		}
		hookErr := hookProvisionReapUnpinning(p.reap, dir, p.spec.Title)
		if hookErr == nil {
			// The machine is gone, so nothing about the workspace can still be
			// unknown: sandboxErr is dropped here on purpose. (The pin is dropped by
			// the call above, on the same evidence.)
			return nil
		}
		return errors.Join(sandboxErr, hookErr)
	}
	res.Teardown = teardown
	// provisionedBackend retains the inner provisioner on the backend
	// (#5571 W11): the idle-pause suspend drops its tunnel and the resume
	// re-dials it — and it snapshots the identity into the persisted
	// cleanup handle for a daemon restart.
	res.Backend = p.provisionedBackend(sp)
	if hb, ok := res.Backend.(*HookBackend); ok && sp != nil {
		// The provision_cmd transport survives a daemon restart only if its
		// identity does (#5571 W11): the record's machine, the remote session
		// dir and the W1.1 reattach identity let a reloaded row re-dial the
		// still-running agent-server — and let a PAUSED row re-dial it on
		// resume (a paused accountless row has no endpoint to rebind instead,
		// so without this record its wake fails forever). The transport
		// fields are the record's OWN spelling — what hookProvisionSSHCommand
		// dialled — not spec.AccountSyncTarget's normalized form: a
		// case-sensitive Host block in the operator's ssh_config resolves
		// user/identity on the verbatim name, and restoring the lowercased
		// target would lose it (#8272 review). The licence's comparison
		// target is re-derived from these fields on restore.
		hb.cleanup.Host, hb.cleanup.Port, hb.cleanup.User = pinned.Host, pinned.Port, pinned.User
		hb.cleanup.SessionDir = sp.sessionDir
		hb.cleanup.RemoteAddr = sp.remoteAddr
		hb.cleanup.AgentServerVersion = sp.agentServerVersion
		hb.cleanup.TokenRef = sp.tokenRef
		hb.cleanup.LaunchScript = sp.launchScript
		hb.cleanup.RemotePID = sp.remotePID
		hb.cleanup.LaunchUnconfirmed = sp.launchAttempted
		hb.cleanup.AdoptPending = sp.adoptPending
		hb.cleanup.PanePathDir = sp.panePathDir
		// The adopted-seed lease triple (#8262 + W11): the release lives in
		// the reap's remote script, so a restarted daemon must rebuild it —
		// without these the restored provisioner reaps the workspace and
		// leaves the SEED's lease declining every later session forever.
		hb.cleanup.WorkspaceSeed = sp.spec.WorkspaceSeed
		hb.cleanup.SeedLeaseHeld = sp.seedLeaseHeld
		// seedLeaseBranchOf(), not the raw seedLeaseBranch field: the field is
		// only ever populated at restore (#8262), so a LIVE hook provision
		// leaves it empty — persisting it here would drop the branch (omitempty
		// hides the loss), and the post-restart release guard rebuilt from ""
		// could never match the on-disk lease. The sandbox lane persists the
		// derived value for the same reason (backend_sandbox.go).
		hb.cleanup.SeedLeaseBranch = sp.seedLeaseBranchOf()
		if sp.account != nil {
			// The account workspace's half of the same record (#5571 hook
			// lane): restore rebuilds the write-back channel and re-reads
			// the licence's repo root on every send, and the creator
			// verdict is durable provenance the rebuilt spec must keep —
			// without it a restart would rearm an ineligible lane's sends
			// (#8272 credential review, P2-1). The callback pair
			// provisionedBackend persists under the same guard is the
			// rest of that identity.
			hb.cleanup.AccountSync = true
			hb.cleanup.RepoRoot = sp.spec.RepoRoot
			hb.cleanup.OperatorCreated = sp.spec.OperatorCreated
			hb.cleanup.CreatorAccountEligible = sp.spec.CreatorAccountEligible
		}
	}
	removeKnownHostsOnFailure = false
	return res, nil
}

// hookProvisionReapUnpinning runs a provision_cmd session's delete_cmd reap and
// drops its pinned host-key directory ONLY when that reap returned nil.
//
// It exists so the live teardown and the one rebuilt from a kill tombstone
// cannot drift apart, because the success-only condition is the whole of what
// matters here and it is now spelled once. #3454 was exactly that drift: the
// restored path ran the reap and never removed the directory, so every
// tombstone that outlived its daemon orphaned one.
//
// SUCCESS-ONLY IS LOAD-BEARING, not an optimization. The pin is embedded in this
// session's sandbox ssh command, so removing it while cleanup is still retryable
// would make every later reap fail host-key verification before it could reach
// the machine — a retained row that could never complete. A reap that SUCCEEDED
// settles it the other way: the machine is gone, and the pin has nothing left to
// verify.
//
// A removal that FAILS is logged rather than returned. The machine is genuinely
// gone by then, and promoting a stray directory into a teardown failure would
// retain a row whose delete_cmd can only ever succeed again — trading a leaked
// directory for a session stuck in cleanup. The log line is what keeps a
// persistent leak visible instead of silent. An empty dir means the af home
// could not be resolved at all; the reap still has to run.
func hookProvisionReapUnpinning(reap func() error, dir, title string) error {
	if err := reap(); err != nil {
		return err
	}
	if dir == "" {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		log.WarningLog.Printf("hook runtime: session %q was reaped, but its pinned host-key directory %q could not be removed: %v",
			title, dir, err)
	}
	return nil
}

// restoredHookProvisionTeardown rebuilds the pin half of the teardown for a
// tombstone whose session created hook-hosts/<slug>, so a kill that outlives its
// daemon reaches the same end state a live one does (#3454).
//
// The directory is resolved per ATTEMPT rather than when the closure is
// composed, for the reason the ssh case documents at its own store: this runs
// while persisted instances are loading, and a transiently unresolvable af home
// must not be captured as a permanently broken cleanup. It resolves through
// hookProvisionSessionDir — the same helper the create path uses — so the two
// cannot come to name different directories.
func restoredHookProvisionTeardown(reap func() error, slug, title string) func() error {
	return func() error {
		dir, err := hookProvisionSessionDir(slug)
		if err != nil {
			// Nothing can be named, so nothing can be removed — but the MACHINE still
			// has to go. Reap anyway and report only the directory left behind;
			// refusing here would leak a billable host to avoid leaking a directory.
			log.WarningLog.Printf("hook runtime: cannot locate the pinned host-key directory for session %q, so a successful reap will leave it behind: %v",
				title, err)
		}
		return hookProvisionReapUnpinning(reap, dir, title)
	}
}

// provisionedBackend builds the Backend a provision_cmd session is recorded as.
//
// Its IDENTITY is the HOOK's, not the sandbox's, and that is the whole point.
// Recording it as `sandbox` would persist only SandboxRuntimeCleanupData, so
// archive/restore would route to sandboxRuntime and demand the unrelated global
// `sandbox_ssh` instead of re-running provision_cmd — and a kill tombstone
// restored after a daemon crash would carry no delete_cmd, leaking the machine
// this hook provisioned.
//
// Split out so a test drives the real constructor rather than a restatement of
// it: asserting on a hand-built HookBackend would pass even if provisionHost
// returned the sandbox one.
//
// sp is the sandboxProvisioner the transport was provisioned through — the
// session's account workspace, tunnel and remote directory live on it. The
// backend retains it so the reconcile sweep, the account handoff, the archive's
// credential release and the teardown all reach the same workspace the
// provision synced into (Instance.sandboxProvisioner). launch_cmd sessions
// have none — a nil sp is the unprovisioned-hook answer.
func (p *hookProvisioner) provisionedBackend(sp *sandboxProvisioner) Backend {
	cleanup := p.cleanupData()
	// The one place this claim is made, and the only path entitled to make it:
	// provisionHost reaches here solely after hookProvisionKnownHosts wrote the
	// pin, so a record built by this constructor genuinely owns hook-hosts/<slug>
	// and its restored teardown may drop it (#3454).
	//
	// Deliberately NOT set inside cleanupData(): that helper is shared with the
	// launch_cmd path, which pins nothing. Setting it there would make a
	// launch_cmd tombstone claim a directory it never created — and under a
	// recycled slug that claim deletes a live provision_cmd session's pin,
	// breaking the very teardown this field exists to complete.
	cleanup.HasKnownHostsDir = true
	if sp != nil {
		// The callback half of the runtime identity — the same pair the ssh and
		// sandbox backends persist (#5571 W3.6) — so the daemon's placement read
		// sees the ref this session's callback derives from, and a tombstone
		// built after a restart still carries it. Empty when no callback was
		// granted; the mint's refusal is what the row reports then.
		cleanup.CallbackRef = sp.callbackRef
		cleanup.CallbackReverse = sp.callbackReverse()
	}
	return &HookBackend{
		// The command the agent-server af started on the provisioned host was
		// bound to launch (#5108) — recorded as runtime evidence when the
		// launch RPC returns.
		remoteAgentBackend: remoteAgentBackend{resolvedProgram: p.environmentProgram()},
		provisioner:        p,
		cleanup:            cleanup,
		sandbox:            sp,
	}
}

// runProvisionCmd invokes provision_cmd with the same flags launch_cmd receives
// and parses its one-record stdout.
func (p *hookProvisioner) runProvisionCmd() (*hookProvisionRecord, error) {
	// The SAME flags launch_cmd receives, because the contract says so — a
	// provisioner that sizes a machine from --program, or delivers approved values
	// named by --session-env, gets incomplete metadata otherwise.
	args := []string{"--name", p.slug, "--title", p.spec.Title, "--repo", p.spec.CloneURL}
	if branch := strings.TrimSpace(p.spec.RestoreBranch); branch != "" {
		args = append(args, "--branch", branch)
	}
	if prog := strings.TrimSpace(p.environmentProgram()); prog != "" {
		args = append(args, "--program", prog, "--program-resolved")
	}
	for _, name := range p.spec.SessionEnvPassthrough {
		args = append(args, "--session-env", name)
	}
	out, cmd, err := runHookScriptWithResolvedEnvironment(hookLaunchTimeout, true, p.hooks.ProvisionCmd,
		p.environmentAgent(), p.authSelectors, p.spec.SessionEnvPassthrough, p.spec.InjectedEnv, args...)
	p.launchStarted = cmd != nil && cmd.Process != nil
	p.launchPgid = 0
	if p.launchStarted {
		p.launchPgid = cmd.Process.Pid
	}
	if err != nil {
		return nil, fmt.Errorf("provision_cmd failed (%s): %w%s", p.hooks.ProvisionCmd, err, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}
	// provision_cmd has EXITED 0. The stdout contract is parsed next, and the
	// spend of the group id is deferred to the success branch below for a reason
	// tied to the parse's own timing.
	//
	// Everything AFTER the parse — cloning, streaming the binary, starting the
	// server — can take minutes, and a pgid the kernel has reclaimed may be
	// reissued to an unrelated process in that window. So the group id is spent
	// before that phase begins: a later transport failure must never SIGKILL a
	// group this script no longer owns.
	//
	// But the PARSE ITSELF returns within milliseconds of the script exiting, so
	// the pgid is maximally fresh on every stdout-contract-violation branch —
	// exactly the freshness quiesceLaunchGroup requires ("only on the failure of
	// a launch that has just returned"). A provision_cmd that exits 0 with
	// unparseable stdout while a backgrounded child is still provisioning must
	// let provisionHostOrReap quiesce that child before delete_cmd runs, or the
	// orphan finishes creating the resource after a reap that reported success
	// on a slug it could not find — the silent-orphan harm quiesceLaunchGroup's
	// own comment says it exists to prevent (#2440/#1955). Spending the id before
	// the parse would leave that quiesce a no-op on every parse-failure return.
	//
	// The launch path keeps the pgid set through its own stdout parse for the
	// same reason (see launch in backend_hook_backend.go); this matches it.
	record, sawJSON, violation := parseHookProvisionRecord(string(out.Stdout))
	if record != nil {
		// Success: spend the pgid before the minutes-long transport phase begins,
		// so a later failure there can never signal a recycled group.
		p.launchPgid = 0
		return record, nil
	}
	if violation != nil {
		return nil, fmt.Errorf("provision_cmd (%s) printed something other than its host record on stdout: %s\n"+
			"stdout carries the {\"host\",\"host_key\"} JSON and nothing else. Redirect every other writer off it — "+
			"send progress to stderr — see docs/remote-hooks.md%s",
			p.hooks.ProvisionCmd, hookStdoutExcerpt(out.DiagnosticSlice(violation.offending), out.injected), hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}
	if !sawJSON {
		return nil, fmt.Errorf("provision_cmd (%s) exited 0 but printed no host record on stdout "+
			"(see docs/remote-hooks.md for the recipe)%s", p.hooks.ProvisionCmd, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
	}
	return nil, fmt.Errorf("provision_cmd (%s) exited 0 and printed JSON on stdout, but it is not a host record; "+
		"it must be {\"host\":\"…\",\"host_key\":\"ssh-… AAAA…\"} with both non-empty (optional \"user\", \"port\"). "+
		"host_key is REQUIRED: af pins it for this session so a machine created seconds ago can be VERIFIED rather "+
		"than trusted on sight — read it from your provider's console output or guest attributes, or inject one via "+
		"cloud-init before first boot%s", p.hooks.ProvisionCmd, hookOutputSuffix(out.CombinedDiagnostic(), out.injected))
}

// HookHostsRoot is the af-home subdirectory holding the per-session pinned
// host-key directories, and HookHostsPinFileName is the single file each of them
// holds.
//
// Exported because a consumer outside this package has to name the same two
// things: `af doctor` collects the directories no session owns any more (#3560),
// and it can only remove a directory it has PROVEN af wrote. #3454's lesson was
// that two paths naming one directory drift apart — that drift WAS the bug — so
// there is one spelling of each and everybody reads it from here.
const (
	HookHostsRoot        = "hook-hosts"
	HookHostsPinFileName = "known_hosts"
)

// hookProvisionSessionDir is where this session's pinned known_hosts lives: under
// the af home, never the repo, since it is machine state rather than project
// state.
func hookProvisionSessionDir(slug string) (string, error) {
	base, err := config.GetConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve the af home for the per-session host-key store: %w", err)
	}
	return filepath.Join(base, HookHostsRoot, slug), nil
}
