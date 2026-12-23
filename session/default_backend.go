package session

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
)

// BackendChoice is the backend a create resolves to and why (#5571 W10.6).
// Source is the user-facing reason every surface shows beside the default;
// Note is set only when the repo's checked-in `backend` overrode a
// default_backend the user configured, so the create can say so.
type BackendChoice struct {
	Kind   BackendKind
	Source string
	Note   string
}

// BuiltinBackendSource is BackendChoice.Source when nothing chose the backend:
// no --backend, no repo `backend` key and no default_backend. Pickers show
// master's plain label for it rather than naming a source nobody set.
const BuiltinBackendSource = "built-in default"

// ErrDefaultBackendUnusable marks a create refused because the configured
// default_backend cannot run in this project. Callers that classify the
// default (ListBackends) tell it apart from a bad in-repo `backend`.
var ErrDefaultBackendUnusable = errors.New("default_backend cannot be used here")

// ResolveBackendChoice is resolveBackendKind with its reason, for the surfaces
// that show which backend a new session will get and why.
func ResolveBackendChoice(opts InstanceOptions, absPath string) (BackendChoice, error) {
	return resolveBackendChoice(opts, absPath)
}

// configuredBackendChoice applies the config half of the precedence, below any
// explicit selection: the repo's checked-in `backend` when the file sets it,
// then default_backend (personal project over global), then local.
// ignoreDefault is set for task-started creates, which never follow
// default_backend so that adding the key cannot move an existing task.
func configuredBackendChoice(cfg *config.ResolvedConfig, ignoreDefault bool) (BackendChoice, error) {
	def := cfg.DefaultBackend
	if ignoreDefault {
		def = ""
	}
	if repoSetsBackend(cfg) {
		kind, err := ParseBackendKind(cfg.Backend)
		if err != nil {
			return BackendChoice{}, err
		}
		choice := BackendChoice{Kind: kind, Source: "this repo's `backend` key"}
		if def != "" && def != string(kind) {
			choice.Note = fmt.Sprintf("this repo's %s sets backend = %q, which overrides your default_backend = %q (%s); pass --backend %s to use your default for one session",
				backendConfigFile(cfg), cfg.Backend, def, defaultBackendOrigin(cfg), def)
		}
		return choice, nil
	}
	if def == "" {
		return BackendChoice{Kind: BackendLocal, Source: BuiltinBackendSource}, nil
	}
	origin := defaultBackendOrigin(cfg)
	kind, err := ParseBackendKind(def)
	if err == nil {
		err = BackendConfigError(kind, cfg)
	}
	if err != nil {
		return BackendChoice{}, fmt.Errorf("%w: default_backend = %q (%s): %w — fix that, point the key at a backend this project can use (`af config set default_backend local`, with --project <project> for a project value), or pass --backend for this session",
			ErrDefaultBackendUnusable, def, origin, err)
	}
	return BackendChoice{Kind: kind, Source: "default_backend (" + defaultBackendLayer(cfg) + ")"}, nil
}

// repoSetsBackend reports whether the repo's checked-in config actually sets
// `backend`, rather than the built-in local filling it in. Without provenance
// (an agent-policy snapshot) a non-local value can only have come from the repo.
func repoSetsBackend(cfg *config.ResolvedConfig) bool {
	if rv, ok := cfg.ResolvedValue("backend"); ok && rv.Winner != nil {
		return rv.Winner.Layer == config.SourceRepoShared.String()
	}
	return cfg.Backend != "" && cfg.Backend != config.BackendLocal
}

// defaultBackendLayer names the layer default_backend came from, short enough
// for a picker label: "global config" or "personal project config".
func defaultBackendLayer(cfg *config.ResolvedConfig) string {
	if rv, ok := cfg.ResolvedValue("default_backend"); ok && rv.Winner != nil {
		return rv.Winner.Layer + " config"
	}
	return "global config"
}

// defaultBackendOrigin names the layer and file default_backend came from.
func defaultBackendOrigin(cfg *config.ResolvedConfig) string {
	if rv, ok := cfg.ResolvedValue("default_backend"); ok && rv.Winner != nil && rv.Winner.Path != "" {
		return defaultBackendLayer(cfg) + " " + rv.Winner.Path
	}
	return defaultBackendLayer(cfg)
}
