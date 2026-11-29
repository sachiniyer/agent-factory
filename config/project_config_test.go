package config

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registeredTestProject sets an isolated AF home, initializes a git repo, and
// registers it, returning the home, the canonical repo root, and the project.
func registeredTestProject(t *testing.T) (home, repoRoot string, project Project) {
	t.Helper()
	base := t.TempDir()
	home = filepath.Join(base, "af-home")
	t.Setenv("AGENT_FACTORY_HOME", home)
	repoRoot = initProjectRegistryRepo(t, filepath.Join(base, "repo"))
	p, err := RegisterProject(repoRoot)
	require.NoError(t, err)
	return home, repoRoot, p
}

// writePersonalConfig writes raw TOML directly into a project's personal config
// file, bypassing the write path so loader/edge behavior can be exercised
// independently of SetProjectConfigValue.
func writePersonalConfig(t *testing.T, id, content string) string {
	t.Helper()
	path, err := ProjectConfigTomlPath(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestProjectConfigTomlPathValidatesID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)

	id := "prj_" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	path, err := ProjectConfigTomlPath(id)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ProjectRegistryDirName, id, TomlConfigFileName), path)

	_, err = ProjectConfigTomlPath("not-a-project-id")
	require.Error(t, err, "an invalid id must never resolve to a path component")
}

func TestCheckoutMarkerCompletedFailureWinsOverExpiredContext(t *testing.T) {
	completed := exec.Command("sh", "-c", "exit 7").Run()
	require.Error(t, completed)
	parent, cancel := context.WithCancel(context.Background())
	cancel()

	err := checkoutMarkerProbeFailure(parent, t.TempDir(), completed)
	require.Error(t, err, "a completed nonzero Git exit did not establish checkout-marker absence")
	require.NotErrorIs(t, err, context.Canceled,
		"the completed Git result must still win when the caller deadline lands before classification")
	require.Contains(t, err.Error(), "exit status 7")
}

func TestCheckoutMarkerTimeoutReusesParkedRead(t *testing.T) {
	_, repoRoot, project := registeredTestProject(t)
	markerName, err := checkoutMarkerName()
	require.NoError(t, err)
	marker := filepath.Join(repoRoot, ".git", checkoutMarkerDirName, markerName)
	markerData, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.NoError(t, os.Remove(marker))
	require.NoError(t, syscall.Mkfifo(marker, 0o600))

	var releaseOnce sync.Once
	releaseDone := make(chan error, 1)
	released := false
	release := func() {
		releaseOnce.Do(func() {
			go func() { releaseDone <- os.WriteFile(marker, markerData, 0o600) }()
		})
	}
	t.Cleanup(func() {
		if !released {
			release()
			<-releaseDone
		}
		_ = os.Remove(marker)
		_ = os.WriteFile(marker, markerData, 0o600)
	})

	_, _, firstErr := checkoutIDForWorkspaceContext(context.Background(), repoRoot)
	require.Error(t, firstErr)
	first := CheckoutMarkerProbeCompletion(firstErr)
	require.NotNil(t, first, "the timed-out os.ReadFile must expose its actual lifetime")
	_, _, secondErr := checkoutIDForWorkspaceContext(context.Background(), repoRoot)
	require.Error(t, secondErr)
	second := CheckoutMarkerProbeCompletion(secondErr)
	require.NotNil(t, second)
	require.Equal(t, first, second, "a second probe must join the parked marker read")

	release()
	releaseErr := <-releaseDone
	released = true
	require.NoError(t, releaseErr)
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("checkout-marker read did not complete after its mount became responsive")
	}
	require.NoError(t, os.Remove(marker))
	require.NoError(t, os.WriteFile(marker, markerData, 0o600))

	got, found, err := checkoutIDForWorkspaceContext(context.Background(), repoRoot)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, project.CheckoutID, got, "a completed flight must release the path for a fresh healthy read")
}

