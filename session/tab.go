package session

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// newTabID mints a stable, collision-free identity for a tab (#1738). Unlike a
// tab's ordinal position (which shifts on a reorder/close) or its name
// (which is reused on close+recreate — a fresh "shell" after the old one is
// gone), this id is minted once at creation, persisted, and never reused, so a
// stream or pane binding keyed on it can never misroute to a different tab after
// the tab list changes. It is a package var so tests can inject deterministic
// ids. crypto/rand is the entropy source; on the (near-impossible) read failure
// it falls back to a timestamp-derived value so tab creation never blocks on
// entropy — still unique per call in practice. 16 hex chars (64 bits) is ample
// for the handful of tabs an instance ever holds and keeps the id compact in a
// ?tab_id= query string.
var newTabID = func() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", b[:])
}

// agentTabName is the canonical name of the default Agent tab — the handle a
// user types (`--name agent`), not the label the UI shows (which is "Agent";
// see TabLabel).
const agentTabName = "agent"

// shellTabName is the canonical name of the first Shell tab — the on-demand
// per-instance terminal session ('t' / `af sessions tab-create`). The handle a
// user types (`--name shell`), not the label the UI shows (which is "Terminal";
// see TabLabel).
const shellTabName = "shell"

// webTabName is the default canonical name of a web/iframe tab ('web', then
// 'web-2', … on collision). Created via `af sessions tab-create --kind web`. For
// web tabs the label equals the name (see TabLabel).
const webTabName = "web"

// vscodeTabName is the default canonical name of a VS Code tab ('vscode', then
// 'vscode-2', … on collision). Created via `af sessions tab-create --kind vscode`
// or the web UI's + New tab flow. For vscode tabs the label equals the name (see
// TabLabel).
const vscodeTabName = "vscode"

// docsTabName is the default canonical name of a proposal Docs tab ('docs',
// then 'docs-2', … on collision).
const docsTabName = "docs"

// processTabName is the fallback canonical name of a CLI-spawned Process tab —
// used when neither --name nor the command's first word yields a usable token
// (see processTabBaseName). It is also the kind's wire spelling in `kind_name`;
// unlike shell/web/vscode it is NOT a `--kind` value, because a process tab is
// what the default request makes when given a command (see tabKindVocabulary).
const processTabName = "process"

// tmuxTabSeparator joins an instance's agent tmux session name to a tab's name
// to derive that tab's own tmux session name (af_<repoHash>_<title>__<tab>).
// Deterministic so a tab's session is collision-free across instances and
// restorable by exact name across a restart. It is also the token boundary
// tabTmuxToken splits on to recover the name a live session was derived from,
// which a rename decouples from the tab's current name.
const tmuxTabSeparator = "__"

// There is deliberately no cap on tabs per instance (#3023).
//
// #930 PR 4 set one at 9 to match the 1-9 number-key jump range, so every tab was
// reachable by a single key. That reasoning made the KEYBOARD the limit on the
// DATA: a session could not hold a tenth tab because there was no tenth number key
// to jump to it with. Reaching a tab is a navigation problem (#3021); refusing to
// create it is a different and worse answer, and it is the one users hit.
//
// Anything that renders a roster therefore has to cope with an arbitrary count
// rather than assume it fits — see the web tab bar, which scrolls.

// TabKind enumerates the categories of roster entry a Tab can be (the #930
// ephemeral-tabs epic). Not every kind owns a process: web tabs have none, and
// a VS Code tab references a session-shared daemon-managed one — see HasTmux
// and TabKindRequires.
type TabKind int

