package bugreport

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/credscrub"
	"github.com/sachiniyer/agent-factory/internal/programprivacy"
	"github.com/sachiniyer/agent-factory/internal/redactspan"
	"github.com/sachiniyer/agent-factory/internal/redactx"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// Redaction markers. `redactedMarker` replaces a whole free-text field the
// policy always drops (session titles, session prompts, task prompts, tab commands);
// `secretMarker` replaces a substring a best-effort pattern flagged as a
// credential inside otherwise-kept text (log lines, config values).
const (
	redactedMarker = credscrub.RedactedMarker
	secretMarker   = credscrub.SecretMarker
	userMarker     = "[user]"
)

// afTmuxSessionName matches a repo-scoped af tmux session name
// (af_<8 hex>_<title>, incl. any __tab / _paste suffix). The <title> segment is
// the sanitized, whitespace-stripped session title, so it leaks the same
// free-text name the structured redactor already drops from InstanceData.TmuxName
// — but the daemon log tail is bundled verbatim and prints these names on nearly
// every line (e.g. "af_0f8fc14c_fix-1436"), reintroducing the #1533 leak class
// through the log blob (#1584). The title segment is a run of non-whitespace,
// non-':' characters: titles never contain whitespace (stripped at
// sanitization) and never contain ':' (rewritten to '_'), so ':' — a tmux
// window/pane ref or log delimiter — cleanly bounds the name without ever
// truncating a real title mid-way and leaving a fragment behind. Keys on the
// name *shape*, so it scrubs archived/killed sessions no live set still knows.
var afTmuxSessionName = regexp.MustCompile(`af_[0-9a-f]{8}_[^\s:]+`)

// taskStartedInstanceTitle and taskParkedInstanceTitle recognize the two legacy
// daemon log shapes that rendered a raw session title with %s. New logs use %q,
// but a bundled tail can contain lines written by an older binary. Match the
// legacy field by its fixed surrounding syntax so punctuation-only titles can
// be removed without treating "." or "/" as a global search pattern. The parked
// form keeps its diagnostic suffix; the started form owns the rest of its line.
var (
	taskStartedInstanceTitle = regexp.MustCompile(`(?m)(task \S+ started successfully as instance )[^\r\n]+$`)
	taskParkedInstanceTitle  = regexp.MustCompile(`(?m)(task \S+ parked at a usage limit as instance )(.+)(; waiting for the limit window to reset)$`)
)

// redactor holds the per-run redaction context — the home directory to
// collapse to "~", the username token(s) to blank to "[user]", and the path
// roots to name — resolved once so every section scrubs against the same
// values. Constructed with newRedactor() in production; tests build one
// directly with fixed values for deterministic assertions.
type redactor struct {
	home   string
	afHome string
	users  []string
	// tmuxNames and titles are the known session tmux names and raw session
	// titles gathered while redacting instances and tasks. scrubSessionTitles
	// uses titles for both structured task status strings and the verbatim log;
	// scrubLog additionally removes non-repo-scoped names (af_<title>, no hash,
	// which the afTmuxSessionName shape can't match) — closing the #1584 leak the
	// structured sections don't reach.
	tmuxNames map[string]struct{}
	titles    map[string]struct{}
	// accounts are the registered agent-account labels, read from the accounts
	// registry under the AF home once per run (see noteRegisteredAccounts). They
	// are gathered rather than derived from the records being redacted: a label
	// reaches the bundle through text no record owns — the daemon log tail, and
	// the config file that selects a default account — so the record set is not
	// the set that has to come out (#3871).
	accounts map[string]struct{}
	// roots are the absolute directories this run can name: the AF home, plus
	// each session's repo and worktree, gathered by noteSession before any record
	// is redacted. They are registered exactly the way titles are, and for the
	// same reason — the redactor already knows every instance it is redacting, so
	// it can name what those instances point at.
	roots []pathRoot
	// rootTokens dedupes registration by path. First token wins: a path
	// registered twice must not gain a second name.
	rootTokens map[string]string
	// repoRoots and worktreeRoots number the tokens within their kind.
	repoRoots     int
	worktreeRoots int
	// afHomeSpellings contains the admitted and physical spellings of AF home.
	// It is separate from the root token: first-token-wins may legitimately name
	// the same directory as a repo while its worktrees layout remains AF-owned.
	afHomeSpellings []string
	// worktreePathTitles are exact repo-root/title-segment pairs for the default
	// sibling layout. Unlike raw titles, these derived spellings are scrubbed only
	// in that path context, so an equal structural value elsewhere stays useful.
	worktreePathTitles map[worktreePathTitle]struct{}
	// worktreeSubdirectoryTitles are the standalone title-derived leaves used
	// only by legacy subdirectory restores with no persisted branch. They are
	// scrubbed solely below the registered AF-home worktrees directory.
	worktreeSubdirectoryTitles map[string]struct{}
	// engine is this run's share of the shared normalization stage
	// (internal/redactx): the transform registry plus this redactor's match
	// policy. Built lazily because tests construct redactor literals directly.
	engine *redactx.Engine
}

// stage returns the shared normalization engine carrying this redactor's
// match policy. The producer is what counts as secret on each decoded view;
// the engine owns which decodings are legal for that view's provenance.
func (r *redactor) stage() *redactx.Engine {
	if r.engine == nil {
		r.engine = &redactx.Engine{
			Produce: func(text string, prov redactx.Provenance) []redactspan.Span {
				return toSharedSpans(r.produceSpans(text, prov))
			},
			// A range a transform proved belongs to an encoding but could not
			// decode — a malformed opaque URI, an unparseable shell command — is
			// an unknown logical value and takes the whole-field marker.
			FailClosed: redactspan.Span{Replacement: redactedMarker, Priority: spanQuotedValue},
			Fallback:   redactedMarker,
		}
	}
	return r.engine
}