func TestRootAgentInspectionPropagatesCompletedCheckoutProbeFailure(t *testing.T) {
	_, repoRoot, _ := registeredTestProject(t)
	cfg, err := LoadConfig()
	require.NoError(t, err)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$3\" = rev-parse ] && [ \"$4\" = --git-common-dir ] && [ \"$#\" -eq 4 ]; then exit 7; fi\nexec %q \"$@\"\n", realGit)
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = ResolveRootAgentInspectionSnapshotWithConfigContext(ctx, cfg, repoRoot, false)
	require.Error(t, err, "a failed checkout probe must not read as an absent personal layer")
	require.Contains(t, err.Error(), "exit status 7")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestLoadProjectConfigAbsentIsNoLayer(t *testing.T) {
	_, _, project := registeredTestProject(t)
	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	require.Nil(t, cfg, "a project with no personal file contributes no layer")
}

func TestLoadProjectConfigParsesAllowedKeys(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, `default_program = "codex"
branch_prefix = "feat/"

[program_overrides]
claude = "/usr/local/bin/claude --verbose"
`)
	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "codex", cfg.DefaultProgram)
	assert.Equal(t, "feat/", cfg.BranchPrefix)
	assert.Equal(t, "/usr/local/bin/claude --verbose", cfg.ProgramOverrides["claude"])
	assert.True(t, cfg.IsSet("default_program"))
	assert.True(t, cfg.IsSet("branch_prefix"))
	assert.True(t, cfg.IsSet("program_overrides"))
	assert.False(t, cfg.IsSet("worktree_root"))
}

func TestLoadProjectConfigEmptyFileIsError(t *testing.T) {
	for name, content := range map[string]string{
		"whitespace-only": "   \n",
		"comment-only":    "# no personal overrides yet\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, project := registeredTestProject(t)
			writePersonalConfig(t, project.ID, content)
			_, err := LoadProjectConfig(project.ID)
			require.Error(t, err)
			require.Contains(t, err.Error(), "empty")
		})
	}
}

func TestLoadProjectConfigRejectsGlobalOnlyKey(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "listen_addr = \"0.0.0.0:8443\"\n")
	_, err := LoadProjectConfig(project.ID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "listen_addr")
	require.Contains(t, err.Error(), "cannot be set per project")
}

func TestLoadProjectConfigRejectsRepoContractKey(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "backend = \"docker\"\n")
	_, err := LoadProjectConfig(project.ID)
	require.Error(t, err, "a repo-contract key never admits the personal layer")
	require.Contains(t, err.Error(), "backend")
}

func TestLoadProjectConfigRejectsInvalidProgramEnum(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "default_program = \"not-an-agent\"\n")
	_, err := LoadProjectConfig(project.ID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "default_program")
}

// TestLoadProjectConfigAllowsCloudSelector pins the deliberate divergence from
// the in-repo loader: a machine-local, user-owned personal file may carry a
// cloud-credential env-assignment in a program_overrides value, exactly as the
// global config may. Only a checked-in in-repo file is refused, because that is
// the file a cloned repository could weaponize.
func TestLoadProjectConfigAllowsCloudSelector(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[program_overrides]\nclaude = \"CLAUDE_CODE_USE_BEDROCK=1 claude\"\n")
	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err, "a personal file is the user's own, like the global config")
	require.NotNil(t, cfg)
	assert.Equal(t, "CLAUDE_CODE_USE_BEDROCK=1 claude", cfg.ProgramOverrides["claude"])
}

func TestResolveProjectSelectorByID(t *testing.T) {
	_, _, project := registeredTestProject(t)
	got, err := ResolveProjectSelector(project.ID)
	require.NoError(t, err)
	assert.Equal(t, project.ID, got.ID)
}

func TestResolveProjectSelectorByPathAndSubdir(t *testing.T) {
	_, repoRoot, project := registeredTestProject(t)
	got, err := ResolveProjectSelector(repoRoot)
	require.NoError(t, err)
	assert.Equal(t, project.ID, got.ID)

	nested := filepath.Join(repoRoot, "services", "api")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	fromSub, err := ResolveProjectSelector(nested)
	require.NoError(t, err, "a subdirectory selects the whole project")
	assert.Equal(t, project.ID, fromSub.ID)
}

