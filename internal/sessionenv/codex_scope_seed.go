package sessionenv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/sachiniyer/agent-factory/log"
)

// Codex's first-run acceptance on a remote synced-account session (#8341), the
// counterpart of the claude seed (#8296).
//
// A hook sandbox session that runs codex on a lent account gets a CODEX_HOME
// (<sessionDir>/account) holding only the synced auth.json, so codex treats
// every launch as a fresh install. Measured on codex-cli 0.174.0 with such a
// home, codex stops on up to three screens before or during the run, and
// persists each answer in $CODEX_HOME/config.toml:
//
//   - Folder trust. "Trust and continue" writes
//     [projects."<path>"] trust_level = "trusted", keyed by the main
//     checkout's root for a linked worktree. Codex looks up the canonical cwd
//     first (codex-rs config loader, ProjectTrustContext::decision_for_dir),
//     so an entry for the session's own worktree path alone skips the screen —
//     measured, with no entry for the repository root.
//   - Hook review. "Trust all and continue" writes
//     [hooks.state."<hooks file>:<event>:<group>:<handler>"] trusted_hash =
//     "sha256:…", a hash of codex's own normalized TOML rendering of each hook.
//     af does not seed it: af cannot reproduce that private hash, and trusting
//     the repository's hooks lets them run outside codex's sandbox — a choice
//     codex keeps apart from folder trust. The launch command's own
//     --dangerously-bypass-hook-trust skips the review, and without it the
//     trust gate holds the screen and refuses delivery into it.
//   - Per-command approval. Nothing is persisted that a seed could supply:
//     approval_policy and sandbox_mode come from the launch command's own -a,
//     -s or --dangerously-bypass-approvals-and-sandbox, and without one codex
//     asks before each escalated command. The seed never writes either key, so
//     an approval-free run is only ever what the launch command asked for.
//
// So the seed is one table: trust for the pane's own working directory, which
// is the session's workspace. It is never the repository root, never another
// path, and only ever in the session-scoped synced copy that
// AF_ACCOUNT_SCOPE_DIR names — never a local account's registry directory, and
// the write-back accepts only auth.json, so it cannot ride back there either.

// codexConfigFile is codex's user config inside CODEX_HOME.
const codexConfigFile = "config.toml"

// codexCredentialFile must be present before seeding: the seed is for a
// scope af synced a login into, not for an arbitrary directory a variable
// happens to name.
const codexCredentialFile = "auth.json"

// codexHomeVar is the variable that points codex at its home; it mirrors
// accountConfigVars["codex"].
const codexHomeVar = "CODEX_HOME"

// codexTrustedLevel is the trust_level value codex writes for "Trust and
// continue" (codex_protocol TrustLevel::Trusted).
const codexTrustedLevel = "trusted"

// warnCodexSeed reports a skipped seed on the pane's stderr and in the af log,
// the same two places the claude seed reports to. Tests swap it.
var warnCodexSeed = func(format string, args ...any) {
	msg := "af: codex first-run seeding skipped: " + fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintln(os.Stderr, msg)
	log.WarningLog.Print(msg)
}

// maybeSeedCodexScope is the unclaimed-pane hook for codex: when the pane is a
// codex invocation, the admitted environment names this session's synced
// account scope, and codex will read that very scope as its home, trust the
// pane's working directory there before exec. Best-effort: a failed seed never
// refuses the launch, and the trust gate still holds anything it missed.
func maybeSeedCodexScope(environ []string, command string) {
	if AgentForCommand(command) != "codex" {
		return
	}
	dir := strings.TrimSpace(envListValue(environ, AccountScopeDirEnv))
	if dir == "" {
		return
	}
	// The scope af synced is only worth seeding if it is the home codex reads.
	if home := strings.TrimSpace(envListValue(environ, codexHomeVar)); home == "" || filepath.Clean(home) != filepath.Clean(dir) {
		return
	}
	seedCodexScopeDir(dir, paneWorkingDirectory())
}

// seedCodexScopeDir trusts projectDir in the scope's config.toml when the
// scope holds a synced codex login.
func seedCodexScopeDir(dir, projectDir string) bool {
	if !codexScopeCredentialPresent(dir) || strings.TrimSpace(projectDir) == "" {
		return false
	}
	return mergeCodexProjectTrust(dir, codexTrustKey(projectDir))
}