// newRedactor resolves the redaction context from the environment: the OS
// home directory, the current username (plus the home directory's base name,
// which is the username on a conventional layout), and the AF home.
//
// The AF home is resolved through config.GetConfigDir so this agrees with every
// other reader of AGENT_FACTORY_HOME. It matters most when that home is
// deliberately outside $HOME, which is exactly the layout the "$HOME collapses
// it" assumption fails on — but it is registered unconditionally, so a bundle
// names it the same way whatever the layout.
func newRedactor() *redactor {
	home, _ := os.UserHomeDir()
	var users []string
	if u, err := user.Current(); err == nil {
		users = appendUserToken(users, u.Username)
	}
	if home != "" {
		users = appendUserToken(users, filepath.Base(home))
	}
	r := &redactor{home: home, users: users}
	if afHome, err := config.GetConfigDir(); err == nil {
		r.noteAFHome(afHome)
	}
	return r
}

// appendUserToken adds a username token to the scrub list — BOTH the raw form and,
// when they differ, its lowercased form. The username scrub matches byte-exact, but
// the branch stored in instances.json is strings.ToLower(username)
// (config.BranchPrefix), so a mixed-case account ("Sachin.Iyer") would otherwise
// ship its lowercased branch prefix ("sachin.iyer/…") verbatim — the home-to-tilde
// collapse cannot catch it (different case, not a path). Registering both closes
// that leak for the same class as the non-word-boundary one (#2533).
func appendUserToken(users []string, name string) []string {
	name = strings.TrimSpace(name)
	for _, variant := range []string{name, strings.ToLower(name)} {
		users = addUserVariant(users, variant)
		// And the display spelling of each, for the same reason scrub() collapses
		// both spellings of $HOME: a username that is not valid UTF-8 reaches a
		// bundle through JSON, and through the archive warning's rewritten
		// retained root, as replacement characters. addUserVariant dedupes, so on
		// every ordinary account this adds nothing.
		users = addUserVariant(users, strings.ToValidUTF8(variant, "\uFFFD"))
	}
	return users
}

// addUserVariant adds one username spelling to the scrub list, skipping empties,
// path-ish junk, and tokens under 3 chars (too short to replace safely without
// mangling unrelated substrings), and deduping.
func addUserVariant(users []string, name string) []string {
	if len(name) < 3 || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return users
	}
	for _, existing := range users {
		if existing == name {
			return users
		}
	}
	return append(users, name)
}

// scrub is the catch-all text pass applied to every section: it removes PEM
// blocks and pattern-matched credentials, collapses every known path root — the
// AF home and each session's repo/worktree to its token, the home directory to
// "~" — removes title-derived segments in their registered sibling/subdirectory
// path context, and blanks account/username tokens. It does not match bare titles.
// All candidates are found before a replacement is applied, including inside
// valid Go-quoted values. It runs last over already field-redacted rendered
// content, so it is defense-in-depth, not the only line of defense. Encoded JSON
// uses scrubJSON so changed values are emitted in JSON rather than Go grammar.
func (r *redactor) scrub(s string) string {
	return r.scrubRecognizedText(s, redactionTextRendered)
}

// scrubUnstructured is the single sanitizer for a free-text scalar or blob
// before it is embedded in any bug-report rendering. In addition to scrub's
// credential/path policy, it removes every known representation of a session
// title. Keeping this separate from the generic pass is intentional: that same
// policy applies to JSON tokens, where treating a short title such as "id" as
// bare text would rewrite structural keys. Call this while the value is still a
// value; all later text/JSON renderings then inherit the safe form.
//
// Account labels take the OPPOSITE trade and are swept by the generic policy,
// keys and all. They have to be: scrubConfig owns the config document as a whole,
// so leaving labels out of that policy would leave one in the section that names
// the default account. What that costs is over-redaction for an operator who
// names an account after a config key — visible in a file they are told to read,
// and the safe direction for an artifact meant to be shared (#3871).
func (r *redactor) scrubUnstructured(s string) string {
	return r.scrubRecognizedText(s, redactionTextDiagnostic)
}

// scrubLog scrubs the daemon log tail. On top of the standard scrub() pass it
// redacts the free-text <title> in every af_<hash>_<title> tmux session name and
// any bare session title the log prints, so the verbatim log blob can't leak the
// session titles the structured sections already drop (#1584 — the exact #1533
// class, reintroduced through the bundled log). Call this instead of scrub() for
// the log section; it resolves the known values together, then applies the usual
// credential and username defenses.
func (r *redactor) scrubLog(s string) string {
	// The incomplete-archive warning goes first, because it is the one pass here
	// that reads the emitter's LITERAL PROSE, and every pass below rewrites text
	// anywhere it appears. A session titled "paths" is enough to break it: the
	// title pass rewrites the renderer's own "skipped paths:" label to
	// "skipped [redacted]:", the anchor is gone before this pass looks for it,
	// and every user file name in the list ships. It is also the ordering the
	// review on #3554 asked for from the other side — a title INSIDE a skipped path
	// ("secret" in "docs/secret-plan.txt") used to be rewritten first and strand
	// the rest of the name — and matching the whole quoted token makes that
	// impossible in either order.
	s = r.scrubArchiveWarningPaths(s)
	// Resolve credentials, labels, contextual worktree titles, roots, usernames,
	// and tmux shapes against the same unmodified text. Their union is redacted:
	// longest matches choose useful role markers, but every uncovered portion of
	// an overlap still receives the generic marker.
	return r.scrubRecognizedText(s, redactionTextLog)
}

// scrubDiagnostic sanitizes an af-AUTHORED diagnostic string that QUOTES an
// error from somewhere else — today, LostRestoreFailure.Error, which carries
// whatever tmux or git returned to the daemon's restore loop.
//
// Such a string is not free text a user typed, and blanking it costs triage the
// one thing it is there for: the reason automatic recovery stopped. But it is
// not af's own prose either. It gets the bundled log tail's treatment instead —
// session titles, the titles hiding inside tmux session names, every known path
// root, $HOME, the username, credential shapes — because the text it quotes
// names the same things the log does, and a second policy for it would drift
// from the first (#3588).
//
// Known labels, contextual paths, roots, and tmux shapes are resolved against
// one original string for scrubLog's #4099 overlap reason.
func (r *redactor) scrubDiagnostic(s string) string {
	return r.scrubRecognizedText(s, redactionTextDiagnostic)
}

