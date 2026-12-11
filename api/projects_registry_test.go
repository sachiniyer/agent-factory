package api

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
)

// TestProjectsRegistryCommandsRegistered is the production-wiring regression
// for #2216's registry slice, updated for #2456's rename of `register` to `add`.
// A registry package exercised only by its own unit tests would not make stable
// project identity reachable by users; these are the actual Cobra commands wired
// into `af projects` at startup.
func TestProjectsRegistryCommandsRegistered(t *testing.T) {
	want := map[string]bool{
		"list":   false,
		"add":    false,
		"rebind": false,
	}
	for _, cmd := range ProjectsCmd.Commands() {
		if _, ok := want[cmd.Name()]; ok {
			want[cmd.Name()] = true
		}
	}
	for name, registered := range want {
		require.Truef(t, registered, "af projects %s is not wired into the production command", name)
	}
	require.Contains(t, findSubcommand(t, "add").Aliases, "register",
		"`register` must remain a working alias for `add` so preview-build users are not broken (#2456)")
}

// TestProjectsAddRoutesThroughDaemon proves `af projects add` performs the
// registration through the daemon RegisterProject RPC — the single-writer path
// (#2456), not an in-process config write — and PRINTS the returned project.
func TestProjectsAddRoutesThroughDaemon(t *testing.T) {
	restore := registerProjectViaDaemon
	registerProjectViaDaemon = func(daemon.RegisterProjectRequest) (config.Project, error) {
		return config.Project{ID: "prj_00000000000000000000000000000000", Root: "/resolved/root"}, nil
	}
	t.Cleanup(func() { registerProjectViaDaemon = restore })

	add := findSubcommand(t, "add")
	out := captureJSON(t, func() error { return add.RunE(add, []string{"/some/abs/repo"}) })

	var project config.Project
	require.NoError(t, json.Unmarshal(out, &project))
	require.Equal(t, "/resolved/root", project.Root, "the resolved project is printed back")
}

// TestProjectsAddResolvesPathAgainstClientCwd is the #2456 wrong-repo foot-gun
// regression: `af projects add` must resolve a relative path (and '~') against
// the USER's shell cwd before sending, NOT forward it raw. daemon.RegisterProject
// goes over the LOCAL control socket, and the daemon does not share the caller's
// working directory (an ad-hoc daemon inherits its spawner's cwd; a systemd one
// runs from /), so a raw '.' would register the daemon's cwd repo — the wrong
// project silently, or a confusing "not a git repository" from /. This mirrors
// what `af projects delete` already does (resolveProjectDeleteTarget).
func TestProjectsAddResolvesPathAgainstClientCwd(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "") // force a LOCAL target regardless of the ambient env
	require.False(t, apiclient.IsRemoteTarget(), "precondition: the target must read as local")

	var gotPath string
	restore := registerProjectViaDaemon
	registerProjectViaDaemon = func(req daemon.RegisterProjectRequest) (config.Project, error) {
		gotPath = req.Path
		return config.Project{ID: "prj_00000000000000000000000000000000", Root: gotPath}, nil
	}
	t.Cleanup(func() { registerProjectViaDaemon = restore })

	add := findSubcommand(t, "add")

	for _, input := range []string{".", "nested/sub", "~/somewhere"} {
		gotPath = ""
		_ = captureJSON(t, func() error { return add.RunE(add, []string{input}) })

		require.True(t, filepath.IsAbs(gotPath),
			"input %q must be forwarded as an absolute path, got %q", input, gotPath)
		require.NotContains(t, gotPath, "~", "a leading ~ must be expanded before sending, got %q", gotPath)

		want, err := config.ResolveUserPath(input)
		require.NoError(t, err)
		require.Equal(t, want, gotPath,
			"input %q must resolve against the client's cwd (or home), not be forwarded raw", input)
	}

	// The load-bearing case named in the bug report: `af projects add .` from the
	// current working directory forwards THIS directory, not "." for the daemon to
	// mis-resolve.
	cwd, err := os.Getwd()
	require.NoError(t, err)
	gotPath = ""
	_ = captureJSON(t, func() error { return add.RunE(add, []string{"."}) })
	wantCwd, err := filepath.Abs(cwd)
	require.NoError(t, err)
	require.Equal(t, wantCwd, gotPath, "`af projects add .` must register the client's cwd repo")
}

// W9.3: with a remote target the registry write reaches that daemon, so the path
// is a DAEMON-host path: sent as typed, and a caller-relative one ('.') is refused
// rather than resolved against this shell's cwd.
func TestProjectsAddSendsDaemonHostPathAsTypedWithRemoteTarget(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://remote.example:8443")
	require.True(t, apiclient.IsRemoteTarget(), "precondition: the target must read as remote")

	var gotPath string
	restore := registerProjectViaDaemon
	registerProjectViaDaemon = func(req daemon.RegisterProjectRequest) (config.Project, error) {
		gotPath = req.Path
		return config.Project{ID: "prj_00000000000000000000000000000000", Root: gotPath}, nil
	}
	t.Cleanup(func() { registerProjectViaDaemon = restore })

	add := findSubcommand(t, "add")
	_ = captureJSON(t, func() error { return add.RunE(add, []string{"~/src/alpha"}) })
	require.Equal(t, "~/src/alpha", gotPath, "sent as typed; ~ is the daemon host's home, not ours")

	gotPath = ""
	require.Error(t, add.RunE(add, []string{"."}), "a caller-relative path means nothing to the daemon")
	require.Empty(t, gotPath)
}