func TestResolveProjectSelectorByLinkedWorktreeIdentity(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	seed := initProjectRegistryRepo(t, filepath.Join(base, "seed"))
	runProjectRegistryGit(t, seed, "config", "user.email", "test@example.com")
	runProjectRegistryGit(t, seed, "config", "user.name", "Test")
	runProjectRegistryGit(t, seed, "commit", "--quiet", "--allow-empty", "-m", "initial")
	bare := filepath.Join(base, "backing.git")
	runProjectRegistryGit(t, base, "clone", "--quiet", "--bare", seed, bare)
	firstRoot := filepath.Join(base, "first-worktree")
	secondRoot := filepath.Join(base, "second-worktree")
	runProjectRegistryGit(t, base, "--git-dir", bare, "worktree", "add", "--quiet", "--detach", firstRoot)
	runProjectRegistryGit(t, base, "--git-dir", bare, "worktree", "add", "--quiet", "--detach", secondRoot)

	first, err := RegisterProject(firstRoot)
	require.NoError(t, err)
	second, err := RegisterProject(secondRoot)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)

	resolved, err := ResolveProjectSelector(secondRoot)
	require.NoError(t, err)
	require.Equal(t, first.ID, resolved.ID)

	personal, err := SetProjectConfigValue(secondRoot, "root_agent", `{"enabled":true}`)
	require.NoError(t, err)
	require.Equal(t, first.ID, filepath.Base(filepath.Dir(personal.Path)))
	config, err := LoadProjectConfig(first.ID)
	require.NoError(t, err)
	require.NotNil(t, config)
	require.True(t, config.RootAgentLayer().Value.Enabled)

	unrelated := initProjectRegistryRepo(t, filepath.Join(base, "unrelated"))
	_, err = ResolveProjectSelector(unrelated)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not a registered project")
}

func TestResolveProjectSelectorRejectsCopiedCheckoutMarker(t *testing.T) {
	_, original, project := registeredTestProject(t)
	_, err := SetProjectConfigValue(project.ID, "default_program", "codex")
	require.NoError(t, err)
	personalPath, err := ProjectConfigTomlPath(project.ID)
	require.NoError(t, err)
	before, err := os.ReadFile(personalPath)
	require.NoError(t, err)

	copyRoot := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, exec.Command("cp", "-R", original, copyRoot).Run())

	_, err = ResolveProjectSelector(copyRoot)
	require.Error(t, err)
	require.Contains(t, err.Error(), "checkout marker "+project.CheckoutID+" appears at both")
	require.Contains(t, err.Error(), "move or remove one copy; af will not choose between them")

	_, err = SetProjectConfigValue(copyRoot, "root_agent", `{"enabled":true}`)
	require.Error(t, err)
	after, readErr := os.ReadFile(personalPath)
	require.NoError(t, readErr)
	require.Equal(t, before, after)

	exact, err := ResolveProjectSelector(original)
	require.NoError(t, err)
	require.Equal(t, project.ID, exact.ID)
}

// TestResolveProjectSelectorResolvesMovedCheckout is the moved-checkout
// counterpart to TestResolveProjectSelectorRejectsCopiedCheckoutMarker above.
// A whole-checkout move carries its marker (and therefore its checkout id) to
// a new path while the recorded root simply ceases to exist; the marker then
// lives at exactly one place, and selecting the new path must resolve to the
// project rather than falsely claim the marker "appears at both" the dead old
// root and the new one. The registry's own writers already treat this world
// state as first-class (TestRegisterProjectRediscoversWholeCheckoutMoveByMarker);
// the selector only matches and never mutates, so it must not refuse what they
// resolve.
func TestResolveProjectSelectorResolvesMovedCheckout(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	before := initProjectRegistryRepo(t, filepath.Join(base, "before"))
	original, err := RegisterProject(before)
	require.NoError(t, err)

	after := filepath.Join(base, "after")
	require.NoError(t, os.Rename(before, after),
		"moving the whole checkout moves the marker with it")

	resolved, err := ResolveProjectSelector(after)
	require.NoError(t, err, "a moved checkout must resolve by its new path, not be refused as a duplicate")
	assert.Equal(t, original.ID, resolved.ID)
	assert.Equal(t, original.CheckoutID, resolved.CheckoutID)

	// A subdirectory of the moved checkout selects the same project, exactly as
	// it did before the move (TestResolveProjectSelectorByPathAndSubdir).
	nested := filepath.Join(after, "services", "api")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	fromSub, err := ResolveProjectSelector(nested)
	require.NoError(t, err)
	assert.Equal(t, original.ID, fromSub.ID)
}