const (
	// TabKindAgent is the agent session: the resolved agent program with
	// system-prompt injection and trust-prompt handling. Exactly one
	// per instance today, at Tabs[0].
	TabKindAgent TabKind = iota
	// TabKindShell is a plain $SHELL session in the worktree — the
	// human-spawned terminal tab (spawned via tab_spawn.go).
	TabKindShell
	// TabKindProcess runs an arbitrary command in the worktree — the
	// CLI-spawned tab (spawned via tab_spawn.go).
	TabKindProcess
	// TabKindWeb is a URL/iframe tab: it has NO tmux PTY and no process. It
	// carries a target URL (a loopback dev-server address the daemon
	// reverse-proxies, or an external absolute URL the web UI iframes directly)
	// so an agent can inject a live browser view into the user's screen. Rendered
	// as an iframe in the web UI and as a placeholder in the TUI (which cannot
	// render a browser). Created only through `af sessions tab-create --kind web`
	// / the CreateTab API — never a TUI hotkey.
	TabKindWeb
	// TabKindVSCode is a VS Code editor tab: a full code-server (or
	// openvscode-server) editor rooted at the session's WORKTREE, rendered as an
	// iframe in the web UI and as a placeholder in the TUI.
	//
	// Like TabKindWeb it has NO tmux PTY, and — deliberately — no URL either. The
	// editor process is DAEMON-managed and keyed by SESSION, not by tab: one
	// code-server per session, shared by every vscode tab in it, spawned lazily on
	// loopback with an EPHEMERAL port. Persisting a URL would therefore bake in a
	// port that is stale the moment the daemon restarts, so the target is resolved
	// dynamically at proxy time (Manager.WebTabTarget), which is also what makes
	// restore-then-respawn-lazily work with no stored state.
	//
	// Created through `af sessions tab-create --kind vscode` / the CreateTab API /
	// the web UI's + New tab flow — never a TUI hotkey. The target is ALWAYS the
	// session's worktree, so unlike a web tab it takes no --url/--port.
	TabKindVSCode
	// TabKindDocs is a proposal's Docs tab: the web UI's markdown editor for the
	// proposal named by Tab.Proposal. It has no tmux PTY and no URL, and the TUI
	// shows a placeholder, because the editor is web only.
	TabKindDocs
)

// HasTmux reports whether a tab of this kind owns a tmux PTY session — i.e.
// whether its persisted TmuxName is expected to be non-empty.
//
// Agent, shell, and process tabs run a real process behind a PTY. Web and vscode
// tabs are pure PROJECTIONS (an iframe target; a daemon-managed per-session
// code-server resolved at proxy time) and deliberately hold none. That property
// was stated only in the prose above, so every site that meets a tmux-less tab had
// to re-derive it from an empty TmuxName — and reading "" as "this tab's session
// is missing" rather than "this kind never had one" is what made an out-of-band
// web tab invisible in a running TUI (post-merge Codex finding on #1815). This is
// the single place that answers it.
//
// An unrecognized kind answers true: a tab claiming a process whose session can't
// be found is skipped by its caller, which is the conservative failure (a tab that
// doesn't show) rather than materializing a terminal tab with no PTY behind it.
func (k TabKind) HasTmux() bool {
	switch k {
	case TabKindWeb, TabKindVSCode, TabKindDocs:
		return false
	default:
		return true
	}
}

// TabKindNeed states what a tab kind needs from the session's WORKSPACE. It is
// the predicate the tab gates test, replacing "is this session off-box?" — that
// question has the wrong shape, because it refuses tab kinds that need nothing
// from the workspace and it explains every refusal in terms of a worktree some
// kinds never touch (#3053).
//
// Keeping the classification in one exported place is what stops the gates from
// drifting apart, the same reason TabKindRenameable exists. A NEW tab kind is
// classified here once and every gate follows; the default is the conservative
// one, so a kind nobody classified is treated as spawning a process rather than
// silently admitted everywhere.
type TabKindNeed int

const (
	// TabNeedsMetadataOnly: the tab is a name and at most a URL. It spawns
	// nothing and reads nothing, so it works on every backend.
	TabNeedsMetadataOnly TabKindNeed = iota
	// TabNeedsLocalWorktreeRead: no process, but the DAEMON must be able to read
	// the workspace on its own filesystem — the vscode tab's editor is rooted at
	// the worktree path. Off-box workspaces cannot serve this yet (#3054).
	TabNeedsLocalWorktreeRead
	// TabNeedsLocalProcess: the tab runs a process behind a PTY in the local
	// worktree, which an off-box workspace has no way to provide.
	TabNeedsLocalProcess
)

