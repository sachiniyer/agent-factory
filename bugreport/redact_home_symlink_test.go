package bugreport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestHomeRootCoversCanonicalSymlinkSpelling mirrors
// TestRegisteredRootCoversCanonicalSymlinkSpelling (which pins the
// dual-spelling collapse for the repo and AF-home roots) for the ONE root it
// does not cover: $HOME.
//
// rootReplacements must register $HOME through rootSpellings — raw plus
// symlink-resolved — exactly as noteRoot does for every other root. Otherwise a
// path under $HOME spelled through its physical alias (the spelling
// os.Executable and filepath.EvalSymlinks report when $HOME is itself a symlink,
// or the macOS /var vs /private/var shape) is never collapsed: it leaks the
// home-directory layout in free text and falls back to the whole-field marker
// ([redacted]) in path fields, while the raw spelling yields the ~/... form the
// policy promises — an internal field-vs-text divergence for the same file.
//
// r.home is the spelling os.UserHomeDir reports (here the symlink alias, as a
// symlinked $HOME would supply). The physical spelling is what the kernel and
// filepath.EvalSymlinks hand to the auto-update/rejected-candidate lane.
func TestHomeRootCoversCanonicalSymlinkSpelling(t *testing.T) {
	physical := testguard.CanonicalTempDir(t)
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "fixture-home")
	if err := os.Symlink(physical, alias); err != nil {
		t.Fatalf("symlink home fixture: %v", err)
	}
	// users is left empty so the path-root collapse is the only redaction in
	// play: the assertion is that the ~ token covers the alias spelling, not
	// that username masking hides the layout the collapse was meant to hide.
	r := &redactor{home: alias, users: nil}

	// Direct source-of-truth check: rootReplacements registers the ~ token under
	// BOTH spellings, the way noteRoot registers every other root. Before the
	// fix only the raw (alias) spelling was present.
	sawAlias, sawPhysical := false, false
	for _, rep := range r.rootReplacements() {
		if rep.token != "~" {
			continue
		}
		switch rep.path {
		case alias:
			sawAlias = true
		case physical:
			sawPhysical = true
		}
	}
	if !sawAlias {
		t.Errorf("rootReplacements registered no ~ entry for the raw (alias) home spelling %q", alias)
	}
	if !sawPhysical {
		t.Errorf("rootReplacements registered no ~ entry for the resolved (physical) home spelling %q — the alias spelling the bug leaks", physical)
	}

	// Field pass (collapsePathField): a path under either spelling must collapse
	// to ~/..., not the whole-field marker. The control (raw/alias spelling) is
	// the form that always worked; the physical spelling is the regression.
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"raw alias spelling under home", filepath.Join(alias, ".ssh", "config"), "~/.ssh/config"},
		{"physical spelling under home", filepath.Join(physical, ".ssh", "config"), "~/.ssh/config"},
		{"raw alias home directory itself", alias, "~"},
		{"physical home directory itself", physical, "~"},
	} {
		t.Run("field/"+tc.name, func(t *testing.T) {
			if got := r.collapsePathField(tc.path); got != tc.want {
				t.Errorf("collapsePathField(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}

	// Text pass (scrubLog): a daemon-log line carrying either spelling must drop
	// the home-layout prefix and read ~/.local/bin/af. The physical-spelling
	// case is the macOS-shaped leak (a /private/var/root path shipped with only
	// the username masked) the fix closes.
	for _, tc := range []struct {
		name string
		home string
	}{
		{"raw alias spelling", alias},
		{"physical spelling", physical},
	} {
		line := "auto-update: cannot read the rejected-candidate ledger, so " +
			filepath.Join(tc.home, ".local", "bin", "af") +
			" is not safe to activate: <ledger read error>"
		t.Run("log/"+tc.name, func(t *testing.T) {
			got := r.scrubLog(line)
			if strings.Contains(got, tc.home) {
				t.Errorf("home-layout prefix %q survived the collapse:\n%s", tc.home, got)
			}
			if !strings.Contains(got, "~/.local/bin/af") {
				t.Errorf("expected ~/.local/bin/af after collapse, got:\n%s", got)
			}
		})
	}

	// Config scalar (scrub): a home-relative program path quoted in a config
	// value must collapse under either spelling, matching the trailing-slash
	// regression's expectation for the raw spelling.
	for _, tc := range []struct {
		name string
		home string
	}{
		{"raw alias spelling", alias},
		{"physical spelling", physical},
	} {
		cfg := "program_overrides.claude = '" +
			filepath.Join(tc.home, ".local", "bin", "claude") + " --flag'"
		t.Run("config/"+tc.name, func(t *testing.T) {
			got := r.scrub(cfg)
			if strings.Contains(got, tc.home) {
				t.Errorf("scrub leaked a home-relative config path:\n%s", got)
			}
			if !strings.Contains(got, "~/.local/bin/claude") {
				t.Errorf("expected ~/.local/bin/claude after scrub, got:\n%s", got)
			}
		})
	}
}

// TestHomeRootAliasSpellingDoesNotShadowMoreSpecificRoots guards against the
// naive regression the dual-spelling registration could introduce: registering
// the resolved $HOME spelling with the ~ token must NOT steal a path that a
// more specific root (a repo whose path sits under the resolved home) already
// names. The stable, longest-first ordering in rootReplacements keeps the more
// specific token first, so a repo-under-home wins over ~ exactly as it did when
// only the raw home spelling was registered.
func TestHomeRootAliasSpellingDoesNotShadowMoreSpecificRoots(t *testing.T) {
	physical := testguard.CanonicalTempDir(t)
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "fixture-home")
	if err := os.Symlink(physical, alias); err != nil {
		t.Fatalf("symlink home fixture: %v", err)
	}
	repo := filepath.Join(alias, "ConfidentialClient", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("create repo through symlink: %v", err)
	}

	r := &redactor{home: alias, users: nil}
	r.noteRepoRoot(repo)

	// A file under the repo, spelled through EITHER home alias, is named by the
	// repo token — not collapsed to ~/ConfidentialClient/repo/... .
	for _, tc := range []struct {
		name string
		path string
	}{
		{"via alias home", filepath.Join(alias, "ConfidentialClient", "repo", "file.go")},
		{"via physical home", filepath.Join(physical, "ConfidentialClient", "repo", "file.go")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "[repo:1]/file.go"
			if got := r.collapsePathField(tc.path); got != want {
				t.Errorf("collapsePathField(%q) = %q, want %q (repo token must win over ~)", tc.path, got, want)
			}
		})
	}
}

// TestBuildCollapsesSymlinkedHomeLogPathEndToEnd drives the full Build pipeline
// with $HOME itself a symlink and a real daemon log file on disk whose contents
// reference the executable under $HOME/.local/bin via the symlink-resolved
// (physical) spelling — the exact auto-update/rejected-candidate lane shape the
// bug report describes (os.Executable + filepath.EvalSymlinks emit the physical
// spelling when $HOME is a symlink). collectLog reads the log file and hands it
// to scrubLog; newRedactor resolves $HOME through os.UserHomeDir (the alias).
// Before the fix, the physical-spelled path in the log tail was never collapsed
// and the home-directory layout shipped in the bundle.
func TestBuildCollapsesSymlinkedHomeLogPathEndToEnd(t *testing.T) {
	physical := testguard.CanonicalTempDir(t)
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "fixture-home")
	if err := os.Symlink(physical, alias); err != nil {
		t.Fatalf("symlink home fixture: %v", err)
	}
	afHome := filepath.Join(alias, ".agent-factory")
	t.Setenv("HOME", alias)
	t.Setenv("AGENT_FACTORY_HOME", afHome)
	if err := os.MkdirAll(afHome, 0o700); err != nil {
		t.Fatalf("create AF home: %v", err)
	}
	// A daemon log line carrying the RESOLVED (physical) spelling of a path
	// under $HOME/.local/bin — what os.Executable would report when $HOME is a
	// symlink. This is the leak vector the bug report documents.
	exePath := filepath.Join(physical, ".local", "bin", "af")
	logLine := "2026-12-08 auto-update: cannot read the rejected-candidate ledger, so " +
		exePath + " is not safe to activate: open: no such file or directory"
	logPath := filepath.Join(afHome, "agent-factory.log")
	if err := os.WriteFile(logPath, []byte(logLine+"\n"), 0o600); err != nil {
		t.Fatalf("write daemon log: %v", err)
	}

	res, err := Build(Inputs{
		AFVersion:   "9.9.9",
		GeneratedAt: "2026-12-08 00:00:00 +0000",
		BundlePath:  filepath.Join(alias, "af-bug-report-test.txt"),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// The home-directory layout (physical prefix) must not ship in ANY rendering
	// — text bundle, JSON manifest, or issue-draft body.
	for _, name := range []string{"physicalPrefix", "aliasPrefix"} {
		var leak string
		switch name {
		case "physicalPrefix":
			leak = physical
		case "aliasPrefix":
			leak = alias
		}
		if strings.Contains(res.Text, leak) {
			t.Errorf("text bundle leaked %s %q:\n%s", name, leak, res.Text)
		}
		if strings.Contains(string(res.JSON), leak) {
			t.Errorf("JSON manifest leaked %s %q:\n%s", name, leak, res.JSON)
		}
		if strings.Contains(res.Body, leak) {
			t.Errorf("issue-draft body leaked %s %q:\n%s", name, leak, res.Body)
		}
	}
	// And the collapsed form must appear in the text bundle (the blob the user
	// attaches), proving the log tail was collapsed rather than merely dropped.
	if !strings.Contains(res.Text, "~/.local/bin/af") {
		t.Errorf("text bundle did not carry the collapsed ~/.local/bin/af form:\n%s", res.Text)
	}
}
