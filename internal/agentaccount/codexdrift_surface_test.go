package agentaccount

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestCodexRuntimeDriftKeyEffectiveSandboxSurface is phase 3 PR 4 of #6776
// (R9; the 11-05 carries to the live mover): the drift compare must cover the
// effective sandbox surface, not only the keys a config spells out. An
// omitted sandbox_mode or approval_policy is not a value both homes share —
// codex derives it from the home's own project trust rows — and mcp_servers
// widens what the agent can reach outside the sandbox. A move must never land
// a session on a home where either would differ; a surface af cannot verify
// makes the candidate ineligible (drift:unverifiable), never equal.
func TestCodexRuntimeDriftKeyEffectiveSandboxSurface(t *testing.T) {
	base := t.TempDir()
	src, tgt := filepath.Join(base, "src"), filepath.Join(base, "tgt")
	const trusted = "[projects.\"/work/repo\"]\ntrust_level = \"trusted\"\n"
	const untrusted = "[projects.\"/work/repo\"]\ntrust_level = \"untrusted\"\n"

	cases := []struct {
		name     string
		src, tgt string
		key      string
		inc      bool
	}{
		{
			// The gap #6817's review named: both homes omit the mode, so the
			// keyed compare reads them equal, yet one trusts the worktree
			// (workspace-write) and the other does not (read-only). Without
			// the worktree path af cannot tell which row the session hits.
			name: "omitted mode with differing trust rows is unverifiable",
			src:  "model = \"gpt-5\"\n" + trusted,
			tgt:  "model = \"gpt-5\"\n",
			inc:  true,
		},
		{
			name: "omitted approval with differing trust rows is unverifiable",
			src:  "sandbox_mode = \"read-only\"\n" + trusted,
			tgt:  "sandbox_mode = \"read-only\"\n" + untrusted,
			inc:  true,
		},
		{
			name: "omitted mode with identical trust rows is equal",
			src:  trusted + "[projects.\"/other\"]\ntrust_level = \"untrusted\"\n",
			tgt:  "[projects.\"/other\"]\ntrust_level = \"untrusted\"\n" + trusted,
		},
		{
			// Rows other than trust_level do not decide the default.
			name: "non-trust project keys do not count",
			src:  "[projects.\"/work/repo\"]\ntrust_level = \"trusted\"\nnote = \"a\"\n",
			tgt:  "[projects.\"/work/repo\"]\ntrust_level = \"trusted\"\n",
		},
		{
			// Both runtime keys explicit: trust derives nothing, so a target
			// that trusts a different set of folders is still equivalent.
			name: "explicit mode and approval make trust irrelevant",
			src:  "approval_policy = \"on-request\"\nsandbox_mode = \"read-only\"\n" + trusted,
			tgt:  "approval_policy = \"on-request\"\nsandbox_mode = \"read-only\"\n",
		},
		{
			name: "malformed trust row is unverifiable",
			src:  "[projects.\"/work/repo\"]\ntrust_level = 1\n",
			tgt:  "[projects.\"/work/repo\"]\ntrust_level = 1\n",
			inc:  true,
		},
		{
			name: "projects that is not a table is unverifiable",
			src:  "projects = \"all\"\n",
			tgt:  "projects = \"all\"\n",
			inc:  true,
		},
		{
			name: "a project entry that is not a table is unverifiable",
			src:  "[projects]\n\"/work/repo\" = \"trusted\"\n",
			tgt:  "[projects]\n\"/work/repo\" = \"trusted\"\n",
			inc:  true,
		},
		{
			name: "mcp servers on one side only is drift",
			src:  "approval_policy = \"never\"\nsandbox_mode = \"read-only\"\n[mcp_servers.docs]\ncommand = \"docs-mcp\"\n",
			tgt:  "approval_policy = \"never\"\nsandbox_mode = \"read-only\"\n",
			key:  "mcp_servers",
		},
		{
			name: "mcp servers differing only in a secret is drift",
			src:  "[mcp_servers.gh]\ncommand = \"gh-mcp\"\nenv = { GH_TOKEN = \"source-secret-value\" }\n",
			tgt:  "[mcp_servers.gh]\ncommand = \"gh-mcp\"\nenv = { GH_TOKEN = \"target-secret-value\" }\n",
			key:  "mcp_servers",
		},
		{
			name: "identical mcp servers are equal",
			src:  "[mcp_servers.gh]\ncommand = \"gh-mcp\"\nargs = [\"--ro\"]\nenv = { GH_TOKEN = \"same\" }\n",
			tgt:  "[mcp_servers.gh]\nargs = [\"--ro\"]\nenv = { GH_TOKEN = \"same\" }\ncommand = \"gh-mcp\"\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeCodexConfig(t, src, tc.src)
			writeCodexConfig(t, tgt, tc.tgt)
			key, inc := CodexRuntimeDriftKey(src, tgt, "codex")
			if key != tc.key || inc != tc.inc {
				t.Fatalf("got (%q,%v), want (%q,%v)", key, inc, tc.key, tc.inc)
			}
			// The key is the only thing a caller logs or reports; it must
			// never carry a configured value.
			if strings.Contains(key, "secret") || strings.Contains(key, "/work") {
				t.Fatalf("drift key %q carries a configured value", key)
			}
		})
	}
}

