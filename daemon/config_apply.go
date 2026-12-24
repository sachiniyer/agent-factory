package daemon

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/task"
)

// Config returns the current hot-reloadable global config (#2480). Each daemon
// operation must call this EXACTLY ONCE at its entry and thread the returned
// snapshot down: a per-use call inside one operation can straddle an ApplyConfig
// swap and observe two config generations, producing an inconsistent result (a
// branch derived from one generation, a worktree path from the next). The frozen
// startup config m.cfg is deliberately separate — it backs only the keys that do
// NOT hot-reload: branch_prefix (title-reservation helpers). The network
// listener keys used to read m.cfg too; #2480 PR2 made them
// applied-live (livePosture per request; network.listen_addr/network.preview_listen_addr rebind in
// place), so they no longer do.
func (m *Manager) Config() *config.Config {
	if p := m.live.Load(); p != nil {
		return p.cfg
	}
	// A manager built directly as &Manager{cfg: …} (some tests, and any path that
	// skips newManagerShellForDaemon) never seeds live; fall back to the frozen
	// startup config so Config() is never nil.
	return m.cfg
}

// livePosturePublication is what m.live carries: the applied-live config and
// the #5183 upgrade-probation token floor as ONE atomic value. The apply
// sequence is three ordered writes — arm the floor, publish the new config,
// disarm the floor once the socket settled — and a request that read cfg and
// floor as separate atomics could straddle them into a pair that never
// coexisted (tokenless config + cleared floor → admitted unauthenticated on a
// socket both neighboring snapshots gated). Publishing the pair makes every
// observed (cfg, floor) a real instantaneous state.
type livePosturePublication struct {
	cfg          *config.Config
	tokenFloored bool
}

// authPosturePair is the control listener's per-request read: config and
// probation floor in ONE load — the pairing livePosturePublication exists to
// keep un-splittable. It sits on Manager rather than webListeners so Ping can
// read it during warm-up, while startHTTPServer is still writing
// m.webListeners.
func (m *Manager) authPosturePair() (*config.Config, bool) {
	if p := m.live.Load(); p != nil {
		return p.cfg, p.tokenFloored
	}
	return m.cfg, false
}

// tokenFloorArmed reports whether the probation floor currently demands the
// bearer token. Sourced from the same publication the gate reads, so a caller
// (Ping, the apply-exposure notice) can never observe a floor that has
// already been disarmed under a stale config, or vice versa.
func (m *Manager) tokenFloorArmed() bool {
	_, floored := m.authPosturePair()
	return floored
}

// servedPosture is the posture the control gate is enforcing right now: the
// live config with the probation floor overlaid — what livePosture.current
// reads for an unfrozen generation. retireWebBeforePostureSwap captures THIS
// as postureBeforeSwap, not the raw config: under the floor the raw config
// reads tokenless, so an apply that will disarm it (a tokenless → tokenless
// write whose socket left the network) would not register as a relaxation,
// and a floored network generation still draining from an earlier rebind
// would fall to the unfloored live read the moment reconcile disarms (#5183
// review). Judged against the served posture the disarm is the relaxation it
// is, and the kind freeze pins those generations onto the floored config.
func (m *Manager) servedPosture() *config.Config {
	cfg, floored := m.authPosturePair()
	if floored {
		return withProbationTokenFloor(cfg)
	}
	return cfg
}

// storeLivePosture publishes a new applied-live config, carrying the floor
// forward unchanged. Writers are serialized — the apply path under
// configApplyMu, startup before serving — so the Load→Store carry cannot lose
// a concurrent floor write; pre-swap arms and reconcile disarms happen on the
// same serialized apply goroutine.
func (m *Manager) storeLivePosture(cfg *config.Config) {
	m.live.Store(&livePosturePublication{cfg: cfg, tokenFloored: m.tokenFloorArmed()})
}

// setTokenFloor republishes the current config with the floor flag flipped —
// the arm (pre-swap) and disarm (reconcile, post-settle) halves of the apply
// sequence. Each write is a complete pair, so no reader can observe the flag
// apart from the config it was decided under.
func (m *Manager) setTokenFloor(armed bool) {
	m.live.Store(&livePosturePublication{cfg: m.Config(), tokenFloored: armed})
}