// TestProjectsAddSurfacesDaemonError: a daemon-side rejection (not a git repo,
// daemon warming) is surfaced to the CLI as an error, not swallowed.
func TestProjectsAddSurfacesDaemonError(t *testing.T) {
	restore := registerProjectViaDaemon
	registerProjectViaDaemon = func(daemon.RegisterProjectRequest) (config.Project, error) {
		return config.Project{}, errors.New("path is not inside a git checkout")
	}
	t.Cleanup(func() { registerProjectViaDaemon = restore })

	add := findSubcommand(t, "add")
	require.Error(t, add.RunE(add, []string{"/tmp/not-a-repo"}),
		"a daemon rejection must surface as a CLI error")
}

// TestProjectsRebindRoutesThroughDaemon proves `af projects rebind` performs the
// rebind through the daemon RebindProject RPC — the single-writer path the TUI
// and web share — not an in-process config write, and PRINTS the returned
// project.
func TestProjectsRebindRoutesThroughDaemon(t *testing.T) {
	var gotReq daemon.RebindProjectRequest
	restore := rebindProjectViaDaemon
	rebindProjectViaDaemon = func(req daemon.RebindProjectRequest) (config.Project, error) {
		gotReq = req
		return config.Project{ID: req.ID, Root: req.Path}, nil
	}
	t.Cleanup(func() { rebindProjectViaDaemon = restore })

	rebind := findSubcommand(t, "rebind")
	out := captureJSON(t, func() error {
		return rebind.RunE(rebind, []string{"prj_0123456789abcdef0123456789abcdef", "/some/abs/repo"})
	})

	require.Equal(t, "prj_0123456789abcdef0123456789abcdef", gotReq.ID,
		"the stable project id goes to the daemon verbatim")
	require.Equal(t, "/some/abs/repo", gotReq.Path)
	var project config.Project
	require.NoError(t, json.Unmarshal(out, &project))
	require.Equal(t, "/some/abs/repo", project.Root, "the rebound project is printed back")
}

// TestProjectsRebindResolvesPathAgainstClientCwd mirrors the add verb's
// contract: a relative path or '~' resolves against the USER's shell cwd before
// the request is sent — the daemon resolves what it receives against ITS own
// filesystem, so forwarding '.' raw would rebind to the daemon's cwd.
func TestProjectsRebindResolvesPathAgainstClientCwd(t *testing.T) {
	localTarget(t) // force a LOCAL target regardless of the ambient env
	require.False(t, apiclient.IsRemoteTarget(), "precondition: the target must read as local")

	var gotPath string
	restore := rebindProjectViaDaemon
	rebindProjectViaDaemon = func(req daemon.RebindProjectRequest) (config.Project, error) {
		gotPath = req.Path
		return config.Project{ID: req.ID, Root: gotPath}, nil
	}
	t.Cleanup(func() { rebindProjectViaDaemon = restore })

	rebind := findSubcommand(t, "rebind")
	for _, input := range []string{".", "nested/sub", "~/somewhere"} {
		gotPath = ""
		_ = captureJSON(t, func() error {
			return rebind.RunE(rebind, []string{"prj_0123456789abcdef0123456789abcdef", input})
		})
		require.True(t, filepath.IsAbs(gotPath),
			"input %q must be forwarded as an absolute path, got %q", input, gotPath)
		require.NotContains(t, gotPath, "~", "a leading ~ must be expanded before sending, got %q", gotPath)
		want, err := config.ResolveUserPath(input)
		require.NoError(t, err)
		require.Equal(t, want, gotPath,
			"input %q must resolve against the client's cwd (or home), not be forwarded raw", input)
	}
}

// TestProjectsRebindSurfacesDaemonError: a daemon-side rejection (unknown id,
// path owned by another project) surfaces as a CLI error.
func TestProjectsRebindSurfacesDaemonError(t *testing.T) {
	restore := rebindProjectViaDaemon
	rebindProjectViaDaemon = func(daemon.RebindProjectRequest) (config.Project, error) {
		return config.Project{}, errors.New("path is already bound to another project")
	}
	t.Cleanup(func() { rebindProjectViaDaemon = restore })

	rebind := findSubcommand(t, "rebind")
	require.Error(t, rebind.RunE(rebind, []string{"prj_0123456789abcdef0123456789abcdef", "/tmp/other"}),
		"a daemon rejection must surface as a CLI error")
}

func findSubcommand(t *testing.T, name string) *cobra.Command {
	t.Helper()
	for _, cmd := range ProjectsCmd.Commands() {
		if cmd.Name() == name {
			return cmd
		}
	}
	t.Fatalf("af projects %s not found", name)
	return nil
}

func TestProjectsListMissingHomeIsReadOnly(t *testing.T) {
	localTarget(t) // a remote target would take the daemon read path, not this disk check
	home := filepath.Join(t.TempDir(), "missing-af-home")
	t.Setenv("AGENT_FACTORY_HOME", home)

	out := captureJSON(t, func() error { return projectsListCmd.RunE(projectsListCmd, nil) })
	var projects []map[string]any
	require.NoError(t, json.Unmarshal(out, &projects))
	require.Empty(t, projects)
	_, err := os.Stat(home)
	require.ErrorIs(t, err, os.ErrNotExist, "the production list command must not create config or log files")
}