// TabKindRequires classifies a tab kind by what it needs from the workspace.
//
// An unrecognized kind answers TabNeedsLocalProcess: refusing a tab that might
// have worked is recoverable, while admitting one that needs a worktree it does
// not have fails later and further from the cause.
func TabKindRequires(kind TabKind) TabKindNeed {
	switch kind {
	case TabKindWeb, TabKindDocs:
		return TabNeedsMetadataOnly
	case TabKindVSCode:
		return TabNeedsLocalWorktreeRead
	default:
		return TabNeedsLocalProcess
	}
}

// TabExit records how a process tab's command ended (#4479). Either af saw the
// pane dead and stamped the exit status and death time tmux reported, or af
// stopped the command itself and StoppedBy says why. It is never inferred from
// the session's absence. Status is meaningful only when StatusKnown: a signal
// death, or a tmux too old to report the code, still proves the command
// finished.
type TabExit struct {
	Status      int
	StatusKnown bool
	At          time.Time
	// StoppedBy is empty when the command exited on its own. Otherwise it is one
	// of the TabStoppedBy* values, and At is when af stopped it.
	StoppedBy string
}

// Why af stopped a process tab's still-running command (#4506 review). A
// process command is never re-run, so the row has to say why it went inert.
const (
	// TabStoppedByAccountScope: the pane was started before the session's
	// account scope, or under another account, so restore stopped it rather
	// than leave it running on the wrong identity.
	TabStoppedByAccountScope = "account-scope"
	// TabStoppedByAccountSwap: an account swap stopped it with the rest of the
	// session's panes.
	TabStoppedByAccountSwap = "account-swap"
	// TabStoppedByWorktreeRebuild: a worktree rebuild made the pane's cwd a
	// deleted inode, so recovery stopped it rather than leave a running
	// command bound to a checkout it can never be inside (#5370).
	TabStoppedByWorktreeRebuild = "worktree-rebuild"
)

// tabExitFromData and data convert between Tab.Exit and its wire form; nil
// maps to nil both ways. Every roster rebuild — load, reconcile, the root
// heal's carry — goes through them, so none can drop the field (#4506 review).
func tabExitFromData(d *TabExitData) *TabExit {
	if d == nil {
		return nil
	}
	return &TabExit{Status: d.Status, StatusKnown: d.StatusKnown, At: d.At, StoppedBy: d.StoppedBy}
}

func (e *TabExit) data() *TabExitData {
	if e == nil {
		return nil
	}
	return &TabExitData{Status: e.Status, StatusKnown: e.StatusKnown, At: e.At, StoppedBy: e.StoppedBy}
}