// ApplyConfigResult reports the outcome of an in-place config apply (#2480), so a
// save surface can tell the user what took effect instead of telling them to
// restart.
type ApplyConfigResult struct {
	// Applied names the changed keys that took effect live — no restart, no
	// session loss.
	Applied []string
	// Pending names changed keys this daemon build reads only at startup, so they
	// take effect on the next daemon start: branch_prefix (read from the FROZEN
	// startup config in the title-reservation helpers) and the other
	// EffectNextDaemonStart keys.
	Pending []string
	// Warnings are operator/user-facing notices produced while applying (#2480 PR2):
	// the tokenless-network exposure notice (fired only under the explicit opt-in
	// since #5137 — the refused posture reports its own reason on the same
	// channel), the listener-refusal reason itself, and a listener rebind failure
	// (bind-new-before-close kept the OLD listener serving, so the requested
	// network.listen_addr / network.preview_listen_addr did NOT take effect). A save
	// surface shows these so the user learns when a socket key did not apply.
	Warnings []string
	// FailedListenerKeys names the socket keys (network.listen_addr / network.preview_listen_addr)
	// whose live rebind failed, and network.tab_origin_ports when no port of a
	// newly saved pool can be bound, so a save surface can word THAT key's notice as
	// deferred rather than falsely "applied". The auth/CORS keys never appear here —
	// they are live-read and cannot fail to apply.
	FailedListenerKeys []string
	// Digest identifies the config.toml bytes THIS apply loaded (#4247). A save
	// that then compares it against the digest of what it wrote learns whether
	// the daemon adopted its file or one a competing writer — another client, or
	// a hand-edit — left there in between. The file lock inside the writer is
	// released before this load runs, so that gap is real.
	//
	// It is deliberately NOT on ApplyConfigResponse: this comparison happens
	// inside one daemon process, in the SetConfigValue handler, so it needs no
	// wire field — and config.ConfigDigest could not be one anyway, by
	// construction. A load that did not reach the canonical config.toml read
	// leaves this unknown, which confirms nothing.
	Digest config.ConfigDigest
}