// scrubSessionTitles plans exact Go-quoted forms of every known title together
// with the conservative word-bearing bare-title matches. The quoted form is
// the important invariant for task targets: daemon delivery logs and persisted
// delivery errors both format them with %q. Matching strconv.Quote therefore
// covers every legal title byte-for-byte, including short names and punctuation
// that are unsafe to replace globally, plus quotes/backslashes that %q escapes
// (#2238 review). Resolving every title against the original input also covers
// partial overlap between two known titles. scrubLog handles legacy raw
// punctuation emitters by their fixed field syntax.
func (r *redactor) scrubSessionTitles(s string) string {
	return applyRedactionSpans(s, r.appendTitleSpans(nil, s))
}

// tmuxPrefixMarker is the redaction of an af tmux session name whose title
// segment is removed but whose "af_" prefix is kept so the line still reads as
// referring to an af session.
const tmuxPrefixMarker = "af_" + redactedMarker

// redactAFTmuxTitle redacts the <title> of a matched af_<8 hex>_<title> name,
// keeping the fixed, user-text-free "af_<hash>_" prefix (3 + 8 + 1 = 12 chars).
func redactAFTmuxTitle(match string) string {
	return match[:12] + redactedMarker
}

// noteSession records a session's tmux name(s) and raw title(s) before they are
// redacted, so scrubLog can strip them from the log tail. Called on each record
// while collecting instances, i.e. before collectLog runs.
func (r *redactor) noteSession(d *session.InstanceData) {
	r.noteTmuxName(d.TmuxName)
	r.noteTitle(d.Title)
	r.noteTitle(d.Worktree.SessionName)
	// The tree's two title-shaped fields (#8235 PR 3): Parent IS a resolved
	// session title, and ReportTo is one whenever it is not a reserved
	// literal ("human" is never user-authored; "root" is an ordinary session
	// title since the root agent was removed in #8250). Registering them
	// scrubs the names from the log tail even when the parent or the
	// report target is a session whose own row is not in the bundle.
	r.noteTitle(d.Parent)
	if d.ReportTo != "human" {
		r.noteTitle(d.ReportTo)
	}
	// A sibling worktree path carries a sanitized and possibly truncated title
	// segment, which can differ byte-for-byte from both display-title fields. It
	// is still user-authored title data, so register the exact representation the
	// worktree layer derives. The helper deliberately omits AF's fixed "session"
	// fallback: that bounded, non-user-authored value remains useful verbatim.
	r.noteWorktreeTitle(d.Worktree.RepoPath, d.Title)
	r.noteWorktreeTitle(d.Worktree.RepoPath, d.Worktree.SessionName)
	r.noteWorktreeSubdirectoryTitle(d.Title)
	r.noteWorktreeSubdirectoryTitle(d.Worktree.SessionName)
	// The two roots this record points at. Registered here, beside the titles,
	// because they are the same kind of fact — something this run knows the name
	// of and every later pass must be able to recognize — and because collecting
	// them before ANY record is redacted is what lets one repo shared by several
	// sessions carry one token (#3588).
	r.noteRepoRoot(d.Worktree.RepoPath)
	r.noteWorktreeRoot(d.Worktree.WorktreePath)
	for _, tab := range d.Tabs {
		r.noteTmuxName(tab.TmuxName)
		r.noteTmuxName(tab.SandboxTmux)
	}
	// PendingTabs is the durability staging area for metadata-only rows. It uses
	// the same TabData shape as Tabs, so its names need the same log treatment.
	for _, tab := range d.PendingTabs {
		r.noteTmuxName(tab.TmuxName)
		r.noteTmuxName(tab.SandboxTmux)
	}
	// A pending-teardown handle names a tmux session the same way a live tab
	// does, and the retry logs it on every daemon start until the kill is
	// confirmed — so the log tail prints these names most often for exactly the
	// sessions whose teardown is stuck (#2776).
	for _, cleanup := range d.PendingTabCleanup {
		r.noteTmuxName(cleanup.TmuxName)
	}
	r.notePendingRemoteTabClose(d)
}

// noteTitle records one raw session title for structured-string and log
// scrubbing, skipping blanks.
func (r *redactor) noteTitle(title string) {
	if strings.TrimSpace(title) == "" {
		return
	}
	if r.titles == nil {
		r.titles = make(map[string]struct{})
	}
	r.titles[title] = struct{}{}
}

// noteTmuxName records one raw tmux session name for scrubLog, skipping blanks.
func (r *redactor) noteTmuxName(name string) {
	if name == "" {
		return
	}
	if r.tmuxNames == nil {
		r.tmuxNames = make(map[string]struct{})
	}
	r.tmuxNames[name] = struct{}{}
}