// Tab is one slot in an instance's tab roster (#930): the Agent tab at Tabs[0]
// and any shell/process tabs each run a process backed by their own tmux
// session, while web and VS Code tabs carry no tmux PTY (TabKind.HasTmux). The
// instance's tmux-touching methods route through it; lifecycle lives in
// tab_spawn.go (create) and tab_close.go (close), and each tab persists as a
// TabData record (storage.go).
type Tab struct {
	// ID is the tab's stable identity (#1738), minted at creation and persisted.
	// It is the collision-proof key streams and pane bindings address the tab by —
	// unlike the ordinal position (shifts on reorder/close) or the name
	// (reused on close+recreate). Empty only for a legacy persisted tab written
	// before #1738, which restoreLocalTabs backfills with a fresh id on load.
	ID string
	// Name is the tab's canonical handle: the stable, human-typable string a user
	// addresses it by (`agent`, `shell`, `btop`, or a name set at create/rename),
	// unique within the instance. It is what every tab verb resolves against
	// (`--name`, via TabMatches), alongside the stable ID above.
	//
	// It is NOT the display label. What the UI renders is TabLabel, a
	// presentation-only string that name-based CLI and wire operations never
	// resolve against — the two deliberately differ for agent/shell tabs (named
	// `agent`/`shell`, shown as "Agent"/"Terminal"). The TUI jump prompt also
	// accepts that visible label as a local convenience, without changing this
	// canonical handle. This field's doc once claimed to be "the display label";
	// that confusion was #1986, and the split into Name (the one handle) and
	// TabLabel (the one display string) is its resolution.
	Name string
	// Kind selects the tab's process behavior.
	Kind TabKind
	// Command is the process to run; empty means the kind's default. Unused in
	// PR 1 — the agent program is still resolved by the local backend.
	Command string
	// URL is the target of a TabKindWeb tab: a normalized absolute URL, either a
	// loopback dev-server address (http://localhost:PORT) the daemon
	// reverse-proxies, or an external absolute URL the web UI iframes directly.
	// Empty for every other kind.
	URL string
	// Proposal is the slug a TabKindDocs tab edits. Empty for every other kind.
	Proposal string
	// Conversation is the provider-specific id that resumes this tab's agent
	// conversation exactly. Empty means recovery falls back to the provider's
	// existing latest-session behavior.
	Conversation AgentConversationData
	// Handoffs is the append-only record of agent swaps on this tab (#2013),
	// oldest first. Empty for the overwhelming majority of tabs — a session that
	// was never handed off.
	//
	// It is the tab's history, and Conversation is only its present. A swap
	// overwrites Conversation with the incoming agent's id, so without this list
	// the outgoing agent's conversation would be unrecoverable and a hand-back
	// could only reach that provider's latest-session fallback. Each entry also
	// pins the branch tip at swap time, which is what makes per-agent attribution
	// a checkable git range.
	Handoffs []AgentHandoff
	// Exit is the recorded finish of a process tab's command (#4479): the
	// status and time af observed the pane dead. nil while the command is
	// running, was never observed to exit, or the tab is not a process tab —
	// a nil Exit never claims the command is still live, it claims nothing.
	// It is what lets restore treat "session gone" as finished evidence
	// instead of a command to re-execute.
	Exit *TabExit
	// gen is this incarnation's identity (see TabData.Gen). Not persisted: it
	// scopes a live process, and a restart that loses the process loses it too.
	gen string
	// launches counts how many runtimes af has launched for this tab on this
	// daemon — bumped by recordSiblingLaunch on every (re)spawn, even one that
	// reuses the tmux handle (#386). recordTabExit's launch fence compares it
	// against the count captured with the probed handle so a probe that ran
	// before a respawn cannot stamp or clear evidence onto the live
	// replacement (#7944 N2). Not persisted: like gen it scopes a live process.
	launches int
	// sandboxTmux is the tmux session the sandbox spawned for this off-box tab,
	// as the sandbox reported it at create. The daemon holds no tmux binding for
	// such a tab (tmux stays nil); the name is what a restarted agent-server is
	// handed to rebind the survivor (W1.4, #6162). Persisted as TabData.SandboxTmux.
	sandboxTmux string
	// restoreState is where an off-box tab stands after an agent-server restart:
	// restored (zero), confirmed gone, or unknown (see restore_tabs.go).
	// Persisted as TabData.RestoreState.
	restoreState TabRestoreState
	// tmux is the tab's tmux session. nil until the instance is started, and
	// always nil for remote/hook-backed instances, which drive their agent
	// session through hook commands rather than a local tmux session.
	tmux *tmux.TmuxSession
	// accountScope is the account af launched this tab's pane under, or "" when
	// af launched it on the ambient identity or never recorded one (a row
	// written before #4506). It is the persisted provenance that decides
	// accountScopeProvenanceUnknown at load.
	accountScope string
	// accountScopeProvenanceUnknown marks a tmux-backed sibling reconstructed
	// from disk whose recorded launch account is not the session's account. Its
	// still-live pane may predate account scoping, so the first restore must stop
	// it before the handle can be treated as scoped. A tab af launched under the
	// session's account leaves it false and survives restarts (#4506 review).
	accountScopeProvenanceUnknown bool
	// inert marks a process tab whose session restore found definitively
	// absent. Nothing respawns a process tab, so it stays that way for this
	// daemon's lifetime, and an account swap has no pane of it to observe
	// (#4506 review).
	inert bool
}

// siblingScopeUnknown decides accountScopeProvenanceUnknown for a sibling
// rebuilt from its record: only a pane af did not record launching under the
// session's current account needs the stop.
func siblingScopeUnknown(sessionAccount, recordedScope string) bool {
	return sessionAccount != "" && recordedScope != sessionAccount
}

// newAgentTab returns the single Agent-kind tab that wraps an instance's tmux
// session.
func newAgentTab(ts *tmux.TmuxSession) *Tab {
	return &Tab{ID: newTabID(), Name: agentTabName, Kind: TabKindAgent, tmux: ts}
}