// TestResolveProjectSelectorResolvesMovedCheckoutOldRootReused covers the two
// shapes a caller's filesystem can leave at a moved checkout's old path: an
// unrelated plain directory, and an unrelated regular file. Neither can carry a
// .git entry, so neither can host the checkout marker; the marker exists only
// at the new path, and the selector must resolve rather than report a
// duplicate. This mirrors the same rule the registry writers apply through
// projectRootHasCheckoutIDContext's Lstat shortcut.
func TestResolveProjectSelectorResolvesMovedCheckoutOldRootReused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reuse func(t *testing.T, oldRoot string)
	}{
		{
			name: "plain-directory",
			reuse: func(t *testing.T, oldRoot string) {
				t.Helper()
				require.NoError(t, os.Mkdir(oldRoot, 0o755))
			},
		},
		{
			name: "regular-file",
			reuse: func(t *testing.T, oldRoot string) {
				t.Helper()
				require.NoError(t, os.WriteFile(oldRoot, []byte("unrelated\n"), 0o644))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
			before := initProjectRegistryRepo(t, filepath.Join(base, "before"))
			original, err := RegisterProject(before)
			require.NoError(t, err)

			after := filepath.Join(base, "after")
			require.NoError(t, os.Rename(before, after))
			tc.reuse(t, before)

			resolved, err := ResolveProjectSelector(after)
			require.NoError(t, err,
				"an old path that provably carries no git metadata is not a duplicate marker site")
			assert.Equal(t, original.ID, resolved.ID)
		})
	}
}

// TestResolveProjectSelectorSurfacesUnansweredProbeOfRecordedRoot pins the
// fail-closed half of the moved-checkout fix. When the recorded root IS still a
// live git checkout (it has a .git entry) but the probe that re-resolves its
// git common directory never answers, the duplicate-marker question is UNKNOWN:
// the old root may or may not host a competing copy. The selector must surface
// that probe failure rather than collapsing it into either a bogus "appears at
// both" refusal (the bug, which read "could not ask git" as "different common
// directory") or a silent acceptance (which would let a genuine copy succeed).
//
// The live-old-root state is reachable by copying the checkout (so the marker
// genuinely exists at both roots); the shim kills only the recorded root's
// probe, so the selected path resolves normally and the guard reaches the
// collapsing call site against a .git-bearing root it cannot answer about.
func TestResolveProjectSelectorSurfacesUnansweredProbeOfRecordedRoot(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	before := initProjectRegistryRepo(t, filepath.Join(base, "before"))
	original, err := RegisterProject(before)
	require.NoError(t, err)

	after := filepath.Join(base, "after")
	require.NoError(t, exec.Command("cp", "-R", before, after).Run(),
		"a copied checkout genuinely places the marker in two live common directories")

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	t.Setenv("AF_RECORDED_ROOT", original.Root)
	t.Setenv("AF_REAL_GIT", realGit)
	installFakeGit(t, `#!/bin/sh
# Resolve the SELECTED path normally; only the recorded (old) root's probe is
# killed, so the selector reaches the guard and asks about a .git-bearing root
# that git never answers about.
if [ "$1" = "-C" ] && [ "$2" = "$AF_RECORDED_ROOT" ]; then
  kill -9 $$
fi
exec "$AF_REAL_GIT" "$@"
`)

	_, err = ResolveProjectSelector(after)
	require.Error(t, err, "an unanswered probe of the recorded root is unknown, not a duplicate and not a match")
	assert.NotContains(t, err.Error(), "appears at both",
		"the selector must not claim a duplicate it could not confirm")
	assert.True(t, RepoProbeUnanswered(err),
		"the unanswered-probe classification must survive the selector's wrapping, as it does for the selected path's own probe")
}

