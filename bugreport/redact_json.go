package bugreport

import (
	"encoding/json"
	"strings"

	"github.com/sachiniyer/agent-factory/session"
)

// titleJSONKeys are the object keys whose string value is a raw session title on
// the generic fallback path, mirroring the fields noteSession reads off a typed
// record (InstanceData.Title and Worktree.SessionName). `tmux_name` is handled
// separately — it is a name derived from the title, not the title itself.
var titleJSONKeys = map[string]bool{"title": true, "session_name": true}

// noteUnknownJSON walks a decoded-but-unparseable instances.json payload and
// records every title/tmux-name it carries, so scrubLog can strip them from the
// log tail exactly as it does for records that decoded typed (#1790). It also
// pairs titles with repo_path values solely to derive the title spelling in a
// sibling worktree path (#4099). It must run BEFORE redactUnknownJSON blanks
// those same sensitive values.
//
// The walk is key-driven and shape-agnostic, so it reaches nested title-bearing
// locations (worktree.session_name, tabs[].tmux_name) without assuming the
// record layout the typed decode already rejected.
func (r *redactor) noteUnknownJSON(v any) {
	// The typed shape is a top-level record list. Preserve that one trustworthy
	// ownership boundary even though a field inside made typed decoding fail; a
	// cross-product across records fabricates paths and grows quadratically.
	if records, ok := v.([]any); ok {
		for _, record := range records {
			r.noteUnknownJSONRecord(record)
		}
		return
	}
	r.noteUnknownJSONRecord(v)
}