// keyDiff maps every config key the daemon reads to a predicate reporting whether
// it CHANGED between two configs. Which bucket a changed key lands in — Applied
// (live now) versus Pending (next daemon start) — is NOT decided here: it is
// config.KeyEffectClass, the single source of truth the save-surface notice reads
// too (config/effect.go). So a key cannot be bucketed one way for the daemon and
// described another way to the user. Client-only keys (update_channel, keys, …)
// are absent because the daemon never reads them; their notice is class-driven.
var keyDiff = map[string]func(a, b *config.Config) bool{
	// EffectAppliedLive keys.
	"default_program":   func(a, b *config.Config) bool { return a.DefaultProgram != b.DefaultProgram },
	"program_overrides": func(a, b *config.Config) bool { return !reflect.DeepEqual(a.ProgramOverrides, b.ProgramOverrides) },
	"default_accounts":  func(a, b *config.Config) bool { return !reflect.DeepEqual(a.DefaultAccounts, b.DefaultAccounts) },
	"session_env_passthrough": func(a, b *config.Config) bool {
		return !reflect.DeepEqual(a.SessionEnvPassthrough, b.SessionEnvPassthrough)
	},
	// The injected-env table (#8236) resolves at each off-box provision from
	// the live config, so a save is in force for the next session create —
	// applied live (config/effect.go classifies it EffectAppliedLive).
	"remote_env": func(a, b *config.Config) bool {
		return !reflect.DeepEqual(a.RemoteEnv, b.RemoteEnv)
	},
	"on_archive_command": func(a, b *config.Config) bool { return a.OnArchiveCommand != b.OnArchiveCommand },
	"move_cmd":           func(a, b *config.Config) bool { return a.MoveCmd != b.MoveCmd },
	"archive_cleanup_command": func(a, b *config.Config) bool {
		return a.ArchiveCleanupCommand != b.ArchiveCleanupCommand
	},
	"archive_cleanup_after": func(a, b *config.Config) bool { return a.ArchiveCleanupAfter != b.ArchiveCleanupAfter },
	"sandbox_agent_config":  func(a, b *config.Config) bool { return !reflect.DeepEqual(a.SandboxAgentConfig, b.SandboxAgentConfig) },
	"worktree_root":         func(a, b *config.Config) bool { return a.WorktreeRoot != b.WorktreeRoot },
	"projects_root":         func(a, b *config.Config) bool { return a.ProjectsRoot != b.ProjectsRoot },
	"vscode_server_binary":  func(a, b *config.Config) bool { return a.VSCodeServerBinary != b.VSCodeServerBinary },
	"daemon_poll_interval":  func(a, b *config.Config) bool { return a.DaemonPollInterval != b.DaemonPollInterval },
	"log_max_size_mb":       func(a, b *config.Config) bool { return a.LogMaxSizeMB != b.LogMaxSizeMB },
	"log_max_backups":       func(a, b *config.Config) bool { return a.LogMaxBackups != b.LogMaxBackups },
	"limit_auto_resume":     func(a, b *config.Config) bool { return a.LimitAutoResume != b.LimitAutoResume },
	"limit_account_candidates": func(a, b *config.Config) bool {
		return !reflect.DeepEqual(a.LimitAccountCandidates, b.LimitAccountCandidates)
	},
	"limit_retry_interval":           func(a, b *config.Config) bool { return a.LimitRetryInterval != b.LimitRetryInterval },
	"limit_patterns":                 func(a, b *config.Config) bool { return !reflect.DeepEqual(a.LimitPatterns, b.LimitPatterns) },
	"global_agent_skills":            func(a, b *config.Config) bool { return a.GlobalAgentSkills != b.GlobalAgentSkills },
	"docker.mount_agent_credentials": func(a, b *config.Config) bool { return a.DockerMountAgentCredentials != b.DockerMountAgentCredentials },
	"ssh.host_key_verification":      func(a, b *config.Config) bool { return a.SSHHostKeyVerification != b.SSHHostKeyVerification },
	"sandbox.ssh":                    func(a, b *config.Config) bool { return a.SandboxSSH != b.SandboxSSH },
	"sandbox.binary":                 func(a, b *config.Config) bool { return a.SandboxBinary != b.SandboxBinary },
	"sandbox.push_credentials":       func(a, b *config.Config) bool { return a.SandboxPushCredentials != b.SandboxPushCredentials },
	"hosts":                          func(a, b *config.Config) bool { return !reflect.DeepEqual(a.Hosts, b.Hosts) },
	"default_host":                   func(a, b *config.Config) bool { return a.DefaultHost != b.DefaultHost },
	"default_backend":                func(a, b *config.Config) bool { return a.DefaultBackend != b.DefaultBackend },
	// Network listener keys — applied-live since #2480 PR2: the auth/CORS keys are
	// read per request (livePosture); network.listen_addr / network.preview_listen_addr rebind the
	// socket in place (webListeners.reconcile, below in ApplyConfig).
	"network.listen_addr":            func(a, b *config.Config) bool { return a.ListenAddr != b.ListenAddr },
	"network.preview_listen_addr":    func(a, b *config.Config) bool { return a.PreviewListenAddr != b.PreviewListenAddr },
	"network.tab_origin_ports":       func(a, b *config.Config) bool { return a.TabOriginPorts != b.TabOriginPorts },
	"network.require_token":          func(a, b *config.Config) bool { return a.RequireToken != b.RequireToken },
	"network.require_loopback_token": func(a, b *config.Config) bool { return a.RequireLoopbackToken != b.RequireLoopbackToken },
	"network.cors_allowed_origins":   func(a, b *config.Config) bool { return !reflect.DeepEqual(a.CORSAllowedOrigins, b.CORSAllowedOrigins) },
	"network.allowed_hosts":          func(a, b *config.Config) bool { return !reflect.DeepEqual(a.AllowedHosts, b.AllowedHosts) },
	// The #5137 opt-in flips the listener refusal posture, which reconcile
	// evaluates on every apply — it can bind a refused listener or retire a
	// serving one with no address change, so it applies live.
	"network.allow_unauthenticated_network": func(a, b *config.Config) bool {
		return a.AllowUnauthenticatedNetwork != b.AllowUnauthenticatedNetwork
	},
	// Read at the moment an upgrade activates (update_driver.go), from the live
	// config ApplyConfig swaps, so a save is in force for the next upgrade attempt
	// with nothing to restart (config/effect.go classifies it EffectAppliedLive).
	"upgrade_clear_unverifiable_artifacts": func(a, b *config.Config) bool {
		return a.UpgradeClearUnverifiableArtifacts != b.UpgradeClearUnverifiableArtifacts
	},
	// The account-handoff engine (#6776) reads the table live (#7044): the
	// accountHandoffDiscovery call at the end of ApplyConfig recomputes the
	// off↔shadow gate from the config this apply just swapped in, and every
	// engine pass re-resolves each session's config against m.Config(), so a
	// changed value is applied, not pending.
	"account_handoff": func(a, b *config.Config) bool {
		return !reflect.DeepEqual(a.AccountHandoff, b.AccountHandoff)
	},
	// hook_credentials is consulted at three live moments: the create path
	// checks the resolved value before a hook session is staged with an
	// account (refuseAgentCredentialedHookCreate), hookAccountSendLicence
	// re-reads the project's config on every account send, and the
	// push-credential gate re-resolves it on every credential request (#5571
	// hook slices). None caches a copy, so a changed table is applied —
	// EffectAppliedLive (config/effect.go).
	"hook_credentials": func(a, b *config.Config) bool {
		return !reflect.DeepEqual(a.HookCredentials, b.HookCredentials)
	},
	// EffectNextDaemonStart keys — read once at startup.
	"branch_prefix": func(a, b *config.Config) bool { return a.BranchPrefix != b.BranchPrefix },
	// The watcher supervisor snapshots this cap when the daemon constructs it
	// (daemon.go) and is not rebuilt by ApplyConfig, so a change waits for the next
	// daemon start (config/effect.go classifies it EffectNextDaemonStart).
	"watcher_events_per_minute": func(a, b *config.Config) bool { return a.WatcherEventsPerMinute != b.WatcherEventsPerMinute },
	// debug_pprof: the pprof mount is decided when startHTTPServer builds the unix
	// listener's handler, so a change is reported pending rather than applied.
	"debug_pprof": func(a, b *config.Config) bool { return a.DebugPprof != b.DebugPprof },
	// GetConfig re-reads config.toml on every RPC, so a [web] save is what the
	// running daemon serves on the next read — applied live in the only sense the
	// key has (#5500).
	"web": func(a, b *config.Config) bool { return a.Web != b.Web },
}

