package session

import (
	"errors"
	"fmt"
)

// resolveBackendKind decides which runtime a new session uses, in precedence
// order: an explicit --backend flag (opts.Backend) wins; then the legacy
// ForceRemote hook selector; otherwise the repo's `backend` config key, which
// defaults to local.
//
// On the DEFAULT (no explicit selection) path a path that is not a git repo, or
// a repo with no in-repo config or no `backend` key, resolves to local. A repo
// whose config exists but cannot be resolved FAILS the create with that error
// (#5801): the backend is undeterminable, and guessing local would run the agent
// somewhere other than the isolation the repo chose.
func resolveBackendKind(opts InstanceOptions, absPath string) (BackendKind, error) {
	if opts.Host != "" {
		// A host pick is an ssh placement. An explicit backend that is not ssh
		// contradicts it; refuse rather than guess which was meant.
		if opts.Backend != "" && opts.Backend != BackendSSH {
			return "", fmt.Errorf("--host %q places a session on a listed host over ssh, which contradicts --backend %s; drop one of them", opts.Host, opts.Backend)
		}
		return BackendSSH, nil
	}
	if opts.Backend != "" {
		return ParseBackendKind(string(opts.Backend))
	}
	if opts.ForceRemote {
		return BackendHook, nil
	}
	// The create path's first launch-class resolve, so it shares the launch's
	// absent/unknown split (resolveProjectConfig) and its retry budget:
	//   - Not a git repo: there is no in-repo config to read, so local as ever.
	//   - A repo whose config EXISTS but cannot be resolved (a TOML syntax error
	//     anywhere in it, an invalid value) has an undeterminable backend.
	//     Falling back to local would run an agent the repo isolated
	//     (docker/ssh) on the daemon host with no error, so refuse with the
	//     config error (#5801).
	//   - A config that could not be READ — the probe went unanswered, most
	//     often on a loaded machine — is the same refusal for the same reason,
	//     but its remedy is to retry, not to fix a config that is fine (#7077).
	cfg, err := resolveProjectConfig(absPath, runtimeProjectConfig())
	if err != nil {
		if isProjectConfigUnknown(err) {
			return "", fmt.Errorf("cannot determine the backend for %s, and creating the session on the local machine instead could bypass the isolation the repo asks for: %w", absPath, err)
		}
		return "", fmt.Errorf("cannot determine the backend for %s: its configuration could not be resolved, and creating the session on the local machine instead could bypass the isolation the repo asks for — fix the config and retry: %w", absPath, err)
	}
	if cfg == nil {
		return BackendLocal, nil
	}
	return ParseBackendKind(cfg.Backend)
}

// resolveBackendKindForInstance is the launch-time entry point for the backend
// kind decision. When the daemon threaded its admission-time resolution through
// opts.ResolvedBackendKind, that single answer is reused verbatim instead of
// re-reading the in-repo config, so admission's namespace decisions (the hook-
// slug reservation, the in-place refusal, the archived rename) and NewInstance's
// launch gates share one resolution and cannot drift on a config change that
// lands between them — the exact window widened by the repo start-lock wait
// behind a sibling create's provisioning. Otherwise the kind is resolved from
// the in-repo config as before, which every non-daemon caller and direct test
// constructor relies on.
func resolveBackendKindForInstance(opts InstanceOptions, absPath string) (BackendKind, error) {
	if opts.ResolvedBackendKind != nil {
		return *opts.ResolvedBackendKind, nil
	}
	return resolveBackendKind(opts, absPath)
}

// ErrInPlaceRemoteBackend marks the refusal of an in-place create whose session
// would not run on this machine. An in-place session attaches the agent to the
// repo's OWN working tree; a docker/ssh/hook session works in a sandbox clone
// and has no local worktree at all, so the two requests cannot both be honored.
//
// A sentinel rather than a bare message because the surfaces that offer in-place
// (the CLI's --here, the daemon's create RPC, the root agent) need to tell this
// refusal apart from the provisioning-config errors it used to hide behind.
var ErrInPlaceRemoteBackend = errors.New("an in-place session cannot run on a non-local backend")