func (r *redactor) noteUnknownJSONRecord(v any) {
	titles := make(map[string]struct{})
	repoPaths := make(map[string]struct{})
	var walk func(any)
	walk = func(value any) {
		switch t := value.(type) {
		case map[string]any:
			for k, val := range t {
				s, isString := val.(string)
				key := strings.ToLower(k)
				switch {
				case !isString:
					walk(val)
				case titleJSONKeys[key]:
					titles[s] = struct{}{}
					r.noteTitle(s)
				case key == "tmux_name" || key == "sandbox_tmux":
					r.noteTmuxName(s)
				case key == "repo_path":
					repoPaths[s] = struct{}{}
				case key == "parent":
					// parent is the resolved parent session TITLE (#8235 PR 3) —
					// the same user-chosen text title carries. Register it for the
					// log-tail scrub the way noteSession does (r.noteTitle(d.Parent)),
					// but do NOT add it to the worktree-title set: a parent title
					// does not appear in a worktree path, so the worktree-path
					// derivation below (noteWorktreeTitle/noteWorktreeSubdirectoryTitle)
					// is not its business — the typed path does not pass Parent to
					// them either.
					r.noteTitle(s)
				case key == "report_to":
					// report_to is a mail address that is either the reserved
					// literal "human" or a session title (#8235 PR 3). Register it
					// for the log-tail scrub the way noteSession does
					// (r.noteTitle(d.ReportTo) unless d.ReportTo == "human"),
					// matching the typed path's exception: "human" is never
					// user-authored. As with parent above, do not add it to the
					// worktree-title set.
					if s != "human" {
						r.noteTitle(s)
					}
				}
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	// repo_path is already a sensitive fallback key and is dropped below. Use
	// it only to reproduce the worktree layer's repo-dependent title bound; do
	// not register an untyped value as a path root or give it a structural role.
	for title := range titles {
		r.noteWorktreeSubdirectoryTitle(title)
		for repoPath := range repoPaths {
			r.noteWorktreeTitle(repoPath, title)
		}
	}
}

// unparsedInstancesNote is emitted (as a JSON string) when instances.json is
// not even valid JSON, so nothing sensitive is surfaced from a payload we
// cannot reason about at all.
const unparsedInstancesNote = `"[instances.json could not be parsed; contents omitted for safety]"`

// redactInstancesJSON parses one repo's instances.json, applies the structural
// field-redaction policy to every record, re-marshals, and scrubs the result.
// The typed decode is intentional and fail-closed: any field the current
// InstanceData does not know about is dropped rather than passed through, so a
// future secret-bearing field cannot leak before the redactor is taught about
// it.
//
// When the payload does NOT decode as []InstanceData (a corrupt or legacy
// shape — e.g. a field whose type has since changed), the typed field-level
// policy can't apply, so we redact MORE, not less (fail-safe — this bundle is
// shared publicly): a generic key-aware walk blanks every value under a
// known-sensitive key (prompts, commands, tokens, paths, arbitrary metadata)
// before the JSON-owned scalar scrub runs. If it is not even valid JSON, the
// contents are omitted entirely with a note. The fallback is never
// raw-with-regex-only — under-including beats leaking.
func (r *redactor) redactInstancesJSON(raw json.RawMessage) json.RawMessage {
	var datas []session.InstanceData
	if err := json.Unmarshal(raw, &datas); err == nil {
		// Two passes, exactly as redactTasks runs two: the first registers what
		// this payload knows — titles, tmux names, path roots — and the second
		// redacts against the COMPLETE set. Record order is then irrelevant, which
		// it is not in one pass: a session's path can sit under a root another
		// record introduces, and the root tokens would be numbered by whichever
		// record happened to be redacted first.
		for i := range datas {
			r.noteSession(&datas[i])
		}
		for i := range datas {
			r.redactInstanceData(&datas[i])
		}
		if out, marshalErr := json.MarshalIndent(datas, "", "  "); marshalErr == nil {
			return json.RawMessage(r.scrubJSON(string(out)))
		}
	}

	// Fallback: unknown/corrupt shape. Blank sensitive keys generically, then
	// scrub. Omit entirely if the payload is not valid JSON.
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return json.RawMessage(unparsedInstancesNote)
	}
	// Record the titles this payload carries before blanking them, so scrubLog
	// strips them from the log tail too — the typed path above does this via
	// noteSession, and without it a corrupt instances.json redacted the JSON
	// section while leaving bare titles in the bundled log (#1790).
	r.noteUnknownJSON(generic)
	out, err := json.MarshalIndent(redactUnknownJSON(generic), "", "  ")
	if err != nil {
		return json.RawMessage(unparsedInstancesNote)
	}
	return json.RawMessage(r.scrubJSON(string(out)))
}

// sensitiveJSONKeys are object keys whose values are dropped wholesale on the
// generic fallback path, where the typed field-level policy cannot apply. It is
// deliberately broad and fail-safe: on a shape we could not parse, a key that
// *might* hold free text, a secret, a path, or arbitrary metadata is redacted
// rather than trusted. Structural keys (id, status, timestamps, git SHAs,
// counts, flags) are absent here and so survive the walk (then get the text
// scrub for any residual root/$HOME/username/credential).
var sensitiveJSONKeys = map[string]bool{
	"title": true, "prompt": true, "prompts": true,
	"command": true, "cmd": true, "commands": true,
	"args": true, "argv": true, "arg": true,
	"env": true, "environment": true,
	"token": true, "tokens": true, "secret": true, "secrets": true,
	"password": true, "passwd": true, "pwd": true,
	"credential": true, "credentials": true,
	"api_key": true, "apikey": true, "key": true, "keys": true,
	"auth": true, "authorization": true, "bearer": true,
	"private_key": true, "url": true,
	"path": true, "home": true, "repo_path": true, "worktree_path": true,
	// The rest of #3588's register, mirrored onto this path the way every entry
	// below mirrors its own typed redaction. A record the typed decode REJECTS
	// must never be less private than one it accepts, and each of these is
	// dropped wholesale rather than given the typed treatment because the typed
	// treatment needs a shape this path by definition could not parse:
	//
	//   - alternate_path is the relocation pathname the typed policy collapses to
	//     a root token; there is no record here to take a root from.
	//   - archive_warning embeds the user-chosen skipped file names, and the
	//     grammar that separates them from the prose is the renderer's, not this
	//     payload's.
	//   - name is a tab name, user-chosen. The enum words beside it
	//     (kind_name/status_name/liveness_name) and branch_name are DIFFERENT
	//     keys, matched exactly, so they still survive.
	//   - account is the user-chosen credential-account label.
	//   - account_scope is the per-tab account label redactTabData blanks
	//     (the same fact InstanceData.Account is redacted for, under the #4506
	//     process-tab-restore feature). The registry text sweep only reaches
	//     labels still in r.accounts, so a renamed/retired account label in a
	//     record that fails the typed decode leaks here without this entry.
	//   - program and runtime_program are arbitrary command lines. Program was
	//     listed as structural here until #3588 established it is not;
	//     runtime_program is the override-resolved form of the same value.
	//   - error is af-authored diagnostic text that quotes tmux and git, so it
	//     names titles and worktrees; the typed path scrubs it, and scrubbing
	//     needs the typed record's titles.
	//   - agent_config_skipped entries quote the declared file's path under the
	//     operator's agent home in their reasons (#6337); the typed path marks
	//     each entry, so the list drops wholesale here.
	//   - setup_hook_failed quotes the retained hook log's path under the
	//     operator's AF home and can carry an output tail (#6667); the typed
	//     path marks it, so the field drops wholesale here.
	//   - account_refresh names the account and can quote a credential path or
	//     the token endpoint's error text (#8340); the typed path marks it.
	//   - setup_running quotes a running setup entry's output (#5571 W2.6);
	//     the typed path marks each line, so the object drops wholesale here.
	"alternate_path": true, "archive_warning": true, "agent_config_skipped": true, "setup_hook_failed": true, "account_refresh": true,
	"setup_running": true, "name": true, "account": true, "account_scope": true, "program": true, "runtime_program": true, "error": true,
	// The usage-limit swap's account labels (#3127), mirrored here for the reason
	// every entry above is: a record the typed decode REJECTS must never be less
	// private than one it accepts. "account" already covers the label nested in
	// each account_limit_observations entry, because that key is matched exactly
	// wherever it appears; these two are the spellings it does not reach.
	//
	// pending_account_swap is dropped WHOLESALE rather than per-field, which is
	// this path's rule for an object whose shape it could not parse — the same
	// call remote_meta and the teardown union get. It costs nothing here: the
	// marker replaces the VALUE and leaves the KEY, so "a committed swap was
	// still awaiting delivery" survives for triage while the two labels and the
	// resumable conversation id inside it do not.
	"limit_account": true, "pending_account_swap": true,
	// account_agent is the namespace the account label was selected in (#4430).
	// The typed path keeps it only when it is one of af's agent names and marks
	// anything else; this path cannot make that distinction, so it always
	// masks — a record the typed decode rejected must not publish a value the
	// accepted record would have hidden (#4703's account_scope parity rule).
	"account_agent": true,
	// proposal is a Docs tab's user-chosen proposal slug, which redactTabData
	// blanks on the typed path.
	"proposal": true,
	// path_bytes is the durable form of a path that is not valid UTF-8, and JSON
	// carries it BASE64-ENCODED. Blanking "path" alone left the real name in the
	// bundle in a form the closing text scrub cannot recognize as a path, a home
	// directory, or a username — strictly worse than the plain field it stands
	// in for. It is the fallback's copy of the typed clearing in
	// redactInstanceData (#3541).
	"path_bytes":  true,
	"remote_meta": true,
	// A typed record drops this storage-only teardown union in
	// redactInstanceData. Drop the whole object on the generic fallback too: a
	// malformed sibling field must not expose its SSH host/user/key paths, hook
	// command, remote session directory, or container id.
	"runtime_cleanup": true,
	// tmux_name and session_name mirror the typed-path redaction
	// (redactInstanceData drops TmuxName, Worktree.SessionName,
	// Tabs[].TmuxName, PendingTabCleanup[].TmuxName, and
	// PendingRemoteTabClose[].TmuxName): each carries the
	// free-text session title. Without them the fallback path leaked titles
	// the typed path already scrubs, including the nested tabs[].tmux_name
	// and worktree.session_name the recursive walk below reaches (#1680).
	// This walk is key-driven and depth-agnostic, which is why it kept
	// covering pending_tab_cleanup[].tmux_name for the whole window the typed
	// path did not (#2776) — the fallback is the broader net by design.
	"tmux_name": true, "sandbox_tmux": true, "session_name": true,
	// conversation and agent_conversation mirror the typed-path redaction
	// (redactInstanceData clears Tabs[].Conversation.ID and
	// AgentConversation.ID): the provider conversation id resumes an agent
	// session and must not ship in a publicly shared bundle. The whole object
	// is dropped rather than just its "id" — on this path the shape is by
	// definition one we could not parse, so a legacy record may carry the id
	// as a bare string, under a differently-named key, or nested deeper, and
	// an id-only rule would miss every such variant. The surviving typed
	// fields (agent, captured_at) are not worth reconstructing a shape
	// contract for here (#1839).
	"conversation": true, "agent_conversation": true,
	// handoffs and from close the same gap on this path that #3405 closed on the
	// typed one: a handoff ledger entry holds the outgoing agent's conversation
	// under the key "from", which neither "conversation" above nor any other key
	// here matched, so an unparseable record leaked exactly the id the typed path
	// had been taught to clear. handoffs drops the ledger wholesale, matching how
	// runtime_cleanup and conversation are handled — on a shape af could not
	// parse, the entry's own layout is not something to rely on. from is the
	// belt: the same object under a legacy or renamed container still goes.
	"handoffs": true, "from": true,
	// pending_handoff_mission mirrors the typed-path redaction (redactInstanceData
	// blanks PendingHandoffMission): the rendered takeover brief embeds the user's
	// free-text prompt/goal verbatim, the same sensitivity class as prompt. A
	// record that fails the typed decode must still drop it (#2419).
	"pending_handoff_mission": true,
	// off_box_swap_in_flight is the durable swap record (#7793), dropped
	// WHOLESALE like pending_account_swap above: on a shape this path could not
	// parse its per-field layout is not worth relying on, and the record now
	// also carries notice — the same takeover-brief free text as
	// pending_handoff_mission, which no other key here reaches inside it. The
	// marker keeps "a swap was in flight" for triage.
	"off_box_swap_in_flight": true,
	// evidence and limit_reset_evidence are the reset clause a stored wall
	// parsed from — provider free text that can embed the rendered timezone
	// name, the operator's locale. The typed path marks both
	// (AccountLimitObservations[].Evidence mirrors LimitResetEvidence), so the
	// fallback masks both keys wherever a rejected record carries them: the
	// per-observation spelling inside account_limit_observations and the
	// live-claim spelling beside it (#6959).
	"evidence": true, "limit_reset_evidence": true,
	// limit_banner_prefix and banner_prefix are pane content captured above a
	// usage-limit banner — the anchor the stale-read decision compares (#6959).
	// last_limit_wall drops the shadow claim wholesale: on a record this path
	// could not parse its per-field layout is not worth relying on, and the
	// marker still tells triage a wall claim was recorded.
	"limit_banner_prefix": true, "banner_prefix": true, "last_limit_wall": true,
	// attention mirrors the typed path, which blanks Attention.Reason: the agent
	// writes it as free text about the user's work. The whole object goes here
	// because a record the typed decode rejected may hold the reason elsewhere.
	"attention": true,
	// dialog_hold_flagged mirrors the typed path: the key of a held pane is a
	// host-authored digest of pane content (#7635), blanked wherever it sits.
	"dialog_hold_flagged": true,
	// The #5571 off-box workstream, #5189 prune intent, #5105 missing worktree,
	// and #5459 push mode all added typed-path redactions in redactInstanceData
	// and redactTabData without mirroring them here. A record the typed decode
	// REJECTS must never be less private than one it accepts, so each field the
	// typed path redacts gets the fallback's treatment too: wholesale object
	// drops where the typed path nils the struct, whole-value blanking for
	// scalars — the same two conventions every entry above follows.
	//
	// placement, archived_workspace, and prune_intent are dropped WHOLESALE,
	// matching how runtime_cleanup, remote_meta, and attention are handled
	// above: the typed path nils each struct (d.Placement = nil,
	// d.ArchivedWorkspace = nil, and every sensitive field inside PruneIntent is
	// redacted), and on a shape this path could not parse the per-field layout
	// is not worth relying on. The marker replaces the VALUE and leaves the KEY,
	// so "this row had a placement / an archived workspace / a prune intent"
	// survives for triage while the locators and nonces inside do not.
	"placement": true, "archived_workspace": true, "prune_intent": true,
	// move (#8656) is dropped wholesale for the same reason: the typed path keeps
	// only its phase and backends, and the worktrees and cleanup handles inside
	// it are the same locators as runtime_cleanup and worktree.
	"move": true,
	// host is the listed host a session was placed on (#5571 W6.3). The operator
	// names it, and the name can carry an internal hostname, so it never reaches
	// a shared bundle verbatim. The typed path digests it to a stable
	// [host:<8 hex>] placeholder; this path cannot digest (it has no record to
	// key on), so it blanks the value wholesale.
	"host": true,
	// callback_unavailable is the reason a session has no af callback (#5571
	// W3.1) — mint refusals and revalidation failures can embed the operator's
	// configured callback endpoint or sandbox host detail, the same class of
	// user-chosen text as Account. The typed path replaces it with the marker.
	"callback_unavailable": true,
	// archive_nonce is the occupant nonce stamped into the archived worktree's
	// registration leaf (#5189). It is an unguessable occupancy proof, so a
	// shared bundle does not carry it. The typed path replaces it with the
	// marker; this path does the same.
	"archive_nonce": true,
	// tombstone_path, leaf_name, leaf_nonce, and nonce are the prune intent's
	// durable locators and occupancy proofs (#5189). prune_intent is dropped
	// wholesale above, but these keys are mirrored individually too — a legacy
	// or hand-edited record may carry them at a different level, and the map
	// is deliberately broad and fail-safe. The typed path collapses
	// tombstone_path via collapsePathField and replaces the nonces and leaf
	// name with the marker; this path blanks each value.
	"tombstone_path": true, "leaf_name": true, "leaf_nonce": true, "nonce": true,
	// missing_reason is the operator-facing explanation behind
	// worktree.Missing (#5102) — it embeds the worktree path, a user-meaningful
	// repo location, in an af-authored sentence. The typed path rebuilds it
	// from af's own forms or collapses it whole; this path blanks it.
	"missing_reason": true,
	// push_mode is a retired docs tab wire key (proposal push, #7442) that
	// legacy or hand-edited records may still carry. A value af did not write
	// cannot carry user text into a shared report, so this path blanks it
	// wholesale — on a shape it could not parse it cannot distinguish the two
	// enum words from a hand-edited string.
	"push_mode": true,
	// runtime_server_socket is the tmux server socket path redactInstanceData
	// collapses via collapsePathField (#7469): it sits under TMUX_TMPDIR and
	// can carry a username and a lane scratch dir — user-chosen text the
	// residual text scrub cannot reach on an arbitrary /tmp path (the scrub
	// matches only registered roots and $HOME, not /tmp or TMPDIR text). It
	// takes Path's trade: the pid/StartID pair and tmux's machine-minted
	// session id beside it are structural keys absent from this map, so they
	// survive here exactly as they survive verbatim on the typed path; only
	// the socket scalar is blanked, the same whole-value treatment path and
	// path_bytes give the other collapsePathField-collapsed scalars.
	"runtime_server_socket": true,
	// parent and report_to are the tree's two title-shaped fields (#8235 PR 3):
	// parent is the resolved parent session TITLE, and report_to is a mail
	// address that is either the reserved literal "human" or a session title.
	// redactInstanceData blanks both, so a record the typed decode rejects
	// must not ship them either. parent_id stays structural (it is a minted
	// instance id like id, classified verbatim in verbatimInstanceFields), and
	// this key match is exact so "parent" does not touch "parent_id".
	"parent": true, "report_to": true,
	// last_cause and remedy are the pending-kill tombstone's two free-text
	// fields (#8381). redactInstanceData blanks both — LastCause is the last
	// teardown error, whose ssh error text names the internal host, user, port
	// and can carry a key path; Remedy is built by KillForgetRemedy, which
	// embeds the session title and --repo <repoPath> inside a shell command.
	// A record the typed decode rejects must ship neither: the same
	// operator-private infrastructure detail the accepted record has blanked.
	// State, Since and Failures stay — they are the bounded enum, the age and
	// the count triage reads, and like every structural field above they are
	// absent from this map so the key-driven walk passes them through
	// unchanged (then the residual text scrub runs over them harmlessly).
	"last_cause": true, "remedy": true,
	// refusal is the needs-operator mark's free-text refusal (#8265).
	// redactInstanceData scrubs it via scrubDiagnostic — the same class as
	// LostRestoreFailure.Error and kill_pending.last_cause above — because it is
	// af-authored refusal text that QUOTES the recorded path and the observed
	// occupant, and the cleanup and identity refusals both render the session
	// title inside their remedies (the af sessions kill %q forms and the
	// worktree path). scrubDiagnostic's family consults r.titles and the tmux
	// names; the fallback's scrubJSON runs the GENERIC family
	// (genericBaseTextSpans), which does neither, so a title the typed path
	// scrubs in place ships verbatim on a record this path could not parse.
	// Blanking the scalar mirrors last_cause/remedy's per-field treatment
	// rather than dropping kill_needs_operator wholesale: Kind is a bounded
	// enum, Occupant is a branch ref or af-minted occupant kind, and At is a
	// timestamp — the same structural fields the typed path keeps verbatim —
	// and Path is already covered by the "path" entry above. A record the
	// typed decode rejects must never be less private than one it accepts.
	"refusal": true,
}

// redactUnknownJSON recursively rebuilds a decoded JSON value, blanking any
// value whose object key is in sensitiveJSONKeys and recursing everywhere else.
// Non-container leaves are returned unchanged (the caller text-scrubs them).
func redactUnknownJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if sensitiveJSONKeys[strings.ToLower(k)] {
				out[k] = redactedMarker
				continue
			}
			out[k] = redactUnknownJSON(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = redactUnknownJSON(e)
		}
		return out
	default:
		return v
	}
}