// TestCodexSettingDigest pins that the compare sees values only as digests:
// equal values share one, different values do not, and a value the digest
// cannot encode is reported as such rather than collapsing to a shared form.
func TestCodexSettingDigest(t *testing.T) {
	a, okA := codexSettingDigest(map[string]any{"env": map[string]any{"T": "x"}, "command": "c"})
	b, okB := codexSettingDigest(map[string]any{"command": "c", "env": map[string]any{"T": "x"}})
	c, okC := codexSettingDigest(map[string]any{"command": "c", "env": map[string]any{"T": "y"}})
	if !okA || !okB || !okC || a != b || a == c {
		t.Fatalf("digests a=%q b=%q c=%q ok=%v,%v,%v", a, b, c, okA, okB, okC)
	}
	if len(a) != 64 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("digest %q is not an opaque hex sha256", a)
	}
	if _, ok := codexSettingDigest(func() {}); ok {
		t.Fatal("an unencodable value produced a digest")
	}
}

// TestCodexRuntimeDriftKeyProgramFixesRuntime is the #8716 review: when the
// launch program itself sets both approval and sandbox, trust derives
// nothing, and the same program runs on either account, so differing trust
// rows do not make the candidate unverifiable. A program af cannot parse, or
// one that sets only one of the two, keeps the trust compare.
func TestCodexRuntimeDriftKeyProgramFixesRuntime(t *testing.T) {
	base := t.TempDir()
	src, tgt := filepath.Join(base, "src"), filepath.Join(base, "tgt")
	writeCodexConfig(t, src, "model = \"gpt-5\"\n[projects.\"/work/repo\"]\ntrust_level = \"trusted\"\n")
	writeCodexConfig(t, tgt, "model = \"gpt-5\"\n")

	for _, program := range []string{
		"codex --dangerously-bypass-approvals-and-sandbox",
		"codex -c check_for_update_on_startup=false --dangerously-bypass-approvals-and-sandbox",
		"codex --dangerously-bypass-approvals-and-sandbox -c check_for_update_on_startup=false resume abc123",
		"codex --dangerously-bypass-approvals-and-sandbox resume --last",
		"CODEX_HOME=/tmp/h codex --dangerously-bypass-approvals-and-sandbox",
		"codex -s workspace-write -a never",
		"codex --sandbox read-only --ask-for-approval on-request",
		"codex --sandbox=danger-full-access --ask-for-approval=never 'fix it'",
	} {
		if key, inc := CodexRuntimeDriftKey(src, tgt, program); key != "" || inc {
			t.Fatalf("program %q: got (%q,%v), want (\"\",false)", program, key, inc)
		}
	}
	for _, program := range []string{
		"codex",
		"codex -s workspace-write",
		"codex -a never",
		"codex --sandbox=read-only",
		// A value af does not validate is not a proven setting.
		"codex -s workspace-write -a sometimes",
		"codex -s everything -a never",
		"codex -s workspace-write -a",
		// Wrappers and -c operands af did not write stay unparseable.
		"my-wrapper codex --dangerously-bypass-approvals-and-sandbox",
		"bash -c 'codex --dangerously-bypass-approvals-and-sandbox'",
		"codex -c 'sandbox_mode=\"read-only\"' --dangerously-bypass-approvals-and-sandbox",
		// Options inside a subcommand, or a subcommand other than resume,
		// are grammar af does not model for this question.
		"codex resume --dangerously-bypass-approvals-and-sandbox",
		"codex --dangerously-bypass-approvals-and-sandbox exec 'run'",
		"codex --dangerously-bypass-approvals-and-sandbox login",
	} {
		if key, inc := CodexRuntimeDriftKey(src, tgt, program); key != "" || !inc {
			t.Fatalf("program %q: got (%q,%v), want (\"\",true)", program, key, inc)
		}
	}
}