// InPlaceBackendConflict reports the in-place/remote contradiction for a create
// with these options against absPath, or nil when there is none. NewInstance
// enforces it, so an ordinary caller never needs this.
//
// It is exported for callers that MUTATE state before reaching NewInstance. The
// daemon's reserveCreate is the one that matters: for an explicit title held
// only by an archived session it renames that session — relocating its worktree
// and rewriting its durable record — and only later builds the instance. A
// refusal raised at NewInstance would therefore land after an irreversible
// rename done for a create that could never have succeeded, which is exactly the
// state reserveCreate promises never to leave behind (#2127, #2415). Asking the
// same question ahead of the mutation is what keeps that promise, and asking it
// through THIS function is what keeps the two answers from drifting.
//
// Judged on the RESOLVED kind, not on opts.Backend (#2778). An empty
// opts.Backend does not mean local — it means "resolve from the repo's `backend`
// key" — so a flag-only test waves a repo-configured docker/ssh/hook create
// straight through with InPlace still set. In a half-configured repo that
// surfaces as a provisioning-config error naming nothing about in-place; in a
// fully configured one it SUCCEEDS, and the session's record claims the user's
// working tree while its agent runs in a sandbox clone that cannot see it.
//
// Resolving here mirrors LocalPrereqsRequired (#2592) for the same reason: a
// check that reimplements the backend precedence rules drifts from them.
//
// A kind that will not RESOLVE yields nil. That is not a local create and not a
// remote one — it is an unusable `backend` value, and the runtime factory
// reports it in one place. Converting it into an in-place refusal would name the
// wrong problem.
func InPlaceBackendConflict(opts InstanceOptions, absPath string) error {
	if !opts.InPlace {
		return nil
	}
	kind, err := resolveBackendKind(opts, absPath)
	if err != nil || kind == BackendLocal {
		return nil
	}
	return inPlaceBackendConflict(kind, opts)
}

// InPlaceBackendConflictForKind reports the in-place/remote contradiction for a
// pre-resolved backend kind. Callers that already resolved the kind ONCE for
// this create (and thread it through to NewInstance via ResolvedBackendKind)
// should use this rather than InPlaceBackendConflict, which re-reads the in-repo
// config from disk — the exact second independent read the kind threading exists
// to eliminate. Sharing one resolution is what keeps the daemon's admission
// verdict and NewInstance's in-place gate from drifting on a config change that
// lands between them.
//
// Nil (no conflict) for an in-place create whose resolved kind is local, and
// for a create that did not request in-place at all. A kind that could not be
// resolved never reaches this function: the daemon captures the resolution
// error at admission and refuses before the rename, so the kind passed here is
// always a successfully resolved value.
func InPlaceBackendConflictForKind(kind BackendKind, opts InstanceOptions) error {
	if !opts.InPlace || kind == BackendLocal {
		return nil
	}
	return inPlaceBackendConflict(kind, opts)
}

// inPlaceBackendConflict builds that refusal, naming both the resolved backend
// and WHERE it was selected. The source matters for the case #2778 is about: a
// user who passed no backend flag at all has nothing to correlate the error
// with unless it points at the repo's `backend` key.
func inPlaceBackendConflict(kind BackendKind, opts InstanceOptions) error {
	source := "this repo's `backend` config key"
	switch {
	case opts.Backend != "":
		source = "the requested backend"
	case opts.ForceRemote:
		source = "the remote-session request"
	}
	return fmt.Errorf("%w: %s selected the %s backend, which runs the agent in a sandbox clone with no access to this repo's working tree — create the session on the local backend, or drop the in-place request",
		ErrInPlaceRemoteBackend, source, kind)
}

// BackendKindFor reports which runtime a create with these options against
// absPath will use, WITHOUT creating anything. It is the same decision (and the
// same precedence) NewInstance makes internally.
//
// The daemon needs this before it provisions: remote hook names are a global
// namespace (the slug reaches launch_cmd/delete_cmd verbatim), so the hook-name
// checks must run for every create that will end up on the hook backend — not
// just the legacy ForceRemote selector. `--backend hook` and a repo's
// `backend = "hook"` config both reach BackendHook with ForceRemote false, and
// gating on ForceRemote alone let those creates skip the check entirely.
func BackendKindFor(opts InstanceOptions, absPath string) (BackendKind, error) {
	return resolveBackendKind(opts, absPath)
}

// LocalPrereqsRequired reports whether a create with these options against
// absPath will run its agent on THIS machine — the only case where the local
// prerequisites (tmux, the agent binary on PATH) decide whether the create can
// succeed. A docker/ssh/hook create runs tmux and the agent inside the sandbox,
// so checking the client's PATH for them refuses a session that would have
// worked (#2592).
//
// It is the ONE predicate behind that gate: the CLI's `sessions create` and
// `send-prompt --create` and the TUI's naming form all ask this rather than
// each deciding for itself which backends are local. That matters because the
// selection has precedence rules (explicit --backend, then ForceRemote, then
// the repo's `backend` key) and a surface that reimplements them drifts —
// gating on the explicit flag alone silently misses the repo-config case, which
// is the shape #2592 arrived in.
//
// The answer is THREE-valued, which is why it returns an error rather than a
// bare bool. A backend value that names nothing resolvable is neither a local
// create nor a sandbox one: the question has no answer, and neither default is
// honest. Reporting it as "local" makes the user hear about missing tmux when
// their `backend` key is the problem; reporting it as "sandbox" skips a check
// that should have run. Callers surface the error.
//
// It answers from the backend KIND rather than a provisioned backend's
// Capabilities on purpose: Capabilities is per-instance, so reading it means
// having provisioned a runtime — the exact thing a pre-create gate must not do
// (#2599).
func LocalPrereqsRequired(opts InstanceOptions, absPath string) (bool, error) {
	kind, err := BackendKindFor(opts, absPath)
	if err != nil {
		return false, err
	}
	return kind == BackendLocal, nil
}
