package agentaccount

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// codexRuntimeCompareKeys are the effective settings a moved session must not
// change underneath it (design R9): model, effort, approval, sandbox — and the
// sandbox's own options. Two homes that both say sandbox_mode =
// "workspace-write" but differ on sandbox_workspace_write (network_access,
// writable_roots, …) are not equivalent: a move to the wider one would widen
// what the agent can reach (#6817 review). sandbox_workspace_write is only an
// effective setting under workspace-write: codexRuntimeSource shape-validates
// the table only in that mode, and the seeder never strips an operator's
// leftover [sandbox_workspace_write] table when the mode changes, so in any
// other mode a stale table is inert. Comparing it there would report drift on
// a non-effective option and let an unvalidated form reach DeepEqual. The
// compare therefore skips the key only when both sides are explicitly in a
// non-workspace mode; an omitted sandbox_mode is not presumed inert (upstream
// Codex may default it to workspace-write under project trust), and a
// malformed inactive table is incomparable here because codexRuntimeSource
// does not validate it outside workspace-write. Any cross-mode asymmetry is
// already caught by the sandbox_mode key earlier in this list, so this gate
// cannot hide a widening. mcp_servers is part of the effective sandbox
// surface (#6776 phase 3, 11-05 (a)): an MCP server runs outside the agent's
// sandbox, so a home with another server set reaches different things. Its
// values can hold tokens, so it is compared by digest like every key here.
var codexRuntimeCompareKeys = []string{"model", "model_reasoning_effort", "approval_policy", "sandbox_mode", "sandbox_workspace_write", "mcp_servers"}

// CodexRuntimeDriftKey compares the effective runtime settings of a source
// home (the session's own account dir, or the ambient home) against a
// candidate account home. program is the session's recorded launch command:
// when any argument in it could change the sandbox mode or the selected
// profile — anything beyond the words af itself injects — the configs'
// non-workspace mode cannot prove sandbox_workspace_write inert and the
// table is compared instead of skipped (#6902). It answers the one question
// the engine's candidate filter needs: does moving to target keep the
// session's model, effort, approval, and sandbox — or is the candidate
// ineligible?
//
// (key, false): the candidate is ineligible — it sets a different value, or
// sets/omits a key asymmetrically. No presence gap is presumed harmless:
// target-home preparation seeds from the ambient login prompts, not from the
// source's settings, so a source key the target omits is a real difference in
// effective runtime, not a seedable gap.
// ("", false): comparable and equal.
// ("", true): unevaluable — an unreadable or unparseable config on either
// side, a doc whose runtime cannot be verified, or a program whose effective
// sandbox mode cannot be proven. Unevaluable also makes the candidate
// ineligible; the caller names the reason.
//
// Where both homes omit approval_policy or sandbox_mode, codex derives the
// value from project trust, so the omission is equal only when the homes'
// trust rows are; otherwise the candidate is unevaluable. folders are the
// session's worktree and its repository root: given, only their trust rows
// are compared, and a .codex/config.toml in either makes trust count even
// with both keys set, because newer Codex loads that file only for a trusted
// folder. Without folders every row is compared. A selected profile
// that sets a compared key codex does not read from a profile (mcp_servers,
// sandbox_workspace_write) is unevaluable too.
//
// No credential material, profile, or provider configuration is copied —
// the same boundary the registration seeder holds. mcp_servers may carry
// tokens, so every value is compared only as a sha256 digest and none is
// returned: the key names the drift, never its value.
func CodexRuntimeDriftKey(sourceDir, targetDir, program string, folders ...string) (key string, incomparable bool) {
	_, sourceDoc, err := readCodexSettings(filepath.Join(sourceDir, "config.toml"))
	if err != nil || sourceDoc == nil {
		return "", true
	}
	_, targetDoc, err := readCodexSettings(filepath.Join(targetDir, "config.toml"))
	if err != nil || targetDoc == nil {
		return "", true
	}
	source, reason := codexRuntimeSource(sourceDoc)
	if reason != "" {
		return "", true
	}
	target, reason := codexRuntimeSource(targetDoc)
	if reason != "" {
		return "", true
	}
	if k := codexProfileUnreadKey(sourceDoc); k != "" {
		return k, true
	}
	if k := codexProfileUnreadKey(targetDoc); k != "" {
		return k, true
	}
	// The one question the launch program can settle for this compare: could
	// it change the sandbox mode or the selected profile? Only a program
	// provably built of af's own argument words answers no; anything else —
	// another -c operand, a mode or profile flag, a wrapper — answers yes,
	// and sandbox_workspace_write must be compared even when both configs
	// call it inert (#6902).
	programNeutral, programFixesRuntime := codexProgramClass(program)
	for _, k := range codexRuntimeCompareKeys {
		// sandbox_workspace_write is only effective under workspace-write.
		// codexRuntimeSource shape-validates the table only in that mode, and
		// the seeder never strips an operator's leftover [sandbox_workspace_write]
		// when the mode changes, so in another mode a stale table is inert.
		// The compare skips the key only when both sides are explicitly in a
		// non-workspace mode AND the launch program is proven neutral: an
		// omitted sandbox_mode is not presumed inert, because upstream Codex
		// may default it to workspace-write (project trust), and silently
		// skipping a differing table there could widen the sandbox. Because
		// codexRuntimeSource does not validate the table outside
		// workspace-write, a malformed inactive table (e.g. a wrong-type
		// value) is incomparable here, never silently equal. sandbox_mode is
		// compared earlier in this list, so a cross-mode widening is already
		// caught and cannot be hidden by this gate.
		if k == "sandbox_workspace_write" {
			sm, _ := source["sandbox_mode"].(string)
			tm, _ := target["sandbox_mode"].(string)
			if sm != "workspace-write" {
				if opts, exists := source["sandbox_workspace_write"]; exists && !validCodexWorkspaceOptions(opts) {
					return k, true
				}
			}
			if tm != "workspace-write" {
				if opts, exists := target["sandbox_workspace_write"]; exists && !validCodexWorkspaceOptions(opts) {
					return k, true
				}
			}
			if sm != "" && sm != "workspace-write" && tm != "" && tm != "workspace-write" &&
				programNeutral {
				continue
			}
		}
		sv, sOK := source[k]
		tv, tOK := target[k]
		if sOK != tOK {
			return k, false
		}
		if !sOK {
			continue
		}
		sd, sDigest := codexSettingDigest(sv)
		td, tDigest := codexSettingDigest(tv)
		if !sDigest || !tDigest {
			return k, true
		}
		if sd != td {
			return k, false
		}
	}
	// Both homes agree on every key above, presence included. Where both omit
	// approval_policy or sandbox_mode, codex derives that value from the
	// home's own project trust rows for the session's folders, so the
	// omission is only equal if those rows are. A launch program that itself
	// fixes both settings leaves trust nothing to derive, and the same program
	// runs on either account (#8716 review) — unless a folder holds its own
	// .codex/config.toml, which codex loads only when the folder is trusted.
	_, sandboxSet := source["sandbox_mode"]
	_, approvalSet := source["approval_policy"]
	compareTrust := (!sandboxSet || !approvalSet) && !programFixesRuntime
	if !compareTrust {
		local, err := codexProjectConfigPresent(folders)
		if err != nil {
			return "", true
		}
		compareTrust = local
	}
	if compareTrust {
		sd, sOK := codexTrustDigest(sourceDoc, folders)
		td, tOK := codexTrustDigest(targetDoc, folders)
		if !sOK || !tOK || sd != td {
			return "", true
		}
	}
	return "", false
}