// redactInstanceData blanks the free-text and arbitrary-payload fields of a
// single session record while leaving the structural triage fields (ids,
// liveness/status, timestamps, git SHAs, counts, flags) intact.
//
// PATHS ARE NOT LEFT FOR THE TEXT SCRUB. That is what this function used to say,
// and it was true only for the common layout: scrub replaces r.home and the
// username tokens and nothing else, so a repo or worktree kept outside the home
// directory shipped its directory names verbatim (#3588). Every path field is
// rewritten HERE instead, against the roots noteSession registered — see
// collapsePathField for the three outcomes.
//
// It is a method for that reason: naming a path needs the run's roots, exactly
// as removing a title needs the run's titles. A caller that runs it without
// noteSession first gets the fail-safe end of the policy (an unknown root is a
// marker), never a leak.
func (r *redactor) redactInstanceData(d *session.InstanceData) {
	// A kill tombstone's storage-only cleanup handle can contain a private SSH
	// host/user/key path, a hook command path, or a container id. None is needed
	// to diagnose the session shape, and unlike ordinary snapshots instances.json
	// carries it specifically so teardown can resume after restart.
	d.RuntimeCleanup = nil
	// ArchivedWorkspace names the host alias, the session directory on that host
	// and the branch of a preserved off-box workspace (#5571 W8.5). Whether the
	// archive published is diagnosable from the archive report; the locators are not.
	d.ArchivedWorkspace = nil
	// Placement (#5571 W6.4) is a derived projection of fields this redactor
	// already handles: Host is the redacted host pick, Location a workspace or
	// worktree path, and Kind/Backend restate BackendType. Dropping it, rather than
	// redacting it field by field, keeps a second copy of those locators out of the
	// bundle.
	d.Placement = nil
	// A move (#8656) keeps only what clients see: its phase and backends.
	d.Move = d.Move.ForClients()
	if d.Title != "" {
		d.Title = redactedMarker
	}
	// Parent is the resolved parent TITLE (#8235 PR 3) — the same
	// user-chosen text Title carries. ReportTo is a mail address that is
	// either the reserved literal "human" or a session title, both
	// of them nameable by user text, so it takes the same marker. ParentID
	// stays verbatim: it is a minted instance id like ID above, and it is
	// what lets a bundle still correlate the child row with its parent
	// once the titles are gone.
	if d.Parent != "" {
		d.Parent = redactedMarker
	}
	if d.ReportTo != "" {
		d.ReportTo = redactedMarker
	}
	// Program and RuntimeProgram are the session-level analogues of
	// TabData.Command, which
	// redactTabData drops wholesale as user-supplied — and it is user-supplied in
	// exactly the same way: a program_overrides entry or `--program` is an
	// arbitrary command line, path and flags included (the root session on the
	// maintainer's box runs "/home/<user>/.local/bin/claude
	// --dangerously-skip-permissions"). Leaving one verbatim while blanking the
	// other was an inconsistency, not a decision (#3588).
	//
	// It does NOT collapse to the marker outright, because unlike a tab command
	// it carries one fact triage genuinely reads: WHICH AGENT ran. That fact is
	// recoverable from the command without keeping any of it —
	// DetectAgentFromCommand is the same seam every agent-conditional spawn keys
	// off, so what the bundle reports is what af itself decided this session was.
	// A command it cannot resolve to an agent has no safe part to keep, so it
	// takes Command's trade after all.
	d.Program = redactProgram(d.Program)
	d.RuntimeProgram = redactProgram(d.RuntimeProgram)
	// Account is the credential-account label a user picks (`--account work`),
	// free text that may name an employer or a client (#3051). Nothing else in
	// the pipeline touched it. The marker keeps the triage-relevant fact — an
	// account WAS in play, so the session did not run as the ambient identity —
	// and drops the label; an unset account stays unset, so redaction never
	// invents one (#3588).
	if d.Account != "" {
		d.Account = redactedMarker
	}
	// Host is the listed host a session was placed on (#5571 W6.3). The operator
	// names it, and the name can carry an internal hostname, so it never reaches a
	// shared bundle verbatim. A stable digest placeholder keeps reports
	// correlatable — two sessions on one host read as the same host — without
	// naming the machine. An unset host stays unset.
	if d.Host != "" {
		d.Host = redactedHostPlaceholder(d.Host)
	}
	// RemoteEnv carries the operator-chosen variable NAMES injected into this
	// session (#8236). A name is operator-picked text that can name an internal
	// service, so it takes Account's trade — the marker keeps the count and the
	// per-entry Source enum legible without publishing the names. The VALUE is
	// never in the record: remoteenv.Var.Value is json:"-" and never marshals.
	for i := range d.RemoteEnv {
		if d.RemoteEnv[i].Name != "" {
			d.RemoteEnv[i].Name = redactedMarker
		}
	}
	// AccountAgent is the namespace Account was selected in (#4430 round 4).
	// af only writes the credential-boundary agent enum there — the same value
	// PendingAccountSwap.AccountAgent keeps — so it stays legible next to the
	// marker; anything else did not come from af and is marked like a label.
	if agent := d.AccountAgent; agent != "" && !tmux.IsSupportedProgram(agent) {
		d.AccountAgent = redactedMarker
	}
	// Every other account LABEL in the row takes Account's trade, for Account's
	// reason: they are the same user-picked strings, reached through the
	// usage-limit swap (#3127) rather than through `--account`, and a bundle that
	// redacted one spelling of an employer's name while printing three others
	// would be worse than one that redacted none — it reads as if the policy had
	// been applied.
	//
	// The marker keeps what triage actually needs. LimitAccount answers "which
	// identity hit the wall", the pending pair answers "a move was committed and
	// its delivery had not settled", and the observation list answers "how many
	// identities were walled at once" — all of which survive as counts and
	// presence. None of them needs the label to be readable.
	if d.LimitAccount != "" {
		d.LimitAccount = redactedMarker
	}
	// LimitResetEvidence is the reset clause the banner parse consumed (#6765)
	// — provider free text that embeds whatever timezone name the agent
	// rendered (e.g. "reset at 2pm (America/New_York)"), which identifies the
	// operator's locale. The marker keeps the fact triage reads — a phrase WAS
	// or was not paired with the stored reset — and drops the clause; the
	// instant it produced stays legible in LimitResetAt beside it.
	if d.LimitResetEvidence != "" {
		d.LimitResetEvidence = redactedMarker
	}
	if d.PendingAccountSwap != nil {
		if d.PendingAccountSwap.From != "" {
			d.PendingAccountSwap.From = redactedMarker
		}
		if d.PendingAccountSwap.To != "" {
			d.PendingAccountSwap.To = redactedMarker
		}
		// AccountAgent names the registry To was selected in (#4430). af only
		// writes the credential-boundary agent enum there, and that enum is what
		// makes the redacted pair legible; any other value did not come from af
		// and is marked like the labels.
		if agent := d.PendingAccountSwap.AccountAgent; agent != "" && !tmux.IsSupportedProgram(agent) {
			d.PendingAccountSwap.AccountAgent = redactedMarker
		}
		// Program is the incoming launch command frozen at commit (#4430 round
		// 7) — a user-supplied command line, the same class as Program and
		// RuntimeProgram above, so it takes their trade: reduced to the agent
		// it runs, which is the only fact triage needs from it.
		d.PendingAccountSwap.Program = redactProgram(d.PendingAccountSwap.Program)
		// The account a carried conversation was copied from (#4367) is the
		// same user-picked label as From. Empty means the ambient identity and
		// stays empty, so redaction never invents an account.
		if d.PendingAccountSwap.CarrySourceAccount != "" {
			d.PendingAccountSwap.CarrySourceAccount = redactedMarker
		}
		// The origin a require_carry swap returns to (#6776) holds the same
		// facts as its neighbours, and takes their trade: the account label is
		// marked like From, the namespace kept only when it is an agent af
		// writes, and the conversation's resumable ids cleared as
		// AgentConversation's are. A copy, so the caller's record is untouched.
		if origin := d.PendingAccountSwap.RequireCarry; origin != nil {
			redacted := *origin
			if redacted.Account != "" {
				redacted.Account = redactedMarker
			}
			if agent := redacted.AccountAgent; agent != "" && !tmux.IsSupportedProgram(agent) {
				redacted.AccountAgent = redactedMarker
			}
			clearConversationIDs(&redacted.Conversation)
			d.PendingAccountSwap.RequireCarry = &redacted
		}
		// The same provider conversation id AgentConversation.ID is cleared for,
		// and cleared the same way rather than marked: it is a resumable handle,
		// so its VALUE is the sensitive part and its presence is not worth
		// reporting.
		redactAccountSwapMission(d.PendingAccountSwap)
	}
	// The in-flight off-box swap record (#7793) names the same user-picked
	// account labels as the pending pair above — From and To take their
	// marker for the same reason. SwapID stays verbatim: accountSwapID is
	// crypto-random hex af mints itself, classified in verbatimInstanceFields,
	// and it is the only handle triage has to pair a fenced row with the
	// agent-server's terminal record for it.
	if d.OffBoxSwapInFlight != nil {
		if d.OffBoxSwapInFlight.From != "" {
			d.OffBoxSwapInFlight.From = redactedMarker
		}
		if d.OffBoxSwapInFlight.To != "" {
			d.OffBoxSwapInFlight.To = redactedMarker
		}
		// Each skip entry names a declared config file the stage could not
		// place — the user's own sandbox_agent_config text — so the list
		// takes the same marker as the account labels.
		for i := range d.OffBoxSwapInFlight.AgentConfigSkipped {
			d.OffBoxSwapInFlight.AgentConfigSkipped[i] = redactedMarker
		}
		// Notice is the takeover brief the record carries so a reconciled
		// commit can owe it (#7799) — the same rendered free text as
		// PendingHandoffMission below, embedding the user's prompt.
		if d.OffBoxSwapInFlight.Notice != "" {
			d.OffBoxSwapInFlight.Notice = redactedMarker
		}
	}
	// Agent beside it stays verbatim — it is the bounded agent enum, classified
	// as such in verbatimInstanceFields, and it is what makes the redacted
	// account labels legible as "two claude accounts" rather than two opaque
	// markers. Evidence is the reset clause the stored ResetAt parsed from
	// (#6959) — the same provider free text as LimitResetEvidence above, down
	// to the rendered timezone name, so it takes the same marker.
	for i := range d.AccountLimitObservations {
		if d.AccountLimitObservations[i].Account != "" {
			d.AccountLimitObservations[i].Account = redactedMarker
		}
		if d.AccountLimitObservations[i].Evidence != "" {
			d.AccountLimitObservations[i].Evidence = redactedMarker
		}
	}
	// LimitBannerPrefix and LastLimitWall.BannerPrefix are pane content
	// captured above the wall's banner — the same class the typed path marks
	// elsewhere. LastLimitWall's Evidence and Account take the same markers
	// as their live-claim and ledger spellings above (#6959); its Agent stays
	// verbatim as the bounded enum.
	if d.LimitBannerPrefix != "" {
		d.LimitBannerPrefix = redactedMarker
	}
	if d.LastLimitWall != nil {
		if d.LastLimitWall.Account != "" {
			d.LastLimitWall.Account = redactedMarker
		}
		if d.LastLimitWall.Evidence != "" {
			d.LastLimitWall.Evidence = redactedMarker
		}
		if d.LastLimitWall.BannerPrefix != "" {
			d.LastLimitWall.BannerPrefix = redactedMarker
		}
	}
	if d.Prompt != "" {
		d.Prompt = redactedMarker
	}
	// Unreachable.Error is free-text transport detail — ssh errors name the
	// user-supplied host/user/port and can embed a dial path — so it takes the
	// free-text trade. Since stays: an outage duration is the triage-relevant
	// fact and a timestamp is structural.
	if d.Unreachable != nil && d.Unreachable.Error != "" {
		d.Unreachable.Error = redactedMarker
	}
	// A pending kill's cause is the same transport detail, and its remedy spells
	// out the title and the project path (#8381). State, age and count stay.
	if d.KillPending != nil {
		if d.KillPending.LastCause != "" {
			d.KillPending.LastCause = redactedMarker
		}
		if d.KillPending.Remedy != "" {
			d.KillPending.Remedy = redactedMarker
		}
	}
	// CallbackUnavailable is a reason string minted from an error — mint
	// refusals and revalidation failures can embed the operator's configured
	// callback endpoint or sandbox host detail (e.g. the callback_url an
	// operator wrote), which is the same class of user-chosen text as Account.
	if d.CallbackUnavailable != "" {
		d.CallbackUnavailable = redactedMarker
	}
	// SetupHookFailed is the same class: the note names the retained hook log
	// path under the operator's AF home and can quote a tail of the failed
	// command's output — user-chosen text, not a minted enum.
	if d.SetupHookFailed != "" {
		d.SetupHookFailed = redactedMarker
	}
	d.SetupRunning = redactSetupRunning(d.SetupRunning) // same class as the note above (#5571 W2.6)
	// AccountRefresh is the credential broker's verdict (#8340): it names the
	// account and can quote a credential path under the AF home or the token
	// endpoint's error text. Never token material, but user-chosen text.
	if d.AccountRefresh != "" {
		d.AccountRefresh = redactedMarker
	}
	// LastPromptDeliveryNote is a daemon-composed sentence (#8417). Today it is
	// one of a fixed pair, but nothing pins the field to that pair, and the
	// verdict it explains survives in LastPromptDeliveryStatus, so it takes the
	// marker like the other free-text notes above.
	if d.LastPromptDeliveryNote != "" {
		d.LastPromptDeliveryNote = redactedMarker
	}
	// AgentConfigSkipped entries each name an operator-declared agent:file and
	// the reason af could not place it (#6337): the reason quotes the file's
	// path under the operator's agent home, which is the same class of
	// user-meaningful path as the tab names above. Each entry takes the marker
	// so the COUNT of skipped files survives for triage — "af skipped 2 of the
	// declared files" is the actionable fact — while no operator path rides
	// the bundle.
	for i := range d.AgentConfigSkipped {
		if d.AgentConfigSkipped[i] != "" {
			d.AgentConfigSkipped[i] = redactedMarker
		}
	}
	// PendingHandoffMission is a rendered takeover brief that embeds the user's
	// free-text prompt/goal verbatim — the same sensitivity class as Prompt. It
	// was added with transactional handoff (#2286) after this policy was written,
	// so it passed through unredacted into publicly shared bundles (#2419).
	if d.PendingHandoffMission != "" {
		d.PendingHandoffMission = redactedMarker
	}
	// The agent writes the attention reason as free text about the user's work.
	// Origin is an enum the daemon writes from a constant when it raises a
	// request itself (#7635), and "who raised this" is worth having in a
	// report — but this reads the row as it is on disk, so only a value af
	// knows passes. Anything else in the field is not af's and is marked.
	if d.Attention != nil && (d.Attention.Reason != "" || !knownAttentionOrigin(d.Attention.Origin)) {
		attention := *d.Attention
		if attention.Reason != "" {
			attention.Reason = redactedMarker
		}
		if !knownAttentionOrigin(attention.Origin) {
			attention.Origin = redactedMarker
		}
		d.Attention = &attention
	}
	// DialogHoldFlagged is the key of a held launch-dialog pane (#7635): a
	// digest of the pane's process id and of what the pane showed. A local
	// gate mints it, but a sandbox's agent server sends its own, and af only
	// checks that one for shape. It is a value a host authored, derived from
	// pane content, and a report needs no more than "a pane was flagged".
	if d.DialogHoldFlagged != "" {
		d.DialogHoldFlagged = redactedMarker
	}
	if d.Worktree.SessionName != "" {
		d.Worktree.SessionName = redactedMarker
	}
	// TmuxName is derived from the session title (e.g. "af_ConfidentialDeal"),
	// so it leaks the same free-text name Title carries and must be redacted too.
	if d.TmuxName != "" {
		d.TmuxName = redactedMarker
	}
	// A pending-teardown handle is a tmux name and nothing else, so it carries
	// the title exactly as TmuxName above does. It was added with durable tab
	// close (#2669) after this policy was written and inherited none of it, which
	// left the title in pending_tab_cleanup[].tmux_name of every bundle whose
	// instances.json decoded typed — the common case (#2776). The tab id beside
	// it is minted, never derived from user text, and survives for triage.
	for i := range d.PendingTabCleanup {
		if d.PendingTabCleanup[i].TmuxName != "" {
			d.PendingTabCleanup[i].TmuxName = redactedMarker
		}
	}
	r.redactPendingRemoteTabClose(d)
	for i := range d.Tabs {
		redactTabData(&d.Tabs[i])
	}
	// PendingTabs contains the same TabData shape under a separate ordering and
	// durability contract. Keeping one field redaction function prevents a row
	// from becoming less private merely because restore staged it (#3062).
	for i := range d.PendingTabs {
		redactTabData(&d.PendingTabs[i])
	}
	if d.AgentConversation != nil {
		clearConversationIDs(d.AgentConversation)
	}
	// Path is the session's own absolute path. See collapsePathField.
	d.Path = r.collapsePathField(d.Path)
	d.Worktree.RepoPath = r.collapsePathField(d.Worktree.RepoPath)
	d.Worktree.WorktreePath = r.collapsePathField(d.Worktree.WorktreePath)
	// RuntimeServerSocket is a filesystem path with user-chosen text in it —
	// TMUX_TMPDIR, a username, a lane scratch dir (#7469). It takes Path's
	// trade; the pid/StartID pair and tmux's machine-minted session id beside
	// it stay verbatim.
	d.RuntimeServerSocket = r.collapsePathField(d.RuntimeServerSocket)
	// The prune tombstone and its durable intent (#5189). The two paths are the
	// archived worktree's location and its renamed sibling: WorktreePath's own
	// treatment. LeafName is git's registration directory name, derived from the
	// worktree directory (so from the session title): redacted. The nonces are
	// random occupancy proofs, not user text, but they exist to be unguessable
	// evidence, so a shared bundle does not carry them. Branch and Head stay
	// verbatim under the same policies as Branch and BaseCommitSHA.
	if d.ArchiveNonce != "" {
		d.ArchiveNonce = redactedMarker
	}
	if d.PruneIntent != nil {
		d.PruneIntent.WorktreePath = r.collapsePathField(d.PruneIntent.WorktreePath)
		d.PruneIntent.TombstonePath = r.collapsePathField(d.PruneIntent.TombstonePath)
		for _, f := range []*string{&d.PruneIntent.LeafName, &d.PruneIntent.LeafNonce, &d.PruneIntent.Nonce} {
			if *f != "" {
				*f = redactedMarker
			}
		}
	}
	if d.Worktree.RelocationRecovery != nil {
		d.Worktree.RelocationRecovery.AlternatePath =
			r.collapsePathField(d.Worktree.RelocationRecovery.AlternatePath)
	}
	// The needs-operator mark (#8265): Path is the recorded worktree path —
	// collapsePathField like every other. Refusal is af-authored refusal text
	// quoting the path and the observed occupant — the same class as
	// LostRestoreFailure.Error, so scrubDiagnostic. Kind is a bounded enum and
	// Occupant a branch ref or af-minted occupant kind — classified verbatim.
	if d.KillNeedsOperator != nil {
		d.KillNeedsOperator.Path = r.collapsePathField(d.KillNeedsOperator.Path)
		d.KillNeedsOperator.Refusal = r.scrubDiagnostic(d.KillNeedsOperator.Refusal)
	}
	// LostRestoreFailure.Error is af-authored — daemon/lostrestore.go stores the
	// terminal error of the automatic restore loop — but every constructor that
	// reaches it QUOTES an error from tmux or git, and those name the session's
	// tmux session (which is derived from its title) and its worktree. Blanking
	// it would cost triage the reason recovery stopped, so it gets the bundled
	// log tail's treatment instead (#3588). Attempts is a count and survives.
	if d.LostRestoreFailure != nil {
		d.LostRestoreFailure.Error = r.scrubDiagnostic(d.LostRestoreFailure.Error)
	}
	// Worktree.MissingReason is af-minted prose around the worktree path that
	// vanished (#5102) — the same user-meaningful path WorktreePath carries, in a
	// sentence. Rebuild it from af's own forms with that path given the
	// WorktreePath treatment, so triage still reads which shape of disappearance
	// it was. Text that is not one of af's forms has no known structure to keep
	// and collapses whole, as an unparseable ArchiveWarning does.
	if d.Worktree.MissingReason != "" {
		if rebuilt, ok := session.RewriteWorktreeMissingReasonPath(d.Worktree.MissingReason, r.collapsePathField); ok {
			d.Worktree.MissingReason = rebuilt
		} else {
			d.Worktree.MissingReason = redactedMarker
		}
	}
	// LostRestoreWait.Error is the same class of af-authored string quoting an
	// environmental failure (daemon/lostrestore.go stores the error that armed
	// the wait), so it gets the identical diagnostic scrub (#5295).
	if d.LostRestoreWait != nil {
		d.LostRestoreWait.Error = r.scrubDiagnostic(d.LostRestoreWait.Error)
	}
	// ArchiveWarning is the bounded projection of ArchiveReport.Warning, and that
	// renderer prints the user-chosen names of the files af could not read.
	// #3554 closed the LOG path for exactly this text, but scrubArchiveWarningPaths
	// is reached only from scrubLog while redactInstancesJSON applies the generic
	// JSON scrub — so the same names still rode the JSON section of every bundle
	// (#3588). Routing the field through the same function rather than blanking it
	// keeps one policy for one string, and keeps the warning's SHAPE, which is
	// what triage reads: "af skipped 3 unreadable files", with a reason beside
	// each dropped name.
	d.ArchiveWarning = r.redactArchiveWarning(d.ArchiveWarning)
	// ArchiveReport.Skipped[].Path carries the relative file names a user chose
	// for files af could not read (hence permission_denied). They are relative to
	// the retained worktree root, so the text scrub cannot reach them — there is
	// no $HOME to collapse to "~" and no username to blank to "[user]", and the
	// policy above only covers paths the scrub can collapse. The report arrived
	// with lossless archive storage (#3171) after this policy was written, so a
	// name a user marked private (e.g. "credential", "private-work.txt",
	// "generated/private-019") shipped verbatim in every publicly shared bundle's
	// archive_report.retained_trees[].skipped[].path — the same class as the
	// title leaks in #2419 and #2776, a field added after the policy was written.
	// PathBytes is the durable form when Path is not valid UTF-8 and must be
	// cleared alongside it, or the raw name survives the display redaction. The
	// retained tree's own path is COLLAPSED rather than blanked (it is a system
	// path, and which root it hangs off is triage signal), and the skip reason
	// survives as the diagnostic ("permission denied on N files").
	if d.ArchiveReport != nil {
		for i := range d.ArchiveReport.RetainedTrees {
			// The tree's Path is a root-relative system path, so it takes the same
			// collapse every other path field does — NOT the "$HOME will reach it"
			// assumption this comment used to record, which held only while every
			// tree happened to sit under the home directory (#3588).
			//
			// Its PathBytes is not the same field twice: json emits it
			// base64-encoded, and no text pass can see through base64. A root whose
			// own name is not valid UTF-8 therefore shipped raw.
			//
			// Clearing PathBytes is not enough on its own: ArchiveRetainedTree's
			// MarshalJSON RE-DERIVES it from Path whenever it is empty, so a Path
			// carrying invalid UTF-8 would put the raw bytes straight back on the
			// wire. Reducing Path to its display form is what makes the clearing
			// hold, and it makes that an invariant of this function rather than an
			// inherited property of whoever decoded the record. It runs AFTER the
			// collapse, so an invalid-UTF-8 tail below a known root is normalized
			// too.
			tree := &d.ArchiveReport.RetainedTrees[i]
			tree.Path = strings.ToValidUTF8(r.collapsePathField(tree.Path), "\uFFFD")
			tree.PathBytes = nil
			for j := range tree.Skipped {
				tree.Skipped[j].Path = redactedMarker
				tree.Skipped[j].PathBytes = nil
			}
		}
		// The rollback fence carries the pre-projection relocation state, alternate
		// pathname included. It is the same value under a compatibility name, so it
		// is the same policy.
		if fence := d.ArchiveReport.RollbackFence; fence != nil && fence.OriginalRelocationRecovery != nil {
			fence.OriginalRelocationRecovery.AlternatePath =
				r.collapsePathField(fence.OriginalRelocationRecovery.AlternatePath)
		}
	}
}