// newShellTab returns a Shell-kind tab named "shell" wrapping the given tmux
// session (a $SHELL process in the worktree). Shell tabs are created on demand
// ('t' / `af sessions tab-create`) — a fresh instance holds only its agent tab
// (#1100); the only automatic use is setupTabs replacing a persisted shell tab
// that restored dead (#991).
func newShellTab(ts *tmux.TmuxSession) *Tab {
	return &Tab{ID: newTabID(), Name: shellTabName, Kind: TabKindShell, tmux: ts, gen: newTabID()}
}

// newRemoteAgentTab returns the Agent tab for a remote/hook-backed instance
// (#930 PR 6). Like every remote tab it carries no tmux session: the agent
// surface is driven through the off-box AgentServer's WS stream, not a local
// tmux session. It lets off-box instances use the same Tabs list as local ones.
func newRemoteAgentTab() *Tab {
	return &Tab{ID: newTabID(), Name: agentTabName, Kind: TabKindAgent}
}

// seedRemoteAgentTabLocked puts the agent tab in slot 0 of an empty off-box
// roster, carrying the reload's recorded resume handle onto it (#5826). It is
// the one seeder every path that returns a remote runtime to service shares,
// so a live remote session cannot be left with the empty roster every tab
// admission refuses (#8561). Reports whether it seeded. Caller holds i.mu.
func (i *Instance) seedRemoteAgentTabLocked() bool {
	if len(i.Tabs) != 0 {
		return false
	}
	i.Tabs = []*Tab{newRemoteAgentTab()}
	i.touchLocked()
	if i.reportedConversation.HasID() && i.setAgentConversationLocked(i.reportedConversation) {
		// Reported before the tab existed to hold it: still owes a durable write.
		i.conversationUnpersisted = true
	}
	return true
}

// newWebTab returns a TabKindWeb tab pointing at url. It carries no tmux
// session (web tabs have no PTY): the target is rendered as an iframe in the web
// UI and as a placeholder in the TUI. The caller sets a unique name.
func newWebTab(url string) *Tab {
	return &Tab{ID: newTabID(), Name: webTabName, Kind: TabKindWeb, URL: url}
}

// newVSCodeTab returns a TabKindVSCode tab. It carries neither a tmux session nor
// a URL: the editor is a daemon-managed per-session code-server whose loopback
// address is resolved at proxy time (see TabKindVSCode). The caller sets a
// unique name.
func newVSCodeTab() *Tab {
	return &Tab{ID: newTabID(), Name: vscodeTabName, Kind: TabKindVSCode}
}

// newDocsTab returns a TabKindDocs tab for proposal slug. The caller sets a
// unique name.
func newDocsTab(slug string) *Tab {
	return &Tab{ID: newTabID(), Name: docsTabName, Kind: TabKindDocs, Proposal: slug}
}

// tabKindVocabulary is the canonical TabKind ↔ name table, in enum order. It is
// the SINGLE source of truth for those words: `tabs[].kind_name`
// (session/state_names.go), `tab_kinds[].kind`, the `--kind` flag, and
// CreateTabRequest.Kind all resolve through it, so the payload cannot spell a
// kind one way in one array and another way eleven lines below (#3631).
//
// creatable marks the subset a client may NAME in a create request. Agent is not
// creatable — a session's agent tab is made with the session — so offering it
// would invite a control with no call behind it. Process has no `--kind`
// spelling either: a process tab is what the default request makes when given a
// command. Both still have a NAME, because both still appear in `tabs[].kind`
// and a payload that refuses to spell a value it emits is the defect this table
// closes.
var tabKindVocabulary = []struct {
	kind      TabKind
	name      string
	creatable bool
}{
	{TabKindAgent, agentTabName, false},
	{TabKindShell, shellTabName, true},
	{TabKindProcess, processTabName, false},
	{TabKindWeb, webTabName, true},
	{TabKindVSCode, vscodeTabName, true},
	{TabKindDocs, docsTabName, true},
}

var tabKindNameByKind = func() map[TabKind]string {
	out := make(map[TabKind]string, len(tabKindVocabulary))
	for _, entry := range tabKindVocabulary {
		out[entry.kind] = entry.name
	}
	return out
}()