// ApplyConfig re-reads the global config from disk and applies it to the running
// daemon in place (#2480): it swaps the live config so per-op keys pick it up at
// their next op entry, and re-arms the subsystems that snapshot config. It never
// restarts the daemon and never touches a running session. Keys the daemon
// cannot yet hot-apply are reported as Pending, not silently dropped.
//
// NOTE: the config was already written to disk by the caller (a save surface).
// ApplyConfig only makes the running daemon reflect it.
// withoutKeys returns keys minus drop, preserving order. Small n (at most the two
// listener keys), so a linear scan beats building a set.
func withoutKeys(keys, drop []string) []string {
	if len(drop) == 0 {
		return keys
	}
	kept := keys[:0]
	for _, k := range keys {
		remove := false
		for _, d := range drop {
			if k == d {
				remove = true
				break
			}
		}
		if !remove {
			kept = append(kept, k)
		}
	}
	return kept
}

func (m *Manager) ApplyConfig() (ApplyConfigResult, error) {
	m.configApplyMu.Lock()
	defer m.configApplyMu.Unlock()

	newCfg, loadedDigest, err := config.LoadConfigWithDigest()
	if err != nil {
		return ApplyConfigResult{}, fmt.Errorf("reload config: %w", err)
	}
	old := m.Config()

	// Bucket every changed key by its effect class (config.KeyEffectClass, the same
	// source the save-surface notice reads). Sorted so the reported order is stable
	// across map iterations.
	result := ApplyConfigResult{Digest: loadedDigest}
	for key, changed := range keyDiff {
		if !changed(old, newCfg) {
			continue
		}
		switch config.KeyEffectClass(key) {
		case config.EffectAppliedLive:
			result.Applied = append(result.Applied, key)
		case config.EffectNextDaemonStart:
			result.Pending = append(result.Pending, key)
		}
	}
	sort.Strings(result.Applied)
	sort.Strings(result.Pending)

	// Capture the serving address BEFORE the swap and the refusal guard below,
	// so the exposure transition check after reconcile uses the posture this
	// apply STARTED from. If a prior rebind failed, old.ListenAddr already
	// carries the (failed) requested address while the socket still serves the
	// previously bound one — using it for wasExposed would compute false even
	// though the daemon has been exposed throughout, causing the transition
	// gate (!wasExposed) to fire on every subsequent unrelated save.
	//
	// When listener machinery exists, always use the kernel-resolved bound
	// address (even "" when the listener is absent — initial bind failed or an
	// unexpected Serve exit cleared webBoundAddr). Preserving "" here prevents
	// old.ListenAddr (a tokenless non-loopback requested address) from being
	// treated as "serving" when no listener is actually accepting: a later
	// apply that successfully restores the listener would then see
	// wasExposed=true and suppress the exposure notice for the transition from
	// no listener to an exposed one. Reserve the old.ListenAddr fallback for
	// managers with no webListeners at all. The same pre-apply capture is
	// needed for the preview listener's exposure transition (below): when a
	// prior preview rebind failed, old.PreviewListenAddr carries the
	// never-bound requested address while the socket still serves the
	// previously bound one, so wasPreviewExposed must be computed from the
	// kernel-resolved bound address, not the requested one.
	//
	// The refusal reason the listener already carries is likewise captured
	// pre-apply so the warning below is transition-gated: a refused posture
	// that stays refused across an unrelated save does not re-emit it.
	preReconcileServingAddr := old.ListenAddr
	preReconcilePreviewAddr := old.PreviewListenAddr
	preReconcileRefusal := ""
	// The #5183 probation token floor (upgrade-candidate window) makes the
	// EFFECTIVE token demand stricter than either config generation says: a
	// candidate keeping a journaled socket bound answers 401 even under a
	// tokenless apply. wasExposed must read the pre-apply floor —
	// retireWebBeforePostureSwap itself may arm it — and servingExposed the
	// post-reconcile one, so the notice's transition test tracks real exposure
	// rather than the file.
	preReconcileFloored := false
	if m.webListeners != nil {
		preReconcileServingAddr = m.ListenerAddress("network.listen_addr")
		preReconcilePreviewAddr = m.ListenerAddress("network.preview_listen_addr")
		preReconcileFloored = m.tokenFloorArmed()
		if m.lifecycle != nil {
			preReconcileRefusal = m.lifecycle.snapshot().listeners.TCPRefusalReason
		}
		// #5137 ordering: the auth keys are live-posture, so the swap below
		// relaxes the per-request gate on any still-bound socket the moment it
		// lands — while reconcile, which owns the refusal bookkeeping, runs
		// afterward. Enforce the refused posture FIRST so no socket can serve
		// the full control API unauthenticated even for the span of this
		// apply, including a retained socket whose earlier failed rebind left
		// it answering on a network address the file no longer names.
		m.webListeners.retireWebBeforePostureSwap(newCfg)
	}

	// Swap the live config: per-op keys (default_program, session_env_passthrough,
	// limit_auto_resume, limit_retry_interval, …) read it at their next op entry.
	// branch_prefix rides along in the swapped config, but its runtime consumers
	// read frozen m.cfg so an unrelated apply cannot advance that generation behind
	// the next-start notice.
	m.mu.Lock()
	m.storeLivePosture(newCfg)
	m.mu.Unlock()

	// limit_patterns snapshots at construction, so the swap alone would be a silent
	// no-op — rebuild the detector in place.
	det := task.NewLimitDetector(newCfg.LimitPatterns)
	m.limitDetector.Store(&det)

	// vscode_server_binary: the supervisor closure reads Config(), so the swap
	// above already reaches new spawns.

	// daemon_poll_interval: re-arm the poll ticker in place. Non-blocking; the
	// buffered channel collapses a burst of applies to one ticker reset.
	if old.DaemonPollInterval != newCfg.DaemonPollInterval {
		select {
		case m.pollReloadCh <- struct{}{}:
		default:
		}
	}
	// log_max_size_mb / log_max_backups: reconfigure the active log file in place.
	if old.LogMaxSizeMB != newCfg.LogMaxSizeMB || old.LogMaxBackups != newCfg.LogMaxBackups {
		log.ReconfigureRotation()
	}

	// Network listener keys (#2480 PR2). The auth/CORS keys already apply — their
	// handlers read the swapped live config per request, so network.require_token /
	// network.require_loopback_token / network.cors_allowed_origins take effect on the next request
	// with no action here, and DECOUPLED from any rebind (a security tightening lands
	// whether or not a socket rebind succeeds). Only a network.listen_addr / network.preview_listen_addr
	// change is a socket operation: reconcile rebinds it bind-new-before-close. A
	// rebind that fails keeps the OLD listener serving and is reported deferred with
	// the reason — never silently dropped.
	//
	// The refused posture was already enforced above —
	// retireWebBeforePostureSwap runs before the live swap so no bound socket
	// ever serves under the relaxed auth the swap publishes; reconcile's own
	// refusal branch below is the no-socket bookkeeping (and the startup path's
	// only enforcement) and is idempotent against it.
	if m.webListeners != nil {
		if failed, rerr := m.webListeners.reconcile(newCfg); rerr != nil {
			result.Warnings = append(result.Warnings, rerr.Error())
			result.FailedListenerKeys = append(result.FailedListenerKeys, failed...)
			// And take them OUT of Applied (#3030). Applied is populated by effect
			// CLASS, before the rebind is attempted, so a key that failed to bind was
			// still being reported as live — the one field an operator reads to answer
			// "did my change take effect" saying yes while the daemon serves the old
			// address.
			//
			// Reporting it in Warnings and FailedListenerKeys is not a substitute:
			// a consumer that renders Applied is rendering a claim, and a claim that
			// contradicts the two fields beside it is worse than one that is merely
			// incomplete. Three outcomes, not two — applied, deferred to the next
			// start, and attempted-but-not-in-effect, which is what these keys are.
			result.Applied = withoutKeys(result.Applied, failed)
		}
	}
	// The tab-origin pool applies live but binds lazily, one port per tab, so a
	// port held by another process would otherwise be "applied" and fail only
	// when a tab asks for it. Name such ports now; when none can be bound, the
	// key is not in effect and is reported like a failed rebind.
	if old.TabOriginPorts != newCfg.TabOriginPorts {
		if warning, none := m.tabOriginPoolBindCheck(newCfg.TabOriginPorts); warning != "" {
			result.Warnings = append(result.Warnings, warning)
			if none {
				const key = "network.tab_origin_ports"
				result.FailedListenerKeys = append(result.FailedListenerKeys, key)
				result.Applied = withoutKeys(result.Applied, []string{key})
			}
		}
	}
	// The tokenless-network exposure notice, surfaced at SAVE time so a user who
	// makes the control API reachable without a token is told once — reachable
	// only under the explicit opt-in since #5137, when the same posture without
	// it is refused rather than warned (config/authposture.go). Emitted ONLY on the
	// transition INTO the exposed posture, not on every apply while already
	// exposed: ListenerExposureNotice is a stateless predicate of the current
	// posture (not a transition detector), so calling it unconditionally would
	// re-append the notice on every unrelated save (e.g. default_program) while the
	// daemon holds a tokenless non-loopback bind — the warning fatigue
	// authposture.go's "at most once per daemon start" contract and the two other
	// emitters (exposureWarning per-write, the bind-time caller in
	// listener_reload.go) both exist to avoid. A daemon that STARTS exposed gets
	// this notice from the bind-time caller, so gating the apply-time emitter to
	// !wasExposed drops only the spam, not the legitimate first emission.
	//
	// The notice must describe the SERVING posture — the address the daemon is
	// actually accepting on, with the live-applied require_token — not the
	// REQUESTED one. The two diverge exactly when a network.listen_addr rebind
	// FAILS (reconcile, above): config has already moved on to the requested
	// address while the daemon keeps serving on the previous bound socket, and
	// require_token applies live through a separate channel (per-request, no
	// rebind). Keying the notice on newCfg.ListenAddr there would (1) fire a
	// false-positive exposure notice when the previous listener is loopback (the
	// daemon is not exposed at all), and (2) on a genuine exposure reached by a
	// live require_token=false flip, name the un-bound requested address instead
	// of the dialable bound one the daemon is actually serving on. A naive
	// FailedListenerKeys-membership gate is no better: it would suppress (2)'s
	// notice and hide a real exposure, because require_token lands independent of
	// the listen_addr rebind. ListenerAddress returns the kernel-resolved bound
	// address (webBoundAddr, NOT webConfigAddress — the two diverge exactly on a
	// failed rebind); "" when nothing is bound, or when this manager has no
	// listener machinery at all (a unix-socket-only daemon / a test manager). In
	// that last case the requested config IS the honest posture: nothing
	// rebound, so requested and serving cannot have diverged.
	//
	// wasExposed uses preReconcileServingAddr (captured before reconcile, above)
	// rather than old.ListenAddr. When a prior rebind failed, old (= m.Config()
	// at entry) already carries the previously-requested address (which reconcile
	// failed to bind), while the socket is still serving the address bound before
	// that failure. Using old.ListenAddr for wasExposed would compute false for a
	// daemon that has been continuously exposed since the prior apply, causing the
	// transition gate to fire — and the notice to re-emit — on every subsequent
	// unrelated save.
	wasExposed := config.ListenerServesUnauthenticatedNetwork(preReconcileServingAddr,
		old.RequireToken || preReconcileFloored)
	servingAddr := newCfg.ListenAddr
	if m.webListeners != nil {
		servingAddr = m.ListenerAddress("network.listen_addr")
	}
	// The floor is part of the serving posture: an upgrade candidate holding a
	// journaled socket demands the bearer token even though newCfg says
	// tokenless, so the notice must not claim an unauthenticated service that
	// answers 401. The transition still fires the moment probation ends — a
	// later apply (or the post-adoption daemon's own bind notice) reports the
	// now-genuine exposure.
	servingExposed := config.ListenerServesUnauthenticatedNetwork(servingAddr,
		newCfg.RequireToken || m.tokenFloorArmed())
	if !wasExposed && servingExposed {
		// ListenerExposureNotice formats the address out of cfg.ListenAddr, so
		// build a throwaway config carrying the SERVING bound address: the notice
		// must name the address the daemon is actually reachable on, not the one
		// the operator merely asked for (and that may never have bound).
		serving := *newCfg
		serving.ListenAddr = servingAddr
		if notice := config.ListenerExposureNotice(&serving); notice != "" {
			result.Warnings = append(result.Warnings, notice)
		}
	}

	// The #5137 refusal is the posture's other live transition: a config whose
	// non-loopback tokenless bind the daemon declines to make. It can only reach
	// here through a hand-edit (the `af config` writers refuse to leave one), so
	// the save surface that triggered this apply is exactly where the operator
	// learns the listener they configured is down — the daemon's unix socket
	// answered their apply, so the reply carrying the reason still lands. The
	// daemon log already holds it at ERROR from reconcile; this repeats it on
	// the channel the person making the change reads.
	//
	// The predicate is the lifecycle's POST-reconcile recorded refusal, not
	// ListenerBindRefusal(newCfg): reconcile is the authority on whether the
	// posture actually refused — refusing is not a bind attempt, so the file
	// predicate alone cannot say whether the socket was declined, and the
	// upgrade-probation carry (#5183) deliberately keeps a refused-FILE socket
	// bound under the token floor for the supervisor's TCPBound check. Judging
	// the file there would warn "refused" on every apply during the journal
	// window for a listener that is in fact bound and token-gated, and re-warn
	// on every unrelated apply that leaves the posture refused.
	// Transition-gated on the recorded reason (pre- vs post-reconcile): a
	// posture that stays refused across an unrelated save does not re-warn,
	// matching the exposure notice's own at-most-once contract — and a NEW
	// refusal (a different address, or the first refusal) always fires because
	// the reason text differs.
	postReconcileRefusal := ""
	if m.lifecycle != nil {
		postReconcileRefusal = m.lifecycle.snapshot().listeners.TCPRefusalReason
	}
	if postReconcileRefusal != "" && postReconcileRefusal != preReconcileRefusal {
		result.Warnings = append(result.Warnings, postReconcileRefusal)
	}

	// The web-tab preview listener's exposure notice (#1856) — the preview analog
	// of the control-plane block above, closing the asymmetry the live-rebind path
	// introduced: ApplyConfigResult.Warnings is the channel every config-save surface
	// (CLI / TUI / web toast) renders, and the control-plane block was the only one
	// routed onto it. A live save that transitions network.preview_listen_addr from
	// unset/loopback INTO a network-routable bind rebinds the preview listener (the
	// one bind path above) but produced NO warning on the save surface — the parallel
	// PreviewListenerExposureNotice reached only the daemon log via bindPreviewLocked,
	// which no save-surface client reads. So the operator was told about one exposure
	// and not the other.
	//
	// PreviewListenerExposureNotice does NOT gate on network.require_token — the
	// preview origin never serves the daemon control plane, and each tab's own
	// hostname is its credential, so the control listener's token posture says
	// nothing about who may read a preview (see config/authposture.go). The one
	// question is whether the SERVING preview bind is reachable from the network,
	// i.e. non-empty and non-loopback. That is the SAME condition
	// PreviewListenerExposureNotice gates on, inlined here as the predicate authority
	// so the transition decision and the notice text cannot drift apart.
	//
	// The transition is gated the same way as the control plane
	// (!wasPreviewExposed && servingPreviewExposed) so an ALREADY network-bound
	// preview does not re-emit on every unrelated save (the warning-fatigue contract
	// the control-plane "at most once per daemon start" discipline and the per-write
	// exposureWarning emitter both enforce). The residual gap that gate opens — an
	// operator on an already-preview-exposed daemon moving the bind between two
	// non-loopback addresses — is closed by exposureWarning firing on every exposed
	// network.preview_listen_addr WRITE (config/configset.go), matching the
	// control-plane "warn on every exposed write of the changed key" semantic.
	//
	// The notice describes the SERVING posture (m.ListenerAddress, the
	// kernel-resolved bound address), not the REQUESTED one, for the same reason as
	// the control plane: a failed rebind leaves the old preview listener serving
	// while config has already moved to the address that never bound. Keying on the
	// requested posture would (1) fire a false-positive notice when the still-serving
	// preview is loopback (not exposed), and (2) name an un-bound requested address on
	// a genuine transition reached only by a successful bind. preReconcilePreviewAddr
	// is captured before reconcile for the same reason preReconcileServingAddr is:
	// old.PreviewListenAddr after a prior failed rebind carries the requested address
	// that never bound, not the one still serving.
	wasPreviewExposed := preReconcilePreviewAddr != "" && !config.IsLoopbackListenAddr(preReconcilePreviewAddr)
	servingPreviewAddr := newCfg.PreviewListenAddr
	if m.webListeners != nil {
		servingPreviewAddr = m.ListenerAddress("network.preview_listen_addr")
	}
	servingPreviewExposed := servingPreviewAddr != "" && !config.IsLoopbackListenAddr(servingPreviewAddr)
	if !wasPreviewExposed && servingPreviewExposed {
		// PreviewListenerExposureNotice formats the address out of
		// cfg.PreviewListenAddr, so build a throwaway config carrying the SERVING
		// bound address — the notice must name the address the daemon is actually
		// reachable on, not the one the operator merely asked for (and that may
		// never have bound).
		serving := *newCfg
		serving.PreviewListenAddr = servingPreviewAddr
		if notice := config.PreviewListenerExposureNotice(&serving); notice != "" {
			result.Warnings = append(result.Warnings, notice)
		}
	}

	// Account-handoff discovery (#6817): a project-level [account_handoff]
	// opt-in is picked up HERE — on config apply — or at daemon start, never
	// on a ticker. Runs after the swap so ResolveConfig… sees the new global.
	accountHandoffDiscovery(m)

	return result, nil
}
