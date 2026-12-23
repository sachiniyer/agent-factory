package agentaccount

import (
	"os"
	"path/filepath"
	"testing"
)

// Told the session's worktree and repository root, the trust compare looks at
// those two folders' [projects] rows only (#6776 phase 3, #8716 review): a
// row for an unrelated folder decides nothing for this session. When either
// folder holds its own .codex/config.toml, newer Codex loads that file only
// for a trusted folder, so trust is compared even with both runtime keys set.
func TestCodexRuntimeDriftKeyComparesTheSessionsFolders(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "wt")
	if err := os.MkdirAll(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	row := func(folder, level string) string {
		return "[projects.\"" + folder + "\"]\ntrust_level = \"" + level + "\"\n"
	}
	const explicit = "approval_policy = \"on-request\"\nsandbox_mode = \"read-only\"\n"
	cases := []struct {
		name             string
		src, tgt         string
		localConfig      string // folder that gets .codex/config.toml, if any
		wantIncomparable bool
	}{
		{
			name: "an unrelated folder's differing row decides nothing",
			src:  "model = \"gpt-5\"\n" + row(worktree, "trusted") + row("/elsewhere", "trusted"),
			tgt:  "model = \"gpt-5\"\n" + row(worktree, "trusted") + row("/elsewhere", "untrusted"),
		},
		{
			name:             "the worktree's differing row is unverifiable",
			src:              "model = \"gpt-5\"\n" + row(worktree, "trusted"),
			tgt:              "model = \"gpt-5\"\n" + row(worktree, "untrusted"),
			wantIncomparable: true,
		},
		{
			name:             "the repository root's missing row is unverifiable",
			src:              "model = \"gpt-5\"\n" + row(root, "trusted"),
			tgt:              "model = \"gpt-5\"\n",
			wantIncomparable: true,
		},
		{
			name: "explicit runtime keys without a project config ignore trust",
			src:  explicit + row(worktree, "trusted"),
			tgt:  explicit + row(worktree, "untrusted"),
		},
		{
			name:             "a worktree .codex/config.toml makes trust count again",
			src:              explicit + row(worktree, "trusted"),
			tgt:              explicit + row(worktree, "untrusted"),
			localConfig:      worktree,
			wantIncomparable: true,
		},
		{
			name:             "a repository-root .codex/config.toml makes trust count again",
			src:              explicit + row(root, "trusted"),
			tgt:              explicit,
			localConfig:      root,
			wantIncomparable: true,
		},
		{
			name:        "a project config with equal trust stays equal",
			src:         explicit + row(worktree, "trusted"),
			tgt:         explicit + row(worktree, "trusted") + row("/elsewhere", "trusted"),
			localConfig: worktree,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.RemoveAll(filepath.Join(worktree, ".codex"))
			_ = os.RemoveAll(filepath.Join(root, ".codex"))
			if tc.localConfig != "" {
				dir := filepath.Join(tc.localConfig, ".codex")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model = \"o3\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			src, tgt := t.TempDir(), t.TempDir()
			writeCodexConfig(t, src, tc.src)
			writeCodexConfig(t, tgt, tc.tgt)
			key, incomparable := CodexRuntimeDriftKey(src, tgt, "codex", worktree, root)
			if key != "" || incomparable != tc.wantIncomparable {
				t.Fatalf("CodexRuntimeDriftKey = (%q, %v), want (\"\", %v)", key, incomparable, tc.wantIncomparable)
			}
		})
	}
}