// tabKindNames maps the CreateTabRequest.Kind / `--kind` wire value to the
// TabKind it selects: the creatable half of tabKindVocabulary, inverted. The CLI
// (api/sessions_tabs.go) validates against it and the daemon
// (daemon/manager_tabs.go) dispatches on it, so the two can no longer drift into
// the state where a kind the CLI accepts is one the daemon rejects.
//
// An empty kind is deliberately absent: it is not a kind but the DEFAULT
// (shell-or-process, chosen by the request's Shell flag), so callers handle "" on
// its own before consulting this map. "shell" is the canonical explicit spelling
// for the same shell path Shell=true selects; "Terminal" remains its
// presentation-only label (TabLabel), not a second wire identifier.
var tabKindNames = func() map[string]TabKind {
	out := make(map[string]TabKind, len(tabKindVocabulary))
	for _, entry := range tabKindVocabulary {
		if entry.creatable {
			out[entry.name] = entry.kind
		}
	}
	return out
}()

// TabKindName returns the wire name of a TabKind — the same word
// `tab_kinds[].kind` and `--kind` use, for the kinds that have one there, and
// the honest spelling of the two that do not (agent, process). It returns "" for
// a value this binary does not recognize, so a record written by a newer af
// reports no name rather than a wrong one.
func TabKindName(k TabKind) string {
	return tabKindNameByKind[k]
}

// ParseTabKindName resolves a `--kind` / CreateTabRequest.Kind wire value to its
// TabKind. ok is false for any unknown value AND for the empty string, which is
// the caller's shell/process default rather than a kind.
func ParseTabKindName(name string) (kind TabKind, ok bool) {
	k, ok := tabKindNames[name]
	return k, ok
}