func codexScopeCredentialPresent(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, codexCredentialFile))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// codexTrustKey is the spelling codex looks a cwd up by first: the canonical
// path (codex canonicalizes before its lookup, and its own cwd comes from
// getcwd, which never carries a symlink). A path that does not resolve keeps
// its own spelling.
func codexTrustKey(projectDir string) string {
	if resolved, err := filepath.EvalSymlinks(projectDir); err == nil {
		return resolved
	}
	return filepath.Clean(projectDir)
}

// mergeCodexProjectTrust adds [projects."<key>"] trust_level = "trusted" to
// the scope's config.toml under the scope's seed lock. An existing entry for
// the key wins whatever it says — an operator's "untrusted" included — and so
// does anything the seed cannot append to without rewriting: a config codex
// could not parse, or a projects value that is not a table. The operator's
// bytes are kept as they are; the table is appended. Returns true when the
// file was written.
func mergeCodexProjectTrust(dir, key string) bool {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(key) == "" {
		return false
	}
	// The lock, reader and atomic writer are the ones #8314 built for the
	// claude seed; they are byte-generic and serialize every seed of one dir.
	unlock, err := lockClaudeScope(dir, claudeSeedLockWait)
	if err != nil {
		warnCodexSeed("%v", err)
		return false
	}
	defer unlock()
	path := filepath.Join(dir, codexConfigFile)
	data, mode, exists, err := readClaudeState(path)
	if err != nil {
		warnCodexSeed("%v", err)
		return false
	}
	merged, err := codexConfigWithProjectTrust(data, key)
	if err != nil {
		warnCodexSeed("%s: %v; leaving it untouched", path, err)
		return false
	}
	if merged == nil || (exists && bytes.Equal(merged, data)) {
		return false
	}
	if err := writeClaudeStateAtomic(path, merged, mode); err != nil {
		warnCodexSeed("write %s: %v", path, err)
		return false
	}
	return true
}

// errCodexConfigShape reports a config.toml the seed will not append to.
var errCodexConfigShape = errors.New("its projects value is not a table")

// codexConfigWithProjectTrust returns data with the trust table for key
// appended, nil when key already has an entry, or an error when data cannot
// take one. The result is parsed back before it is returned: whatever the
// operator's file held, the seed never hands codex a config it cannot read.
func codexConfigWithProjectTrust(data []byte, key string) ([]byte, error) {
	doc, err := decodeCodexConfig(data)
	if err != nil {
		return nil, fmt.Errorf("not a TOML document codex can read (%v)", err)
	}
	if projects, present := doc["projects"]; present {
		table, ok := projects.(map[string]any)
		if !ok {
			return nil, errCodexConfigShape
		}
		if _, seen := table[key]; seen {
			return nil, nil
		}
	}
	var out bytes.Buffer
	out.Write(data)
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		out.WriteByte('\n')
	}
	if len(data) > 0 {
		out.WriteByte('\n')
	}
	fmt.Fprintf(&out, "[projects.%s]\ntrust_level = %q\n", tomlBasicString(key), codexTrustedLevel)
	merged := out.Bytes()
	check, err := decodeCodexConfig(merged)
	if err != nil {
		return nil, fmt.Errorf("its tables cannot take another projects entry (%v)", err)
	}
	if level, _ := codexProjectTrustLevel(check, key); level != codexTrustedLevel {
		return nil, errors.New("the appended trust entry does not read back")
	}
	return merged, nil
}

// decodeCodexConfig parses a config.toml the way codex reads one, a UTF-8 BOM
// included. An empty file is an empty document.
func decodeCodexConfig(data []byte) (map[string]any, error) {
	doc := map[string]any{}
	if err := toml.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// codexProjectTrustLevel reads projects[key].trust_level from a decoded config.
func codexProjectTrustLevel(doc map[string]any, key string) (string, bool) {
	projects, _ := doc["projects"].(map[string]any)
	project, ok := projects[key].(map[string]any)
	if !ok {
		return "", false
	}
	level, ok := project["trust_level"].(string)
	return level, ok
}

// tomlBasicString quotes s as a TOML basic string: quote and backslash
// escaped, every control character as \uXXXX, so no path can end the key early
// or open a new line of TOML.
func tomlBasicString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