// redactProgram reduces a resolved program command line to the agent it runs.
// Shared by the instance record and the task projection because it is one field
// under two owners; see the block in redactInstanceData for why the agent is
// kept and everything around it is not.
func redactProgram(program string) string {
	return programprivacy.Redact(program)
}

func redactTabData(tab *session.TabData) {
	// A tab name is user-chosen (`af sessions tab-create --name <tab>`) and
	// nothing in the pipeline could reach it: it is not a session title, so
	// scrubSessionTitles cannot know it, and it is not a path, so no root or
	// $HOME collapse applies. A tab named after a customer or an internal project
	// shipped verbatim (#3588). It carries no triage value the row does not
	// already have — the minted id names the tab and the kind says what it is —
	// so it takes the same wholesale drop Command does below.
	if tab.Name != "" {
		tab.Name = redactedMarker
	}
	if tab.Command != "" {
		tab.Command = redactedMarker
	}
	if tab.TmuxName != "" {
		tab.TmuxName = redactedMarker
	}
	// SandboxTmux is the sandbox's tmux session name for an off-box tab: the same
	// title-bearing name, on another host.
	if tab.SandboxTmux != "" {
		tab.SandboxTmux = redactedMarker
	}
	// A proposal slug is user-chosen, like a tab name, and names the work.
	if tab.Proposal != "" {
		tab.Proposal = redactedMarker
	}
	// An account label, the same fact InstanceData.Account is redacted for
	// (#4506 review).
	if tab.AccountScope != "" {
		tab.AccountScope = redactedMarker
	}
	// A web tab's URL is user-supplied (any http/https target passes
	// NormalizeWebTabURL) and can name internal infrastructure or a private
	// repo (#1954). External targets are dropped wholesale. For a loopback
	// dev-server, retain only the origin needed for triage: userinfo, paths,
	// queries and fragments can all carry credentials even though the host is
	// safe to name.
	if tab.URL != "" {
		if !session.IsLoopbackWebTarget(tab.URL) {
			tab.URL = redactedMarker
		} else if parsed, err := url.Parse(tab.URL); err != nil || parsed.Scheme == "" || parsed.Host == "" {
			tab.URL = redactedMarker
		} else {
			tab.URL = (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
		}
	}
	if tab.Conversation != nil {
		clearConversationIDs(tab.Conversation)
	}
	// Handoffs[].From is the same AgentConversationData under a different name,
	// carrying an id with the same resume semantics — so it is the same policy,
	// not an adjacent one (#3405). The ledger arrived with agent handoff (#2013)
	// five days after the conversation-id policy was written and inherited none
	// of it, so every bundle from a session that had ever swapped agents shipped
	// the OUTGOING agent's resumable id while the incoming one was redacted
	// beside it.
	//
	// A loop over the whole ledger rather than a first/last entry: it is
	// append-only and unbounded, and "the ones we thought of" is not a policy.
	for i := range tab.Handoffs {
		redactHandoffAccount(&tab.Handoffs[i])
	}
}

// redactedTask is the structural, secret-free projection of a task.Task. The
// prompt and watch command — both free-text that can carry secrets — collapse
// to a marker (and a boolean recording that one was present). LastRunStatus is
// kept for diagnostics after known session titles are removed.
//
// ProjectPath keeps its shape rather than its name: redactTasks registers it as
// a repo root, and the projection collapses it to that root's token exactly as
// the instance path fields collapse theirs. It used to be documented as
// "scrubbed for $HOME/username by the text pass", which was the same
// unguaranteed assumption those fields carried — a project outside the home
// directory shipped its directory names (#3588).
//
// Program takes the same reduction as InstanceData.Program: the agent the
// command detects, or the marker when it detects none.
type redactedTask struct {
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	HasPrompt     bool   `json:"has_prompt"`
	Prompt        string `json:"prompt,omitempty"`
	CronExpr      string `json:"cron_expr,omitempty"`
	HasWatchCmd   bool   `json:"has_watch_cmd"`
	WatchCmd      string `json:"watch_cmd,omitempty"`
	TargetSession string `json:"target_session,omitempty"`
	ProjectPath   string `json:"project_path,omitempty"`
	Program       string `json:"program,omitempty"`
	Enabled       bool   `json:"enabled"`
	LastRunStatus string `json:"last_run_status,omitempty"`
	DroppedEvents int    `json:"dropped_events,omitempty"`
}

// redactTask maps a task.Task to its redacted projection. Recording the target
// here keeps both title defenses inseparable: the structured task field is
// dropped below, and scrubLog removes the same title from daemon log lines.
func (r *redactor) redactTask(t task.Task) redactedTask {
	r.noteTitle(t.TargetSession)
	rt := redactedTask{
		ID:            t.ID,
		CronExpr:      t.CronExpr,
		ProjectPath:   r.collapsePathField(t.ProjectPath),
		Program:       redactProgram(t.Program),
		Enabled:       t.Enabled,
		LastRunStatus: r.scrubUnstructured(t.LastRunStatus),
		DroppedEvents: t.DroppedEvents,
	}
	if t.TargetSession != "" {
		rt.TargetSession = redactedMarker
	}
	if t.Name != "" {
		// The name is free text the user typed (a client, codename or person),
		// like a tab name, so it is dropped rather than shipped (#4318).
		rt.Name = redactedMarker
	}
	if strings.TrimSpace(t.Prompt) != "" {
		rt.HasPrompt = true
		rt.Prompt = redactedMarker
	}
	if strings.TrimSpace(t.WatchCmd) != "" {
		rt.HasWatchCmd = true
		rt.WatchCmd = redactedMarker
	}
	return rt
}

// redactTasks first registers every current task target, then creates the
// secret-free projections. The two passes make task order irrelevant: one
// task's historical status may mention another task's current target.
func (r *redactor) redactTasks(tasks []task.Task) []redactedTask {
	for _, t := range tasks {
		r.noteTitle(t.TargetSession)
		// A task's project path is a repo path, registered the same way a
		// session's is so the two share one token when they name one repo.
		r.noteRepoRoot(t.ProjectPath)
	}
	out := make([]redactedTask, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, r.redactTask(t))
	}
	return out
}

// redactedHostPlaceholder maps a listed-host name to "[host:<8 hex>]", a stable
// digest so the same host reads the same across a report without being named.
func redactedHostPlaceholder(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "[host:" + hex.EncodeToString(sum[:4]) + "]"
}

// knownAttentionOrigin reports whether origin is a value af itself writes: no
// origin (the agent's own request), or one of the daemon's constants.
func knownAttentionOrigin(origin string) bool {
	return origin == "" || origin == session.AttentionOriginDialogHold
}