// TabKindNameList returns the sorted `--kind` values that select an explicit tab
// kind, for help text and "expected one of …" error messages, so those strings
// are generated from the vocabulary rather than hand-maintained beside it.
func TabKindNameList() []string {
	names := make([]string, 0, len(tabKindNames))
	for name := range tabKindNames {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// tabKindForData clamps a persisted TabKind to a known value, defaulting to
// TabKindShell for any unexpected value written by a newer binary so a forward-
// incompatible record degrades to a plain shell tab rather than an agent tab.
func tabKindForData(k TabKind) TabKind {
	switch k {
	case TabKindAgent, TabKindShell, TabKindProcess, TabKindWeb, TabKindVSCode, TabKindDocs:
		return k
	default:
		return TabKindShell
	}
}

// TabLabel returns the presentation-only string a user SEES for a tab — its
// display label. It is NEVER a persisted or wire identifier: TabMatches and the
// name-based CLI verbs key on Name alone, which is exactly what frees the label
// to be a prettier, non-unique string than the canonical Name. The TUI's
// jump-to-tab prompt accepts the visible label as a UI-local alias. Agent and shell tabs
// render fixed labels ("Agent", "Terminal") that are deliberately not their
// names (`agent`/`shell`). Web and VS Code tabs likewise use their proper display
// labels when Name is empty or still carries the kind-string default written by
// creation; an explicit custom name wins.
//
// This is the #1986 split: Name is the canonical handle, the label is the one
// string a user reads, and they are allowed to differ because the label carries
// no persisted identity. It lives beside the Tab type — not in the TUI — so the
// definition of "what a user reads" sits next to Name, the definition of "what a
// user types": whenever the two differ, TabIdentifiers surfaces the label in a
// "no tab named …" error, so a user who read "Terminal" off the bar is told the
// real name `shell` rather than left to guess it. That discoverability is what
// replaces the label-as-alias #1937 shipped (#1984): the label never resolves,
// but it is never a dead end either.
func TabLabel(t *Tab) string {
	if t == nil {
		return ""
	}
	switch t.Kind {
	case TabKindAgent:
		return "Agent"
	case TabKindShell:
		return "Terminal"
	case TabKindWeb:
		if t.Name != "" && t.Name != webTabName {
			return t.Name
		}
		return "Web"
	case TabKindVSCode:
		if t.Name != "" && t.Name != vscodeTabName {
			return t.Name
		}
		return "VS Code"
	case TabKindDocs:
		if t.Name != "" && t.Name != docsTabName {
			return t.Name
		}
		return "Proposal"
	default:
		if t.Name != "" {
			return t.Name
		}
		return "Tab"
	}
}

// TabMatches reports whether token identifies this tab. It keys on the canonical
// Name ONLY: the display label (TabLabel) is presentation and is never a CLI or
// wire identifier (#1986). The TUI jump prompt deliberately offers the one
// UI-local exception, resolving the visible label without changing TabMatches or
// the public name contract. For name-based callers, TabIdentifiers includes a
// differing label in the resulting "no tab named …" error so the user learns the
// real name to type (the discoverability half of #1984).
func TabMatches(t *Tab, token string) bool {
	if t == nil || token == "" {
		return false
	}
	return t.Name == token
}

// Sentinel misses from ResolveTabIndex. They are values rather than formatted
// strings because the CALLER owns the message: the daemon names the session and
// lists the tabs that exist, the CLI says which flag was wrong. Only the RULE is
// shared.
var (
	// ErrTabIDNotFound: a stable id was supplied and is not in the roster.
	ErrTabIDNotFound = errors.New("no tab with that id")
	// ErrTabNameNotFound: a name was supplied and matches no tab.
	ErrTabNameNotFound = errors.New("no tab with that name")
	// ErrTabIndexOutOfRange: no id or name was supplied and the ordinal is not a slot.
	ErrTabIndexOutOfRange = errors.New("tab index out of range")
)

// ResolveTabIndex resolves which tab of tabs a caller addresses, in the
// repo-wide precedence every tab verb shares: the stable tabID first, then
// tabName, then the ordinal tabIndex.
//
// The id comes first because it is the only handle that is not REUSABLE (#1929).
// A name is freed by a close and handed to the next tab that asks for it; an
// ordinal shifts on every close and reorder. So a client that resolved a tab and
// then sends its name is asking for "whatever is called that NOW", which after a
// concurrent close+create or rename is a different tab — and a name-keyed
// resolve does not fail, it succeeds on the wrong tab.
//
// A non-empty id or name that does not resolve is REFUSED, never fallen back to
// the ordinal. That is the #1779/#1929 rule: falling back would address whatever
// tab has since taken the slot — the precise misroute the stable id exists to
// prevent, wearing a backward-compatible face. The ordinal is used ONLY when
// neither an id nor a name was supplied.
//
// This lives beside the Tab type rather than in the daemon because the daemon is
// no longer the only resolver: `af sessions preview` reads a tab on the LOCAL
// path without going through a daemon RPC at all (#1948), and a second copy of
// the precedence is how the two would drift into disagreeing about what
// `--tab-name` means.
func ResolveTabIndex(tabs []*Tab, tabID, tabName string, tabIndex int) (int, error) {
	if tabID != "" {
		for i, tab := range tabs {
			if tab.ID == tabID {
				return i, nil
			}
		}
		return 0, ErrTabIDNotFound
	}
	if tabName != "" {
		for i, tab := range tabs {
			if TabMatches(tab, tabName) {
				return i, nil
			}
		}
		return 0, ErrTabNameNotFound
	}
	if tabIndex < 0 || tabIndex >= len(tabs) {
		return 0, ErrTabIndexOutOfRange
	}
	return tabIndex, nil
}

// tabIndexByIDLocked resolves id against i.Tabs while the caller holds i.mu.
// Returning an index is safe only inside that same critical section; callers
// must finish selecting or mutating the target before releasing the lock.
func (i *Instance) tabIndexByIDLocked(id string) (int, bool) {
	if id == "" {
		return 0, false
	}
	for idx, tab := range i.Tabs {
		if tab.ID == id {
			return idx, true
		}
	}
	return 0, false
}

// TabIdentifiers renders a tab as the strings that help a user address it in an
// error: its canonical Name, plus the label the UI shows when that differs.
// Because name-based CLI and wire callers accept only Name (TabMatches keys on
// it), naming the label here lets a user who read "Terminal" off the bar find the
// `shell` those callers require. The TUI jump prompt separately accepts the label
// as a local alias. Used to make "no tab named X" list the valid options instead
// of asserting an absence the user can see is false.
func TabIdentifiers(t *Tab) string {
	if t == nil {
		return ""
	}
	if label := TabLabel(t); label != t.Name {
		return fmt.Sprintf("%q (shown as %q)", t.Name, label)
	}
	return fmt.Sprintf("%q", t.Name)
}

// tabProgram resolves the program a tab's tmux session runs, by kind: the agent
// program for Agent tabs, $SHELL for Shell tabs, and the explicit command for
// Process tabs (falling back to $SHELL when empty).
func tabProgram(kind TabKind, command, agentProgram string) string {
	switch kind {
	case TabKindAgent:
		return agentProgram
	case TabKindProcess:
		if command != "" {
			return command
		}
		return defaultShell()
	default:
		return defaultShell()
	}
}

// defaultShell returns the user's $SHELL, falling back to /bin/sh — exactly the
// resolution the old UI terminal cache used (ui/terminal.go) before the shell
// tab was promoted onto the Instance.
func defaultShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return shell
}

// tabKindAllowances projects RefuseTabKind across every creatable kind, so a
// client can offer exactly what the daemon would accept.
//
// The agent kind is absent deliberately: it is not creatable — a session's agent
// tab is made with the session — so including it would invite a client to offer a
// control that has no call behind it.
//
// It answers the MENU-level question — may this session gain a tab of this kind at
// all. For web, that means whether ANY target is admissible, so the projection
// asks about a reserved external HTTPS origin. No user target exists when the
// client decides whether to offer the kind, and passing "" would accidentally
// ask the sharper submit-time question "is this external URL HTTPS?". The create
// path still re-asks with the real target and can refuse HTTP, loopback, or an
// invalid authority without hiding the entire web-tab affordance.
const tabKindAllowanceExternalWebTarget = "https://example.invalid"

func tabKindAllowances(c Capabilities) []TabKindAllowance {
	// Every Kind here must be SUBMIT-READY: a value a client can put straight into
	// CreateTabRequest.Kind. That rules out "process", which has no --kind spelling
	// — a process tab is what the default request makes when given a command — so
	// projecting it would hand clients an identifier ParseTabKindName rejects.
	//
	// Nothing is under-reported by leaving it out. TabKindRequires classifies shell
	// and process identically (TabNeedsLocalProcess), so their verdicts are equal by
	// construction, and a client deciding whether it may create a process tab reads
	// the shell entry. That is a property of the classification rather than a
	// convenience, so it cannot quietly stop being true.
	names := TabKindNameList()
	out := make([]TabKindAllowance, 0, len(names))
	for _, name := range names {
		kind, ok := ParseTabKindName(name)
		if !ok || kind == TabKindAgent {
			continue
		}
		allowance := TabKindAllowance{Kind: name, Allowed: true}
		target := ""
		if kind == TabKindWeb {
			target = tabKindAllowanceExternalWebTarget
		}
		if err := c.RefuseTabKind(kind, target); err != nil {
			allowance.Allowed = false
			allowance.Reason = err.Error()
		}
		out = append(out, allowance)
	}
	return out
}

// appendPendingMetadataTabsLocked drains tabs staged by a sandbox restore onto the
// roster, AFTER the backend has seeded the agent tab.
//
// The staging exists for that ordering. remoteAgentBackend.Launch seeds an agent
// tab only when the roster is EMPTY, so writing restored tabs into Tabs at load
// time stops it seeding and leaves a web tab at index 0 — the slot that is
// unclosable and that the PTY stream targets, so every consumer would read it as
// the agent. Restoring into a staging field and draining here keeps the agent
// first without either side needing to know about the other's ordering (#3062).
//
// One-shot: a retried launch of the same object must not append twice.
// Caller holds i.mu.
func (i *Instance) appendPendingMetadataTabsLocked() {
	pending := i.pendingMetadataTabs
	i.pendingMetadataTabs = nil
	for _, td := range pending {
		if isRestorableRow(td) {
			continue // a dead sandbox's terminal: only a reattach hands it back (#6162)
		}
		id := td.ID
		if id == "" {
			// Rollforward, as restoreLocalTabs does: a row persisted before #1738 has
			// no id and must be addressable by a stable one from this load forward.
			id = newTabID()
		}
		i.Tabs = append(i.Tabs, &Tab{ID: id, Name: td.Name, Kind: tabKindForData(td.Kind), URL: td.URL, Proposal: td.Proposal})
		i.touchLocked()
	}
}
