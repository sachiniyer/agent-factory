package sessionenv

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// AccountScopeDirEnv names the environment variable a remote account-bound
// launch places in the pane's admitted environment naming THIS session's
// synced account scope directory (<sessionDir>/account). The pane's exec
// shim reads it to seed claude's first-run acceptance into the scope before
// exec — the only place the remote worktree path exists (the daemon cannot
// predict the worktree the in-sandbox agent-server creates later, #8296).
const AccountScopeDirEnv = "AF_ACCOUNT_SCOPE_DIR"

// claudeBypassFlag mirrors config.DetectedClaudePermissionsFlag. config
// imports this package, so the literal is repeated here instead of the
// constant being shared.
const claudeBypassFlag = "--dangerously-skip-permissions"

// claudeConfigFile is claude's per-config-dir state blob: onboarding flags,
// theme and per-project trust/history all live here.
const claudeConfigFile = ".claude.json"

// claudeSettingsFile holds user-scoped settings; claude persists the bypass
// acceptance here as skipDangerousModePermissionPrompt (measured on 2.1.304).
const claudeSettingsFile = "settings.json"

// claudeCredentialFile must be present before seeding: hasCompletedOnboarding
// also skips the sign-in step inside onboarding, so seeding into a scope
// without credentials would hand the user a dead-end prompt (#8296).
const claudeCredentialFile = ".credentials.json"

// envListValue returns the value of name in a KEY=VALUE environment list.
func envListValue(environ []string, name string) string {
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key == name {
			return value
		}
	}
	return ""
}

// maybeSeedClaudeScope is the unclaimed-pane hook: when the pane is a claude
// invocation and the admitted environment carries an account scope dir
// (remote synced-account sessions), merge claude's first-run acceptance into
// it before exec. Best-effort — a failed seed must never refuse the launch;
// the dialog gate still holds the screen and delivery refuses instead of
// typing into it.
func maybeSeedClaudeScope(environ []string, command string) {
	if AgentForCommand(command) != "claude" {
		return
	}
	dir := strings.TrimSpace(envListValue(environ, AccountScopeDirEnv))
	if dir == "" {
		return
	}
	seedClaudeScopeDir(dir, command)
}

// seedClaudeScopeDir seeds the scope when it is claude's config root holding
// a synced credential. command supplies the bypass-mode check; anything not
// provably a literal bypass invocation simply seeds without the bypass keys.
func seedClaudeScopeDir(dir, command string) {
	if !claudeScopeCredentialPresent(dir) {
		return
	}
	projectDir := paneWorkingDirectory()
	if projectDir == "" {
		return
	}
	_ = mergeClaudeFirstRun(dir, projectDir, claudeBypassRequested(command))
}

func claudeScopeCredentialPresent(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, claudeCredentialFile))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// claudeBypassRequested reports whether command launches claude in bypass
// mode: --dangerously-skip-permissions, or --permission-mode bypassPermissions
// in either spelling. Only a single literal invocation is provable; anything
// else answers false rather than guessing past the parser's refusal.
func claudeBypassRequested(command string) bool {
	args, ok := LiteralInvocationArgv(command)
	if !ok {
		return false
	}
	for idx, arg := range args {
		if arg == claudeBypassFlag {
			return true
		}
		if arg == "--permission-mode" && idx+1 < len(args) && args[idx+1] == "bypassPermissions" {
			return true
		}
		if arg == "--permission-mode=bypassPermissions" {
			return true
		}
	}
	return false
}

// mergeClaudeFirstRun merges claude's first-run acceptance into the scope's
// .claude.json (and settings.json for bypass): onboarding complete, theme so
// the picker stays skipped, per-project trust/onboarding for projectDir, and
// bypass acceptance only when the launch requests it. Existing keys are never
// overwritten beyond what the seed owns — a declared claude:.claude.json from
// sandbox_agent_config keeps its content, and a corrupt file is left alone
// rather than clobbered. Returns true when a file was written.
func mergeClaudeFirstRun(dir, projectDir string, bypass bool) bool {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(projectDir) == "" {
		return false
	}
	wrote := false
	if mergeClaudeStateFile(filepath.Join(dir, claudeConfigFile), func(doc map[string]any) {
		setDefault(doc, "hasCompletedOnboarding", true)
		setDefault(doc, "theme", "dark")
		if bypass {
			doc["bypassPermissionsModeAccepted"] = true
		}
		projects := childMap(doc, "projects")
		project := childMap(projects, projectDir)
		setDefault(project, "allowedTools", []any{})
		setDefault(project, "history", []any{})
		setDefault(project, "hasTrustDialogAccepted", true)
		setDefault(project, "projectOnboardingSeenCount", 1)
		if bypass {
			project["bypassPermissionsModeAccepted"] = true
		}
	}) {
		wrote = true
	}
	if bypass {
		if mergeClaudeStateFile(filepath.Join(dir, claudeSettingsFile), func(doc map[string]any) {
			doc["skipDangerousModePermissionPrompt"] = true
		}) {
			wrote = true
		}
	}
	return wrote
}

// setDefault assigns key only when it is absent; existing operator or prior
// seed values are never rewritten by the merge.
func setDefault(doc map[string]any, key string, value any) {
	if _, ok := doc[key]; !ok {
		doc[key] = value
	}
}

// childMap returns doc[key] as a map, creating it when absent or replacing a
// non-map value (claude tolerates the canonical map shape; a scalar at this
// key would be rewritten by claude on its next save anyway).
func childMap(doc map[string]any, key string) map[string]any {
	if child, ok := doc[key].(map[string]any); ok {
		return child
	}
	child := map[string]any{}
	doc[key] = child
	return child
}

// mergeClaudeStateFile applies mutate to the JSON object at path and writes
// it back atomically with 0600. A missing file starts from an empty object;
// a present-but-unreadable or non-object file is left untouched.
func mergeClaudeStateFile(path string, mutate func(map[string]any)) bool {
	doc := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		var parsed any
		if err := json.Unmarshal(data, &parsed); err != nil {
			return false
		}
		obj, ok := parsed.(map[string]any)
		if !ok {
			return false
		}
		doc = obj
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	mutate(doc)
	data, err := json.Marshal(doc)
	if err != nil {
		return false
	}
	// No MkdirAll: seedClaudeScopeDir only runs where .credentials.json
	// already exists, so the scope dir is present — and a bare MkdirAll
	// under the AF home is refused anyway (#1093, bare_mkdirall_test).
	tmp := path + ".af-seed.tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}
