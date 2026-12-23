package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Session-scoped account sync for listed hosts (#5571 W7.3).
//
// The session's selected account is copied into a per-session directory INSIDE
// the session dir on the host — <sessionDir>/account — and the agent is pointed
// at it with the agent's own account variable. It never touches the remote
// user's global agent config, so the host's own login is neither read nor
// replaced; and it is removed with the session.
//
// WHO CHOOSES THE DESTINATION is the confused-deputy line, and it is drawn
// here: the only licence to send credentials is ProvisionSpec.AccountSyncHost,
// which the ssh runtime sets only when the host resolved to an entry in the
// operator's global host list. A target a repository named (its [ssh] section,
// a sandbox command) carries no licence, so an account on it is refused before
// anything is sent.
//
// Only the account's credential FILES travel — the same minimal surface
// agentCredentialFiles documents for docker — as a tar built here and written to
// the shell's STDIN. A secret never appears in argv, a script, or a log line.
//
// Sessions on one host share its ssh user, so they can read each other's
// workspaces and synced credentials, exactly as local worktrees share one user
// today (settled decision 3). That is documented, not a gap this slice closes.

// accountCredentialRel lists, per agent, the credential files inside an account
// directory (an AGENT HOME, see sessionenv.Account.Dir) that a sync carries.
// Everything else in the account dir — history, settings, skills — stays on the
// daemon box. The relative names are also the ONLY names a write-back accepts.
var accountCredentialRel = map[string][]string{
	tmux.ProgramClaude: {".credentials.json"},
	tmux.ProgramCodex:  {"auth.json"},
	tmux.ProgramGemini: {
		".gemini/oauth_creds.json",
		".gemini/gemini-credentials.json",
		".gemini/google_accounts.json",
	},
	// devin's account dir is a DATA HOME (XDG_DATA_HOME), so its one login file
	// sits a level down; its session history, logs and daemon socket beside it
	// stay out of the sync (internal/sessionenv/account_devin.go).
	tmux.ProgramDevin: {devinCredentialRel},
}

// devinCredentialRel is devin's login file inside an account data home.
const devinCredentialRel = "devin/credentials.toml"

const (
	sshAccountSubdir = "account"
	// accountSyncMaxFileBytes bounds one credential file in either direction.
	// Real ones are a few KiB; the bound keeps a hostile host's archive from
	// filling the daemon's memory during write-back.
	accountSyncMaxFileBytes = 1 << 20
	// accountPushOutputLimit bounds the push's per-file verdict stream. It is
	// host-controlled input — a remote could otherwise make the daemon buffer
	// unbounded noise the way a read-back archive could before #5865.
	accountPushOutputLimit = 64 << 10
)

// AccountDir is the session-scoped account directory on the host.
func (w *sandboxWorkspace) AccountDir() string { return w.SessionDir + "/" + sshAccountSubdir }

// accountEnv is the variable that points the agent at the scoped account dir,
// from the same table the local launch uses. ok is false for an agent with no
// relocatable credential root.
func (w *sandboxWorkspace) accountEnv() (name, value string, ok bool) {
	if w.spec.Account.Dir == "" {
		return "", "", false
	}
	name, ok = sessionenv.SupportsAccounts(w.spec.Account.Agent)
	if !ok {
		return "", "", false
	}
	return name, w.AccountDir(), true
}

// accountSyncApplies reports whether this provision carries an account, and
// refuses when it holds no recorded licence. On its own it licenses only the
// READ-BACK (and the removal that follows it): credentials already on a host
// must stay readable and removable after the operator takes that host out of
// the list. A SEND asks accountSendApplies, which adds the live check that the
// licensed entry still names the machine the transport reaches (#7342).
func (w *sandboxWorkspace) accountSyncApplies() (bool, error) {
	if w.spec.Account.Dir == "" {
		return false, nil
	}
	if strings.TrimSpace(w.spec.AccountSyncHost) == "" && !w.spec.AccountSyncHook {
		return false, fmt.Errorf("account %q is not synced: the target is not in the global host list, and credentials are only ever sent to a listed host; add the host under [hosts.<name>] or omit --account",
			w.spec.Account.Name)
	}
	if _, ok := accountCredentialRel[w.spec.Account.Agent]; !ok {
		return false, fmt.Errorf("account %q cannot be synced: agent %q has no credential files af knows how to carry",
			w.spec.Account.Name, w.spec.Account.Agent)
	}
	return true, nil
}

// syncAccountIn copies the account's credential files into the session-scoped
// directory. A no-op without an account; an error without a licence.
func (w *sandboxWorkspace) syncAccountIn(timeout time.Duration) error {
	apply, err := w.accountSendApplies()
	if err != nil || !apply {
		return err
	}
	// A rotating login near expiry is refreshed before its access-only copy is
	// derived: the scope cannot renew what it receives (#8340).
	refreshBeforeOffBoxSend(w.spec.Account)
	archive, versions, err := buildAccountArchive(w.spec.Account.Agent, w.spec.Account.Dir, accountCredentialRel[w.spec.Account.Agent], accountScopeSeed(w.spec.Account.Agent))
	if err != nil {
		return err
	}
	if len(versions) == 0 {
		return fmt.Errorf("account %q has no credential file to sync under %s (has it been logged in?)", w.spec.Account.Name, w.spec.Account.Dir)
	}
	dir := shellQuote(w.AccountDir())
	script := "umask 077 && mkdir -p " + dir + " && tar -xf - -C " + dir
	if out, err := w.shell.Run(timeout, script, bytes.NewReader(archive), true); err != nil {
		return fmt.Errorf("syncing account %q to the host failed: %s: %w", w.spec.Account.Name, strings.TrimSpace(string(out)), err)
	}
	// The version this session synced in, per file: the baseline every later
	// write-back is judged against (accountVersion). Recorded only once the host
	// holds the files.
	w.syncedVersion = versions
	return nil
}

// accountScrubEnv is the environment-file text that defines every identity
// variable of the session's agent EMPTY on the host (#5571 W7.4). The host's
// launch environment is the host user's: an ambient ANTHROPIC_API_KEY or
// OPENAI_API_KEY outranks the synced OAuth credentials, so without this the
// session would report one account while spending another. The daemon cannot
// subtract from an environment it never sees, so the names are defined empty in
// the 0600 identity file the launch shell sources — the docker backend's shape.
func (w *sandboxWorkspace) accountScrubEnv() string {
	var b strings.Builder
	// #7668: the once-per-session notice the credential-mount path emits on
	// the daemon must run HERE for a remote session, because the remote
	// login environment is invisible to the daemon. The detection has to
	// precede every pin below — `${NAME+x}` after a `NAME=` line is always
	// true — and it writes names only, never a value: a value could be a
	// credential or an internal proxy address. The launch step reads the
	// report back and names the names to the operator with the remedy.
	// `rm -f` first makes the report reflect THIS launch alone: it clears a
	// stale file from the dir's previous life and a planted symlink alike
	// (rm removes the link itself before `>` would follow it).
	if discarded := sessionenv.AccountDiscardedEnvNames(w.spec.Account.Agent, w.spec.SessionEnvPassthrough); len(discarded) > 0 && discardedWarningAgents[w.spec.Account.Agent] {
		report := shellQuote(w.DiscardedEnvReportPath())
		b.WriteString("( rm -f " + report + "; _af_dropped=\n")
		// The twin claim the scrub below performs: an unforwarded proxy
		// spelling whose case twin is forwarded is reseated to the twin's
		// remote value, so its own value being replaced is only a discard
		// when the twin has no remote value to deliver.
		twins := make(map[string]string, 2*len(sessionenv.ProxyEnvCasePairs))
		for _, pair := range sessionenv.ProxyEnvCasePairs {
			twins[pair[0]] = pair[1]
			twins[pair[1]] = pair[0]
		}
		forwarded := make(map[string]struct{}, len(w.spec.SessionEnvPassthrough))
		for _, name := range w.spec.SessionEnvPassthrough {
			forwarded[name] = struct{}{}
		}
		for _, name := range discarded {
			probe := "[ -n \"${" + name + "+x}\" ]"
			if twin, isPair := twins[name]; isPair {
				if _, twinForwarded := forwarded[twin]; twinForwarded {
					probe += " && [ ! -n \"$" + twin + "\" ]"
				}
			}
			b.WriteString(probe + " && _af_dropped=\"$_af_dropped " + name + "\"\n")
		}
		b.WriteString("[ -n \"$_af_dropped\" ] && printf '%s\\n' \"$_af_dropped\" > " + report + "\n)\n")
	}
	// The valued names take their first-party default, not `NAME=`: they are
	// `??`-family reads that treat defined-empty as a real broken value, so
	// blanking them here would break the agent exactly the way the class
	// exists to prevent (#7531, #7662 — the remote file must say what
	// ApplyAccount would install).
	valued := sessionenv.AccountEnvironmentValues(w.spec.Account.Agent)
	for _, name := range w.accountPinnedNames() {
		if _, isValued := valued[name]; isValued {
			continue
		}
		b.WriteString(name + "=\n")
	}
	valuedNames := make([]string, 0, len(valued))
	for name := range valued {
		valuedNames = append(valuedNames, name)
	}
	sort.Strings(valuedNames)
	for _, name := range valuedNames {
		b.WriteString(name + "=" + shellQuote(valued[name]) + "\n")
	}
	// The keep-if-set names are decided in the remote launch shell, where the
	// forwarded value actually lives: a name the operator forwarded keeps
	// whatever their own login environment set — including a deliberate empty
	// (`${NAME+x}` is true for a defined-empty value, so the conditional never
	// clobbers one) — while an unforwarded name is remote ambient state the
	// boundary neutralizes unconditionally (#7555).
	passthrough := make(map[string]struct{}, len(w.spec.SessionEnvPassthrough))
	for _, name := range w.spec.SessionEnvPassthrough {
		passthrough[name] = struct{}{}
	}
	// A forwarded proxy spelling claims its case twin too, exactly as
	// applyAccount does on the local/docker paths (#7665): the twin is
	// reseated to the forwarded spelling's value — after every loader line,
	// so the expansion sees the kept value — rather than pinned empty where
	// a lowercase-preferring reader would lose the operator's proxy.
	twinOf := make(map[string]string, 2*len(sessionenv.ProxyEnvCasePairs))
	for _, pair := range sessionenv.ProxyEnvCasePairs {
		twinOf[pair[0]] = pair[1]
		twinOf[pair[1]] = pair[0]
	}
	var reseat []string
	for _, name := range sessionenv.AccountLoaderFilledNames(w.spec.Account.Agent) {
		if _, forwarded := passthrough[name]; forwarded {
			// A forwarded proxy spelling whose twin is also forwarded
			// reseats to the twin's remote value rather than blanking —
			// `NAME=` would reach applyAccount as an explicit empty and a
			// lowercase-preferring reader would lose the operator's proxy
			// (the docker-path fix's remote twin). A remote-defined twin —
			// including a deliberate empty — is kept untouched.
			if twin, isPair := twinOf[name]; isPair {
				if _, twinForwarded := passthrough[twin]; twinForwarded {
					b.WriteString("[ -n \"${" + name + "+x}\" ] || " + name + "=\"$" + twin + "\"\n")
					continue
				}
			}
			b.WriteString("[ -n \"${" + name + "+x}\" ] || " + name + "=\n")
			continue
		}
		if twin, isPair := twinOf[name]; isPair {
			if _, twinForwarded := passthrough[twin]; twinForwarded {
				reseat = append(reseat, name+"=\"$"+twin+"\"\n")
				continue
			}
		}
		b.WriteString(name + "=\n")
	}
	for _, line := range reseat {
		b.WriteString(line)
	}
	return b.String()
}

// accountPinnedNames are the variables an account-scoped remote launch defines
// EMPTY: every identity name (credentials plus late-environment names) AND every
// cloud-authentication selector of the agent, never the config variable itself.
// Both come from sessionenv's per-agent tables — the same source the local path and
// docker use — so the paths cannot drift.
//
// The selectors matter as much as the keys. A cloud mode (Bedrock, Vertex, Foundry)
// on the HOST would route the agent to that provider's credentials and billing
// while the session reports the selected account. The local path REFUSES an active
// selector (ApplyAccount); the daemon cannot see the host's environment to refuse,
// so the remote path NEUTRALIZES it — an empty selector is disabled, which also
// stops the filters from admitting the provider credentials it gates.
func (w *sandboxWorkspace) accountPinnedNames() []string {
	configVar, _, ok := w.accountEnv()
	if !ok {
		return nil
	}
	agent := w.spec.Account.Agent
	seen := map[string]bool{configVar: true}
	var names []string
	add := func(list []string) {
		for _, name := range list {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	add(sessionenv.AccountIdentityNames(agent))
	add(sessionenv.AgentAuthSelectors(agent))
	sort.Strings(names)
	return names
}

// accountLaunchGuard is the shell fragment that makes the agent-server launch FAIL
// CLOSED unless the session's own synced scope is in place: the agent's config
// variable must equal this session's scope exactly — never the host user's global
// agent home, never another session's scope — and the scope must hold at least one
// of the account's credential files. It runs after the identity file is sourced,
// so it judges the environment the agent-server will actually inherit. Empty when
// the session carries no account.
func (w *sandboxWorkspace) accountLaunchGuard() string {
	name, scope, ok := w.accountEnv()
	if !ok {
		return ""
	}
	var has []string
	for _, rel := range accountCredentialRel[w.spec.Account.Agent] {
		has = append(has, "[ -f "+shellQuote(scope+"/"+rel)+" ]")
	}
	// Every cloud selector must be empty in the environment the agent-server will
	// inherit, whatever the host's own environment said (accountPinnedNames).
	selectorsEmpty := ""
	for _, selector := range sessionenv.AgentAuthSelectors(w.spec.Account.Agent) {
		selectorsEmpty += fmt.Sprintf(" && [ -z \"${%s:-}\" ]", selector)
	}
	return fmt.Sprintf("{ [ \"$%s\" = %s ] && { %s; }%s; } || { echo %s >&2; exit 1; }; ",
		name, shellQuote(scope), strings.Join(has, " || "), selectorsEmpty,
		shellQuote("af: the session's account scope is not in place; refusing to start the agent under any other identity"))
}

// validateRemoteAccountProgram applies the account boundary's command-shape half to
// the program a sandbox will run, with the daemon's own resolution — the program the
// agent-server is told to launch. It is the docker path's check, for the same
// reason: af must never hand an account's credentials to a program it did not
// choose, and a command that sets an identity variable itself, or that af cannot
// prove is a direct invocation of the agent, does not qualify.
//
// The executable resolves on the HOST, a filesystem the daemon cannot inspect, so
// af's own built-in executable identity is NOT granted across that boundary (a bare
// agent name is independently provable; a daemon-qualified path fails closed). The
// ambient environment is empty here by design: the host's own is scrubbed at launch
// (accountScrubEnv), and the daemon's says nothing about it.
//
// kind only names the runtime in the refusal; the check itself is identical for
// every transport af provisions onto.
func validateRemoteAccountProgram(cfg *config.ResolvedConfig, spec *ProvisionSpec, kind BackendKind) error {
	// What the sandbox is told to launch: the daemon's configured program with af's
	// own auto-detected executable path rewritten to the bare agent name (W2.1) —
	// the daemon's path means nothing on another filesystem. Whether the ORIGINAL
	// command is af's built-in detected override is what vouches for the one
	// argument af appended to it.
	original := config.ResolveProgram(&cfg.Config, spec.Program)
	resolved := remoteProgramForHost(cfg, spec.Program)
	if err := refuseAccountAgentDrift(spec.Account.Name, spec.Account.Agent, resolved); err != nil {
		return fmt.Errorf("backend=%s: %w", kind, err)
	}
	proof := accountLaunchProof(resolved, resolved, builtInProgramOverride(cfg, spec.Program, original), nil, "")
	hostExecutable := proof.TrustedExecutable
	spec.Account.TrustedExecutable = ""
	spec.Account.GeneratedArgs = proof.GeneratedArgs
	if _, err := sessionenv.ApplyAccount([]string{}, resolved, spec.Account); err != nil {
		if hostExecutable != "" && sessionenv.IsAccountCommandValidationError(err) {
			return fmt.Errorf("backend=%s: resolved program names host executable %q, whose identity cannot be established on the sandbox host: %w", kind, hostExecutable, err)
		}
		return fmt.Errorf("backend=%s: %w", kind, err)
	}
	return nil
}

// accountPassthroughNames are the variables an account-scoped remote launch must
// carry through the environment filters: the scoped config variable and every
// identity name accountScrubEnv defines empty, derived from sessionenv's per-agent
// tables rather than listed here. Empty for a session with no account.
func (w *sandboxWorkspace) accountPassthroughNames() []string {
	configVar, _, ok := w.accountEnv()
	if !ok {
		return nil
	}
	return append([]string{configVar}, w.accountPinnedNames()...)
}

// accountScopeSeed is the minimal, non-credential configuration a fresh account
// scope needs to start without asking for input. Gemini shows its authentication
// picker unless security.auth.selectedType is set, and af sets it when it registers
// an account locally (agentaccount's selectGeminiGoogleLogin); a scope seeded with
// only credential files would wait for a manual choice on every provision. Only the
// Google-login selection is written — an API-key or Vertex selection is an ambient
// identity af never chooses — and nothing else from the account's settings.
func accountScopeSeed(agent string) map[string][]byte {
	if agent != tmux.ProgramGemini {
		return nil
	}
	return map[string][]byte{
		".gemini/settings.json": []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}}}` + "\n"),
	}
}

// accountStageSeed is the non-credential seed for a STAGED swap scope: the
// provision-time accountScopeSeed plus, for the agents that DISCOVER af's
// guidance under the account's config root, the af-managed skill file itself.
//
// The rotation replaces the whole live directory with this staged one, and the
// in-sandbox swap build resolves its skill target unscoped — into the OUTGOING
// live scope, which the rotation then renames to account.prev and deletes
// (#7368). The staged scope is therefore the only place the guidance can
// survive from, exactly as a local swap lands it under the incoming account's
// directory. The tar path comes from the same skills-base functions the
// launch's own write resolves through, so a staged scope and a scoped local
// launch cannot disagree on the shape; and it rides the credential archive
// rather than a later pass, so a declared sandbox_agent_config file landing
// afterward can still win — the precedence the marker guard already gives a
// user's own file. Only the discovery seams take one: claude's guidance rides
// --plugin-dir outside the scope, devin's skills live in its config home, which
// its data-home scope does not move, and the remaining agents are not
// account-scopable. The consent check is the same global_agent_skills gate
// the launch's write honors — asked of the ONE answer this swap acts on, the
// snapshot the in-sandbox relaunch installs (swapSkillConsent, #7644), never
// of the daemon's live config, which a swap does not refresh. An answer af
// cannot establish is unknown, and unknown writes nothing — the same arm an
// explicit "no" takes.
func accountStageSeed(agent string, consent globalSkillConsent) map[string][]byte {
	seed := accountScopeSeed(agent)
	rel, scoped := scopeDiscoveredSkillRel(agent)
	if !scoped || consent != globalSkillGranted {
		return seed
	}
	if seed == nil {
		seed = map[string][]byte{}
	}
	seed[rel] = []byte(afSkillDoc)
	return seed
}

// scopeDiscoveredSkillRel is the account-scope-relative path of af's managed
// skill for the agents that DISCOVER guidance under the account's config root
// — codex under skills/, gemini under .gemini/skills — and false for the rest:
// claude's guidance rides --plugin-dir outside the scope, devin's skills stay in
// its config home outside its data-home scope, and the remaining agents are not
// account-scopable. The path derives from the same skills-base
// functions the launch's own write resolves through, so a staged scope and a
// scoped local launch cannot disagree on the shape.
func scopeDiscoveredSkillRel(agent string) (string, bool) {
	var base func(string) string
	switch agent {
	case tmux.ProgramCodex:
		base = codexSkillsBase
	case tmux.ProgramGemini:
		base = geminiSkillsBase
	default:
		return "", false
	}
	return filepath.ToSlash(filepath.Join(base(""), afSkillDirName, "SKILL.md")), true
}

// swapSkillConsent is this swap's ONE answer to "may af manage the agent's
// config root?", read from the policy snapshot the in-sandbox agent-server
// acts under — never from the daemon's live config (#7644). The agent-server
// installs that snapshot at launch (--policy-file af-policy.json →
// InstallAgentPolicy → every LoadConfig it makes, including the relaunch this
// swap is about to run), and a swap does not refresh it, so staging from a
// fresh daemon-side read could act on a different answer than the relaunch —
// the flap #7644 names, in both directions.
//
// spec.AgentPolicy is the byte-exact copy provision shipped — what the server
// parsed. A workspace rebuilt from the session row after a daemon restart
// keeps no copy, so the file the server installed it from is read back over
// the session's own channel: the same file a later agent-server restart would
// re-install. An answer af cannot establish is UNKNOWN — on this side of the
// write it must never count as "yes" (the staged scope gets no skill), and
// the caller reports the loss in the swap's result rather than a log line
// alone.
func (w *sandboxWorkspace) swapSkillConsent(timeout time.Duration) (globalSkillConsent, error) {
	data := w.spec.AgentPolicy
	if len(data) == 0 {
		script := "cat " + shellQuote(w.PolicyPath())
		var out []byte
		var err error
		if ls, ok := w.shell.(limitedShell); ok {
			out, err = ls.RunLimited(timeout, script, nil, accountSyncMaxFileBytes)
		} else {
			out, err = w.shell.Run(timeout, script, nil, false)
			if err == nil && int64(len(out)) > accountSyncMaxFileBytes {
				err = ErrOutputOverLimit
			}
		}
		if err != nil {
			// The entry's reason is fixed daemon-local text: out is the host's
			// own reply — unbounded past the limit, arbitrary bytes, and ';'
			// could forge extra agent:file entries — so no host-authored bytes
			// may reach a skip entry, a row, or a warning (#7644 R1). The
			// underlying error still lands in the daemon log, with the bounded
			// stderr the sibling refusals carry.
			reason := w.PolicyPath() + " could not be read on the host"
			switch {
			case errors.Is(err, ErrOutputOverLimit):
				reason = w.PolicyPath() + " is larger than the bound af reads it under"
			case errors.Is(err, context.DeadlineExceeded):
				reason = w.PolicyPath() + " timed out while being read"
			}
			if detail := accountReadBackStderr(err); detail != "" {
				log.WarningLog.Printf("account swap: the consent snapshot could not be read: %v: %s", err, detail)
			} else {
				log.WarningLog.Printf("account swap: the consent snapshot could not be read: %v", err)
			}
			return globalSkillUnknown, fmt.Errorf("af could not confirm whether the sandbox's operator policy grants global_agent_skills: %s", reason)
		}
		data = out
	}
	policy, err := config.ParseAgentPolicy(data)
	if err != nil {
		log.WarningLog.Printf("account swap: the consent snapshot could not be used: %v", err)
		return globalSkillUnknown, fmt.Errorf("af could not confirm whether the sandbox's operator policy grants global_agent_skills: %s", policySnapshotRefusal(data, err))
	}
	if policy.Global.GlobalAgentSkills {
		return globalSkillGranted, nil
	}
	return globalSkillDeclined, nil
}

// policySnapshotRefusal renders the reason a policy snapshot could not be used
// as the consent answer, in fixed daemon-local words — ParseAgentPolicy's own
// message embeds the offending bytes (an unknown field's name is file content,
// and the host writes the file), so it is logged, never carried in a skip
// entry (#7644 R1). A version or schema this af does not know reads the same
// way as damage: the likelier story is that the snapshot was written by
// another af — a daemon restart onto a newer binary leaves the host's file at
// the old build's schema, the nightly upgrade case — and that is what the
// entry says (#7644 R2). The strict parse itself is not loosened.
func policySnapshotRefusal(data []byte, err error) string {
	var top any
	if json.Unmarshal(data, &top) != nil {
		return "the snapshot is not valid JSON"
	}
	var probe struct {
		Version int `json:"version"`
	}
	_ = json.Unmarshal(data, &probe)
	if probe.Version != config.AgentPolicyVersion {
		return fmt.Sprintf("the snapshot is from another af version (version %d; this af reads %d)", probe.Version, config.AgentPolicyVersion)
	}
	if strings.Contains(err.Error(), "unknown field") {
		return "the snapshot is from another af version"
	}
	return "the snapshot is not valid"
}

// AccountScopeAgentEnv names the variable the launch's identity file sets for an
// account-scoped sandbox: the agent whose account the synced scope belongs to. The
// in-sandbox agent-server reads it to know it must prove executable attribution
// before it starts anything. It is carried to the agent-server only — never named
// to the pane filter — so no agent ever sees it.
const AccountScopeAgentEnv = "AF_ACCOUNT_SCOPE_AGENT"

// RequireAttributedAccountProgram is the host-side half of "af never hands an
// account to a program it did not choose" (#5571 W7.4). Proving the command's
// SHAPE is not enough when the binary that runs is a different one: a bare name is
// resolved on the host, and a relative PATH entry (a repository's own bin/) makes
// that lookup undecidable until the pane's working directory is known — so the
// resolver leaves the name bare and the pane's shell would pick whatever the
// workspace contains.
//
// An account-scoped agent-server therefore starts only when the resolved command's
// executable is an ABSOLUTE path to an executable file named for the agent — the
// exact path the pane will exec — and otherwise refuses, before any pane exists
// and before the scope can reach one. The host user's own absolute PATH entries are
// their choice (sessions on one host share its user, settled decision 3); a
// workspace-relative entry is not.
func RequireAttributedAccountProgram(command, agent string) error {
	exe, err := sessionenv.LocateProgramExecutable(command)
	if err != nil || exe.Opaque || exe.PATHDynamic {
		return fmt.Errorf("account-scoped %s: af cannot attribute the executable of %q, so the account is not passed to it", agent, command)
	}
	name := exe.Name
	if !strings.HasPrefix(name, "/") {
		return fmt.Errorf("account-scoped %s: %q did not resolve to an absolute path on this host (a relative or empty PATH entry, such as a repository's bin/, is searched first), so af cannot attribute the executable and does not pass the account to it; "+
			"put an absolute directory first on the login PATH or remove the relative entry", agent, name)
	}
	if filepath.Base(name) != agent {
		return fmt.Errorf("account-scoped %s: the resolved executable %q is not named %q, so af cannot attribute it", agent, name, agent)
	}
	if !pushcred.ExecutableFile(name) {
		return fmt.Errorf("account-scoped %s: the resolved executable %q is not an executable file for this user", agent, name)
	}
	return nil
}