// TestCodexRuntimeDriftKeyProfileKeys is the independent P2 on 87e4e26f: the
// overlay takes model, reasoning, approval and sandbox mode from the selected
// profile, which codex reads there. Any other compared key set in the
// profile — mcp_servers, sandbox_workspace_write — is a value af cannot say
// codex uses, so the candidate is unverifiable on either side, never a
// profile value standing in for the root's.
func TestCodexRuntimeDriftKeyProfileKeys(t *testing.T) {
	base := t.TempDir()
	src, tgt := filepath.Join(base, "src"), filepath.Join(base, "tgt")
	const fixed = "approval_policy = \"never\"\nsandbox_mode = \"read-only\"\n"

	for _, kv := range []string{
		"model = \"o3\"",
		"model_reasoning_effort = \"high\"",
		"approval_policy = \"on-request\"",
		"sandbox_mode = \"workspace-write\"",
	} {
		writeCodexConfig(t, src, "profile = \"p\"\n[profiles.p]\n"+kv+"\n")
		writeCodexConfig(t, tgt, kv+"\n")
		if key, inc := CodexRuntimeDriftKey(src, tgt, "codex"); key != "" || inc {
			t.Fatalf("profile %s: got (%q,%v), want (\"\",false)", kv, key, inc)
		}
	}

	// The reviewer's case: the profile's server B would stand in for the
	// root's server A and match a target that really runs B.
	writeCodexConfig(t, src, fixed+"profile = \"p\"\n[mcp_servers.a]\ncommand = \"A\"\n[profiles.p.mcp_servers.b]\ncommand = \"B\"\n")
	writeCodexConfig(t, tgt, fixed+"[mcp_servers.b]\ncommand = \"B\"\n")
	if key, inc := CodexRuntimeDriftKey(src, tgt, "codex"); key != "mcp_servers" || !inc {
		t.Fatalf("profile mcp_servers: got (%q,%v), want (\"mcp_servers\",true)", key, inc)
	}
	// The same on the target side.
	if key, inc := CodexRuntimeDriftKey(tgt, src, "codex"); key != "mcp_servers" || !inc {
		t.Fatalf("target profile mcp_servers: got (%q,%v), want (\"mcp_servers\",true)", key, inc)
	}
	writeCodexConfig(t, src, "sandbox_mode = \"workspace-write\"\napproval_policy = \"never\"\nprofile = \"p\"\n[profiles.p.sandbox_workspace_write]\nnetwork_access = false\n")
	writeCodexConfig(t, tgt, "sandbox_mode = \"workspace-write\"\napproval_policy = \"never\"\n[sandbox_workspace_write]\nnetwork_access = false\n")
	if key, inc := CodexRuntimeDriftKey(src, tgt, "codex"); key != "sandbox_workspace_write" || !inc {
		t.Fatalf("profile sandbox_workspace_write: got (%q,%v), want (\"sandbox_workspace_write\",true)", key, inc)
	}
	// An unselected profile is not read at all.
	writeCodexConfig(t, src, fixed+"[profiles.p.mcp_servers.b]\ncommand = \"B\"\n")
	writeCodexConfig(t, tgt, fixed)
	if key, inc := CodexRuntimeDriftKey(src, tgt, "codex"); key != "" || inc {
		t.Fatalf("unselected profile: got (%q,%v), want (\"\",false)", key, inc)
	}
}