// codexProfileRuntimeKeys are the compared keys codex reads from a selected
// profile (ConfigProfile: model, reasoning effort, approval, sandbox mode).
var codexProfileRuntimeKeys = map[string]bool{
	"model": true, "model_reasoning_effort": true, "approval_policy": true, "sandbox_mode": true,
}

// codexProfileUnreadKey names a compared key the selected profile sets that
// codex may not read there (mcp_servers, sandbox_workspace_write). The
// overlay would let that profile value stand in for the root's, hiding a
// real difference (#8716 independent review), so the caller treats it as
// unverifiable rather than guess which one codex uses.
func codexProfileUnreadKey(doc map[string]any) string {
	profile, _ := codexSelectedProfile(doc)
	for _, k := range codexRuntimeCompareKeys {
		if _, set := profile[k]; set && !codexProfileRuntimeKeys[k] {
			return k
		}
	}
	return ""
}

// codexProjectConfigPresent reports whether any of folders holds a
// project-local .codex/config.toml. A stat that cannot answer is an error.
func codexProjectConfigPresent(folders []string) (bool, error) {
	for _, folder := range folders {
		if folder == "" {
			continue
		}
		_, err := os.Stat(filepath.Join(folder, ".codex", "config.toml"))
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, fs.ErrNotExist):
			return false, err
		}
	}
	return false, nil
}

// codexTrustFolderKeys is the set of [projects] keys that can name one of
// folders: each folder as given and with its symlinks resolved, cleaned.
func codexTrustFolderKeys(folders []string) map[string]bool {
	keys := map[string]bool{}
	for _, folder := range folders {
		if folder == "" {
			continue
		}
		keys[filepath.Clean(folder)] = true
		if resolved, err := filepath.EvalSymlinks(folder); err == nil {
			keys[filepath.Clean(resolved)] = true
		}
	}
	return keys
}

// codexTrustDigest digests the home's root [projects] trust rows: folder →
// trust_level, nothing else from each row — only the rows naming one of
// folders when any are given. Profiles cannot set trust. ok is
// false when the table has a shape codex's own schema would not accept
// (projects or an entry that is not a table, a trust_level that is not a
// string), because then af cannot say what codex derives from it.
func codexTrustDigest(doc map[string]any, folders []string) (digest string, ok bool) {
	only := codexTrustFolderKeys(folders)
	rows := map[string]string{}
	if raw, exists := doc["projects"]; exists {
		projects, isTable := raw.(map[string]any)
		if !isTable {
			return "", false
		}
		for folder, entry := range projects {
			row, isTable := entry.(map[string]any)
			if !isTable {
				return "", false
			}
			if len(only) > 0 && !only[filepath.Clean(folder)] {
				continue
			}
			level, exists := row["trust_level"]
			if !exists {
				continue
			}
			name, isString := level.(string)
			if !isString {
				return "", false
			}
			rows[folder] = name
		}
	}
	return codexSettingDigest(rows)
}

// codexSettingDigest is the only form in which the compare sees a value: a
// sha256 of its canonical JSON (object keys sorted). mcp_servers can hold
// tokens in env or headers, so values are hashed, never kept, printed or
// returned. ok is false when the value cannot be encoded; the caller treats
// that as unverifiable, never as equal.
func codexSettingDigest(v any) (digest string, ok bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), true
}