// TestResolveProjectSelectorResolvesMovedCheckoutOldRootReusedByGitRepo covers
// the remaining shape a caller's filesystem can leave at a moved checkout's old
// path: an unrelated git repository (a live checkout with a .git entry and a
// different common directory, but no matching checkout marker). The
// duplicate-marker guard must not read "different common directory" alone as
// "the marker appears at both" — the recorded root provably does not carry this
// checkout's marker, so the marker lives only at the new path and the selector
// must resolve. This mirrors the marker prescreen the registry's own writers
// perform (oldRootHasMarker) and that the selector now shares.
func TestResolveProjectSelectorResolvesMovedCheckoutOldRootReusedByGitRepo(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	before := initProjectRegistryRepo(t, filepath.Join(base, "before"))
	original, err := RegisterProject(before)
	require.NoError(t, err)

	after := filepath.Join(base, "after")
	require.NoError(t, os.Rename(before, after),
		"moving the whole checkout moves the marker with it")
	// Reuse the old path with an UNRELATED git repository: a live checkout with
	// its own .git and a different common directory, but none of this project's
	// checkout marker.
	initProjectRegistryRepo(t, before)

	resolved, err := ResolveProjectSelector(after)
	require.NoError(t, err,
		"an old path reused by an unrelated git repository carries no matching marker, so it is not a duplicate marker site")
	assert.Equal(t, original.ID, resolved.ID)
	assert.Equal(t, original.CheckoutID, resolved.CheckoutID)
}

func TestResolveProjectSelectorUnknownID(t *testing.T) {
	registeredTestProject(t)
	_, err := ResolveProjectSelector("prj_ffffffffffffffffffffffffffffffff")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no registered project has id")
}

func TestResolveProjectSelectorUnregisteredPath(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	unregistered := initProjectRegistryRepo(t, filepath.Join(base, "loose-repo"))
	_, err := ResolveProjectSelector(unregistered)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not a registered project")
	require.Contains(t, err.Error(), "af projects add", "the error must name the real registration command")
}

func TestResolveProjectSelectorNonGitPath(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	plain := filepath.Join(base, "plain-dir")
	require.NoError(t, os.MkdirAll(plain, 0o755))
	_, err := ResolveProjectSelector(plain)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not inside a git repository")
}

func TestProjectLookupMarkerProbeTimeoutIsUnknown(t *testing.T) {
	_, repoRoot, _ := registeredTestProject(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	script := "#!/bin/sh\nsleep 1\nexec \"" + realGit + "\" \"$@\"\n"
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, found, err := projectForWorkspaceContext(context.Background(), repoRoot)
	require.Error(t, err, "a timed-out checkout-marker probe is unknown, not unregistered")
	require.False(t, found)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestProjectConfigLockRefusesCallbackAfterTransientMarkerFailure(t *testing.T) {
	_, repoRoot, _ := registeredTestProject(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	countPath := filepath.Join(shimDir, "marker-count")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$3" = "rev-parse" ] && [ "$4" = "--git-common-dir" ]; then
  if [ ! -e %q ]; then
    : > %q
    exit 7
  fi
fi
exec %q "$@"
`, countPath, countPath, realGit)
	require.NoError(t, os.WriteFile(shim, []byte(script), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	called := false
	err = WithProjectConfigLockForRoot(repoRoot, func() error {
		called = true
		_, found, lookupErr := projectForRoot(repoRoot)
		require.NoError(t, lookupErr, "the later policy read reproduces after the transient probe failure")
		require.True(t, found)
		return nil
	})
	require.Error(t, err, "an unknown identity cannot authorize an unlocked mutating callback")
	require.False(t, called, "the callback must wait for a proven project-config lock")
}

func TestProjectForRootMatchesRegisteredRoot(t *testing.T) {
	_, repoRoot, project := registeredTestProject(t)
	got, found, err := projectForRoot(repoRoot)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, project.ID, got.ID)
}

func TestProjectForRootUnregisteredIsNotFound(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	repoRoot := initProjectRegistryRepo(t, filepath.Join(base, "repo"))
	_, found, err := projectForRoot(repoRoot)
	require.NoError(t, err)
	require.False(t, found, "an unregistered repo has no personal layer")
}

func TestProjectForRepoBoundsUnrelatedRegistryIdentityProbe(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	seed := initProjectRegistryRepo(t, filepath.Join(base, "seed"))
	runProjectRegistryGit(t, seed, "config", "user.email", "test@example.com")
	runProjectRegistryGit(t, seed, "config", "user.name", "Test")
	runProjectRegistryGit(t, seed, "commit", "--allow-empty", "-m", "initial")
	bare := filepath.Join(base, "backing.git")
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	runProjectRegistryGit(t, base, "clone", "--bare", seed, bare)
	runProjectRegistryGit(t, bare, "worktree", "add", first)
	runProjectRegistryGit(t, bare, "worktree", "add", "-b", "second", second)
	registered, err := RegisterProject(first)
	require.NoError(t, err)
	target, err := RepoFromPath(second)
	require.NoError(t, err)

	registryDir, err := projectRegistryDir()
	require.NoError(t, err)
	staleRoot := filepath.Join(base, "stalled")
	require.NoError(t, os.MkdirAll(staleRoot, 0o755))
	stale := projectRecord{
		SchemaVersion: projectRegistrySchemaVersion,
		ID:            "prj_00000000000000000000000000000000",
		CheckoutID:    "chk_00000000000000000000000000000000",
		Root:          staleRoot,
		CheckoutRoot:  staleRoot,
		RelativeRoot:  ".",
	}
	require.NoError(t, os.MkdirAll(filepath.Join(registryDir, stale.ID), 0o755))
	require.NoError(t, writeProjectRecord(registryDir, stale))

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	binDir := t.TempDir()
	probeMarker := filepath.Join(t.TempDir(), "stale-root-probed")
	wrapper := filepath.Join(binDir, "git")
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\ncase \" $* \" in\n  *\"$AF_STALLED_ROOT\"*) : > \"$AF_STALLED_PROBE_MARKER\"; /bin/sleep 3; exit 1 ;;\nesac\nexec \"$AF_REAL_GIT\" \"$@\"\n"), 0o755))
	t.Setenv("AF_STALLED_ROOT", staleRoot)
	t.Setenv("AF_STALLED_PROBE_MARKER", probeMarker)
	t.Setenv("AF_REAL_GIT", realGit)
	t.Setenv("PATH", binDir)

	started := time.Now()
	got, found, err := projectForRepo(target)
	elapsed := time.Since(started)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, registered.ID, got.ID)
	assert.Less(t, elapsed, 2*time.Second,
		"one unrelated stalled registry root must not block config resolution for a healthy sibling")
	_, statErr := os.Stat(probeMarker)
	assert.ErrorIs(t, statErr, os.ErrNotExist,
		"config resolution must identify the target marker without probing unrelated registered roots")
}

func TestProjectForRepoRejectsRegisteredRootAdoptedByAncestor(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	outer := initProjectRegistryRepo(t, filepath.Join(base, "outer"))
	nested := initProjectRegistryRepo(t, filepath.Join(outer, "nested"))
	registered, err := RegisterProject(nested)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(nested, ".git")))
	target, err := RepoFromPath(outer)
	require.NoError(t, err)

	got, found, err := projectForRepo(target)
	require.NoError(t, err)
	assert.False(t, found,
		"a stale nested registration must not lend its personal config to the ancestor repository")
	assert.NotEqual(t, registered.ID, got.ID)
}

func TestProjectForRepoRejectsReplacementAtRegisteredPath(t *testing.T) {
	base := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
	root := initProjectRegistryRepo(t, filepath.Join(base, "repo"))
	registered, err := RegisterProject(root)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(root, ".git")))
	initProjectRegistryRepo(t, root)
	replacement, err := RepoFromPath(root)
	require.NoError(t, err)

	got, found, err := projectForRepo(replacement)
	require.NoError(t, err)
	assert.False(t, found,
		"path equality is not identity proof when the registered checkout marker is gone")
	assert.NotEqual(t, registered.ID, got.ID)
}
