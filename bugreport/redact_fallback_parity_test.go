package bugreport

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRedactInstancesFallbackRedactsHostPlacementArchivedWorkspace is the
// #5571 fallback guard for the off-box workstream's locators. A legacy/corrupt
// record that fails the typed decode (here `status` is a string) must still have
// host, placement, and archived_workspace redacted on the generic path — each
// can carry an internal hostname or a remote workspace locator the typed path
// digests or drops wholesale. Before the fix these keys were absent from
// sensitiveJSONKeys, so the operator's internal host names and remote workspace
// layout reached a publicly shared bundle verbatim.
func TestRedactInstancesFallbackRedactsHostPlacementArchivedWorkspace(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"host": "ZZHOSTZZ",
		"placement": {
			"host_alias": "ZZALIASZZ",
			"workspace": {"location": "ZZLOCZZ"}
		},
		"archived_workspace": {
			"host": "ZZARCHWSZZ",
			"dir": "/srv/ZZARCHDIRZZ",
			"branch": "feature/ZZARCHBRANCHZZ"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	for _, leak := range []string{
		"ZZHOSTZZ", "ZZALIASZZ", "ZZLOCZZ",
		"ZZARCHWSZZ", "ZZARCHDIRZZ", "ZZARCHBRANCHZZ",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q:\n%s", leak, out)
		}
	}
	// The keys survive (with redacted values) so triage still sees the row had
	// a host, a placement, and an archived workspace.
	for _, key := range []string{`"host"`, `"placement"`, `"archived_workspace"`} {
		if !strings.Contains(out, key) {
			t.Errorf("fallback dropped the key %s — the marker should keep it for triage:\n%s", key, out)
		}
	}
	// Safe structural fields still survive.
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "legacy-string-status") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsCallbackAndArchiveNonce is the #5571 W3.1
// and #5189 fallback guard for the callback refusal and archive nonce. Both are
// redacted on the typed path — callback_unavailable can embed the operator's
// configured callback endpoint, and archive_nonce is an unguessable occupancy
// proof — so the fallback must not ship them verbatim either.
func TestRedactInstancesFallbackRedactsCallbackAndArchiveNonce(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"callback_unavailable": "ZZCBUNAVAILZZ",
		"archive_nonce": "ZZARCHNONCEZZ"
	}]`)
	out := string(r.redactInstancesJSON(raw))
	for _, leak := range []string{"ZZCBUNAVAILZZ", "ZZARCHNONCEZZ"} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "leg-1") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsPruneIntent is the #5189 fallback guard for
// the prune intent's locators and nonces. The typed path collapses
// tombstone_path and worktree_path via collapsePathField and replaces
// leaf_name, leaf_nonce, and nonce with the marker. The fallback drops the
// whole prune_intent object wholesale, and mirrors the individual keys too so a
// legacy record that carries them at a different level is still covered.
func TestRedactInstancesFallbackRedactsPruneIntent(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"prune_intent": {
			"worktree_path": "/srv/ZZWTZZ",
			"tombstone_path": "/srv/ZZTOMBZZ",
			"leaf_name": "ZZLEAFNAMEZZ",
			"leaf_nonce": "ZZLEAFNONCEZZ",
			"nonce": "ZZNONCEZZ",
			"branch": "feature/keep-branch",
			"head": "abc123def456"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	for _, leak := range []string{
		"ZZWTZZ", "ZZTOMBZZ", "ZZLEAFNAMEZZ", "ZZLEAFNONCEZZ", "ZZNONCEZZ",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q:\n%s", leak, out)
		}
	}
	// The prune_intent key survives (with a redacted value) so triage still
	// sees the row had a prune intent.
	if !strings.Contains(out, `"prune_intent"`) {
		t.Errorf("fallback dropped the prune_intent key — the marker should keep it for triage:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsPruneIntentKeysAtTopLevel verifies the
// individual key entries (tombstone_path, leaf_name, leaf_nonce, nonce) are
// redacted even when they appear OUTSIDE prune_intent — a legacy or hand-edited
// record may carry them at a different level, and the map is deliberately broad
// and fail-safe.
func TestRedactInstancesFallbackRedactsPruneIntentKeysAtTopLevel(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"tombstone_path": "/srv/ZZTOMBZZ",
		"leaf_name": "ZZLEAFNAMEZZ",
		"leaf_nonce": "ZZLEAFNONCEZZ",
		"nonce": "ZZNONCEZZ"
	}]`)
	out := string(r.redactInstancesJSON(raw))
	for _, leak := range []string{"ZZTOMBZZ", "ZZLEAFNAMEZZ", "ZZLEAFNONCEZZ", "ZZNONCEZZ"} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q at the top level:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "leg-1") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsWorktreeMissingReason is the #5102 fallback
// guard for worktree.missing_reason. The typed path rebuilds it from af's own
// forms (with the path collapsed) or collapses it whole; the fallback blanks it
// — the reason embeds the worktree path, a user-meaningful repo location.
func TestRedactInstancesFallbackRedactsWorktreeMissingReason(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"worktree": {
			"missing_reason": "tracked worktree path /srv/ConfidentialClient/ZZMISSREASONZZ does not exist",
			"branch": "feature/test"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	if strings.Contains(out, "ZZMISSREASONZZ") {
		t.Errorf("fallback path leaked the missing_reason text:\n%s", out)
	}
	if strings.Contains(out, "ConfidentialClient") {
		t.Errorf("fallback path leaked a path embedded in missing_reason:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "feature/test") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsPushMode is the fallback guard for a docs
// tab's push_mode — a retired wire key (proposal push, #7442) that legacy or
// hand-edited records may still carry. The fallback blanks it wholesale — on a
// shape it could not parse it cannot distinguish the two enum words from a
// hand-edited string.
func TestRedactInstancesFallbackRedactsPushMode(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"tabs": [
			{"id": "tab-1", "push_mode": "ZZPUSHMODEZZ"},
			{"id": "tab-2", "push_mode": "auto"}
		]
	}]`)
	out := string(r.redactInstancesJSON(raw))
	if strings.Contains(out, "ZZPUSHMODEZZ") {
		t.Errorf("fallback path leaked a hand-edited push_mode:\n%s", out)
	}
	// "auto" is also blanked on the fallback path: this path cannot distinguish
	// the enum word from a hand-edited value, so it blanks both.
	if strings.Contains(out, `"push_mode": "auto"`) {
		t.Errorf("fallback path kept an enum push_mode — on a shape it could not parse, the value is blanked:\n%s", out)
	}
	// Tab ids survive for triage.
	if !strings.Contains(out, "tab-1") || !strings.Contains(out, "tab-2") {
		t.Errorf("fallback dropped safe structural tab ids:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsAllNewFields is the comprehensive guard: a
// single record that fails the typed decode and carries every field the #5571
// workstream, #5189, #5105, #5459, #7469, #8235, and #8381 added typed redactions
// for. Each field uses a distinct sentinel so a surviving value pinpoints exactly
// which key leaked. Negative controls (worktree_path, title, path) are redacted
// too, proving the fallback arm itself ran and the leak was the missing-key set.
func TestRedactInstancesFallbackRedactsAllNewFields(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "running",
		"title": "ZZTITLEZZ",
		"path": "/srv/ZZPATHZZ",
		"host": "ZZHOSTZZ",
		"callback_unavailable": "ZZCBUNAVAILZZ",
		"archive_nonce": "ZZARCHNONCEZZ",
		"placement": {"host_alias": "ZZALIASZZ", "workspace": {"location": "ZZLOCZZ"}},
		"archived_workspace": {"host": "ZZARCHWSZZ", "dir": "/srv/ZZARCHDIRZZ", "branch": "feature/ZZARCHBRANCHZZ"},
		"prune_intent": {
			"worktree_path": "/srv/ZZWTZZ",
			"tombstone_path": "/srv/ZZTOMBZZ",
			"leaf_name": "ZZLEAFNAMEZZ",
			"leaf_nonce": "ZZLEAFNONCEZZ",
			"nonce": "ZZNONCEZZ",
			"branch": "feature/keep-branch",
			"head": "abc123def456"
		},
		"worktree": {
			"missing_reason": "ZZMISSREASONZZ",
			"repo_path": "/srv/ZZREPOZZ",
			"branch": "feature/test"
		},
		"tabs": [
			{"id": "tab-1", "push_mode": "ZZPUSHMODEZZ"}
		],
		"runtime_server_socket": "/tmp/ZZSOCKETDIRZZ/ZZSOCKETLANEZZ/af",
		"runtime_server_pid": 1234,
		"parent": "ZZPARENTZZ",
		"report_to": "ZZREPORTTOZZ",
		"parent_id": "par-1",
		"kill_pending": {
			"state": "failing",
			"failures": 3,
			"since": "2026-12-01T10:00:00Z",
			"last_cause": "ssh: connect to host ZZKILLHOSTZZ port 2222: connection refused (ZZKILLUSRZZ@ZZKILLBOXZZ:~/.ssh/ZZKILLKEYZZ)",
			"remedy": "once you have confirmed its sandbox is gone, run af sessions kill --repo /srv/ZZKILLREPOZZ --forget-record -- ZZKILLTITLEZZ to drop af's record"
		},
		"kill_needs_operator": {
			"kind": "handle",
			"path": "/srv/ZZKNOPATHZZ",
			"occupant": "feature/keep-knop-branch",
			"refusal": "session \"ZZKNOTITLEZZ\" is tombstoned for backend \"ssh\", but its durable cleanup handle could not be rebuilt — run af sessions kill \"ZZKNOTITLEZZ\" to retry it now. Copy what you want to keep out of /home/alice/ZZKNOTITLEZZ first.",
			"at": "2026-12-10T10:00:00Z"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// Every sentinel that should be redacted — the new fields plus the
	// negative-control fields the fallback already covered.
	for _, leak := range []string{
		"ZZHOSTZZ", "ZZALIASZZ", "ZZLOCZZ",
		"ZZARCHWSZZ", "ZZARCHDIRZZ", "ZZARCHBRANCHZZ",
		"ZZCBUNAVAILZZ", "ZZARCHNONCEZZ",
		"ZZTOMBZZ", "ZZLEAFNAMEZZ", "ZZLEAFNONCEZZ", "ZZNONCEZZ",
		"ZZWTZZ", // worktree_path, a negative control already in the map
		"ZZMISSREASONZZ",
		"ZZPUSHMODEZZ",
		"ZZTITLEZZ",                       // title, a negative control already in the map
		"ZZPATHZZ",                        // path, a negative control already in the map
		"ZZREPOZZ",                        // repo_path, a negative control already in the map
		"ZZSOCKETDIRZZ", "ZZSOCKETLANEZZ", // runtime_server_socket (#7469)
		"ZZPARENTZZ",                                                // parent — resolved parent session title (#8235 PR 3)
		"ZZREPORTTOZZ",                                              // report_to — mail address / session title (#8235 PR 3)
		"ZZKILLHOSTZZ", "ZZKILLUSRZZ", "ZZKILLBOXZZ", "ZZKILLKEYZZ", // kill_pending.last_cause (#8381)
		"ZZKILLREPOZZ", "ZZKILLTITLEZZ", // kill_pending.remedy (#8381)
		"ZZKNOTITLEZZ", "ZZKNOPATHZZ", // kill_needs_operator.refusal/path (#8265)
	} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q:\n%s", leak, out)
		}
	}
	// Structural fields outside the dropped objects survive the fallback walk.
	// branch/head inside prune_intent do NOT survive: prune_intent is dropped
	// wholesale (the same trade runtime_cleanup and attention make), so the
	// per-field layout inside a record this path could not parse is not relied
	// on. The runtime_server_pid stays — it is a structural key collapsePathField
	// does not touch on the typed path, so it survives here too. parent_id stays
	// — it is a minted instance id like id, classified verbatim in
	// verbatimInstanceFields, and sensitiveJSONKeys matches "parent" exactly so
	// "parent_id" is untouched (#8235 PR 3). kill_pending's state/failures/since
	// stay — they are the bounded enum, the count, and the age the typed path
	// keeps (#8381); only last_cause and remedy are blanked, matching
	// redactInstanceData. kill_needs_operator's kind/occupant/at stay — they are
	// the bounded enum, the branch ref/occupant kind, and the timestamp the
	// typed path keeps verbatim (#8265); only refusal and path are blanked
	// (path by the existing "path" entry), matching redactInstanceData.
	for _, keep := range []string{"leg-1", "feature/test", "tab-1", "1234",
		`"runtime_server_socket"`,
		`"parent_id": "par-1"`,
		`"kill_pending"`,
		`"state": "failing"`, `"failures": 3`, `"since": "2026-12-01T10:00:00Z"`,
		`"kill_needs_operator"`,
		`"kind": "handle"`, `"occupant": "feature/keep-knop-branch"`, `"at": "2026-12-10T10:00:00Z"`} {
		if !strings.Contains(out, keep) {
			t.Errorf("fallback dropped safe structural field %q:\n%s", keep, out)
		}
	}
	// The redaction marker is present.
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected redaction markers on the fallback path:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsRuntimeServerSocket is the #7469 fallback
// guard for the tmux server socket path. redactInstanceData collapses
// RuntimeServerSocket via collapsePathField — the path sits under TMUX_TMPDIR
// and can carry a username and a lane scratch dir, user-chosen text the residual
// text scrub cannot reach on an arbitrary /tmp path (it matches only registered
// roots and $HOME, not /tmp or TMPDIR text). A record that fails the typed decode
// (here `status` is a string) must still have the socket redacted on the generic
// path — before runtime_server_socket was mirrored into sensitiveJSONKeys the
// value leaked verbatim into a publicly shared bundle while title beside it was
// blanked, strictly less private than the accepted record collapsePathField
// collapses to [redacted].
func TestRedactInstancesFallbackRedactsRuntimeServerSocket(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"title": "ZZTITLEZZ",
		"runtime_server_socket": "/tmp/ZZTMPTMPDIRZZ/laneZZ/af",
		"runtime_server_pid": 1234,
		"runtime_server_session_id": "$1"
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// Every user-chosen component of the socket path must be gone: the TMUX_TMPDIR
	// segment, the username-bearing lane scratch dir, and the basename.
	for _, leak := range []string{"ZZTMPTMPDIRZZ", "laneZZ"} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q from runtime_server_socket:\n%s", leak, out)
		}
	}
	// The runtime_server_socket key survives (with a redacted value) so triage
	// still sees the row recorded a server socket.
	if !strings.Contains(out, `"runtime_server_socket"`) {
		t.Errorf("fallback dropped the runtime_server_socket key — the marker should keep it for triage:\n%s", out)
	}
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected the redaction marker on the fallback path:\n%s", out)
	}
	// The pid/StartID pair and tmux's machine-minted session id stay verbatim on
	// the typed path (they are structural keys collapsePathField does not touch),
	// so they survive here too — only the socket scalar is blanked.
	if !strings.Contains(out, "1234") || !strings.Contains(out, "$1") {
		t.Errorf("fallback dropped safe structural runtime fields:\n%s", out)
	}
	// title is redacted (negative control proving the fallback arm ran).
	if strings.Contains(out, "ZZTITLEZZ") {
		t.Errorf("fallback path leaked the title sentinel:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "legacy-string-status") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsParentAndReportTo is the #8235 PR 3 fallback
// guard for the tree's two title-shaped fields. Commit 7eb79434 added
// InstanceData.Parent (wire key "parent", the resolved parent session title) and
// InstanceData.ReportTo (wire key "report_to", a mail address) and redacted both
// on the typed path (redactInstanceData blanks them, noteSession registers them
// for the log-tail scrub), but never mirrored them into the fallback path. A
// record that fails the typed decode (here status is a string) shipped both
// verbatim in the JSON bundle and left them unregistered for the log-tail scrub
// — strictly less private than the identical record the typed decode accepts.
func TestRedactInstancesFallbackRedactsParentAndReportTo(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"title": "ZZTITLEZZ",
		"parent": "ZZPARENTZZ",
		"report_to": "ZZREPORTTOZZ",
		"parent_id": "par-1"
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// Both title-shaped sentinels must be gone from the JSON bundle.
	for _, leak := range []string{"ZZPARENTZZ", "ZZREPORTTOZZ"} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q:\n%s", leak, out)
		}
	}
	// title is redacted (negative control proving the fallback arm ran).
	if strings.Contains(out, "ZZTITLEZZ") {
		t.Errorf("fallback path leaked the title sentinel:\n%s", out)
	}
	// The parent and report_to keys survive (with redacted values) so triage
	// still sees the row had a parent and a report target.
	for _, key := range []string{`"parent"`, `"report_to"`} {
		if !strings.Contains(out, key) {
			t.Errorf("fallback dropped the key %s — the marker should keep it for triage:\n%s", key, out)
		}
	}
	// parent_id is a minted instance id (structural, classified verbatim in
	// verbatimInstanceFields) — it must survive, and the exact key match of
	// sensitiveJSONKeys ensures "parent" does not clobber "parent_id".
	if !strings.Contains(out, `"parent_id": "par-1"`) {
		t.Errorf("fallback redacted the structural parent_id — \"parent\" must not match \"parent_id\":\n%s", out)
	}
	// Safe structural fields still survive.
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "legacy-string-status") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
	// The redaction marker is present.
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected redaction markers on the fallback path:\n%s", out)
	}
	// parent was registered for the log-tail scrub (noteTitle), matching the
	// typed path's r.noteTitle(d.Parent). Without this, a daemon log line naming
	// the parent session survives in the bundled log tail.
	if _, ok := r.titles["ZZPARENTZZ"]; !ok {
		t.Errorf("fallback did not register parent value \"ZZPARENTZZ\" for log-tail scrub; titles=%v", r.titles)
	}
	// report_to was registered for the log-tail scrub (noteTitle), matching the
	// typed path's r.noteTitle(d.ReportTo) unless d.ReportTo == "human".
	if _, ok := r.titles["ZZREPORTTOZZ"]; !ok {
		t.Errorf("fallback did not register report_to value \"ZZREPORTTOZZ\" for log-tail scrub; titles=%v", r.titles)
	}
	// End-to-end: the registered titles are actually scrubbed from a log line.
	scrubbed := r.scrubLog("session leg-1 parent ZZPARENTZZ report to ZZREPORTTOZZ")
	for _, leak := range []string{"ZZPARENTZZ", "ZZREPORTTOZZ"} {
		if strings.Contains(scrubbed, leak) {
			t.Errorf("scrubLog left %q in the log tail after fallback registration: %s", leak, scrubbed)
		}
	}
}

// TestRedactInstancesFallbackRedactsReportToHuman is the #8235 PR 3 fallback
// guard for report_to's reserved-literal exception. The typed path registers
// ReportTo for the log-tail scrub UNLESS it equals "human" (a reserved literal
// that is never user-authored), but still blanks it in the JSON. The fallback
// must match: "human" is redacted from the JSON bundle (it still identifies the
// dispatch shape) but is NOT registered as a title for the log-tail scrub,
// because "human" is not a session title and scrubbing it from logs would be
// nonsensical over-redaction.
func TestRedactInstancesFallbackRedactsReportToHuman(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"title": "ZZTITLEZZ",
		"parent": "ZZPARENTZZ",
		"report_to": "human"
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// report_to is blanked even when it is "human" — the typed path blanks
	// ReportTo unconditionally (if d.ReportTo != ""), so the fallback matches.
	if strings.Contains(out, `"report_to": "human"`) {
		t.Errorf("fallback left report_to \"human\" verbatim — the typed path blanks it:\n%s", out)
	}
	// "parent" is still redacted as a negative control.
	if strings.Contains(out, "ZZPARENTZZ") {
		t.Errorf("fallback path leaked parent sentinel:\n%s", out)
	}
	// "human" must NOT be in the titles set: it is a reserved literal, not a
	// session title. The typed path's noteSession skips registering it, and
	// the fallback must match.
	if _, ok := r.titles["human"]; ok {
		t.Errorf("fallback registered \"human\" as a title — it is a reserved literal, not user text; titles=%v", r.titles)
	}
}

// TestRedactInstancesFallbackRedactsKillPending is the #8381 fallback guard for
// the pending-kill tombstone's two free-text fields. Commit 81f1688e added
// InstanceData.KillPending (wire key "kill_pending") and redacted
// KillPending.LastCause and KillPending.Remedy on the typed path
// (redactInstanceData blanks both), but never mirrored their wire keys
// "last_cause" and "remedy" into sensitiveJSONKeys. A record that fails the
// typed decode (here `status` is a string) shipped both verbatim — LastCause is
// the last teardown error whose ssh error text names the internal host, user,
// port, and can carry a key path; Remedy is built by KillForgetRemedy, which
// embeds the session title and --repo <repoPath> inside a shell command —
// strictly less private than the identical record the typed decode accepts.
// State, Failures, and Since stay on both paths (bounded enum, count, age).
func TestRedactInstancesFallbackRedactsKillPending(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"title": "ZZTITLEZZ",
		"kill_pending": {
			"state": "failing",
			"failures": 3,
			"since": "2026-12-01T10:00:00Z",
			"last_cause": "ssh: connect to host ZZKILLHOSTZZ port 2222: connection refused (ZZKILLUSRZZ@ZZKILLBOXZZ:~/.ssh/ZZKILLKEYZZ)",
			"remedy": "once you have confirmed its sandbox is gone, run af sessions kill --repo /srv/ZZKILLREPOZZ --forget-record -- ZZKILLTITLEZZ to drop af's record"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// Every sensitive sentinel inside last_cause and remedy must be gone: the
	// internal host, the username, the ssh key path, the repo path, and the
	// session title the remedy embeds.
	for _, leak := range []string{
		"ZZKILLHOSTZZ", "ZZKILLUSRZZ", "ZZKILLBOXZZ", "ZZKILLKEYZZ",
		"ZZKILLREPOZZ", "ZZKILLTITLEZZ",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q from kill_pending:\n%s", leak, out)
		}
	}
	// title is redacted (negative control proving the fallback arm ran).
	if strings.Contains(out, "ZZTITLEZZ") {
		t.Errorf("fallback path leaked the title sentinel:\n%s", out)
	}
	// The last_cause and remedy keys survive (with redacted values) so triage
	// still sees the kill had a cause and a remedy.
	for _, key := range []string{`"last_cause"`, `"remedy"`, `"kill_pending"`} {
		if !strings.Contains(out, key) {
			t.Errorf("fallback dropped the key %s — the marker should keep it for triage:\n%s", key, out)
		}
	}
	// The structural fields the typed path keeps survive here too: state is the
	// bounded KillPending* enum, failures is the consecutive-failure count, and
	// since is the recorded age — all three are absent from sensitiveJSONKeys,
	// so the key-driven walk passes them through unchanged, exactly as
	// redactInstanceData leaves KillPending.State/Since/Failures intact.
	for _, keep := range []string{
		`"state": "failing"`, `"failures": 3`, `"since": "2026-12-01T10:00:00Z"`,
	} {
		if !strings.Contains(out, keep) {
			t.Errorf("fallback dropped safe kill_pending structural field %q:\n%s", keep, out)
		}
	}
	// The redaction marker is present.
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected the redaction marker on the fallback path:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "legacy-string-status") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}

// TestRedactInstancesFallbackRedactsKillNeedsOperatorRefusal is the #8265
// fallback guard for the needs-operator mark's refusal text. Commit 9a871016
// added InstanceData.KillNeedsOperator (wire key "kill_needs_operator") and
// scrubbed KillNeedsOperator.Refusal on the typed path via scrubDiagnostic — the
// same class as LostRestoreFailure.Error — but never mirrored the wire key
// "refusal" into sensitiveJSONKeys. The refusal is af-authored text that QUOTES
// the recorded path and the observed occupant, and the cleanup and identity
// refusals render the session title inside their remedies (the af sessions kill
// %q forms and the worktree path). The fallback's scrubJSON runs the GENERIC
// span family (genericBaseTextSpans), which does not consult r.titles or the
// tmux names, so on a record the typed decode rejects (here `status` is a
// string) the title shipped verbatim inside the refusal — strictly less private
// than the identical record the typed decode accepts. Kind, Occupant, and At
// stay on both paths (bounded enum, branch ref/occupant kind, timestamp); Path
// is blanked by the existing "path" entry.
func TestRedactInstancesFallbackRedactsKillNeedsOperatorRefusal(t *testing.T) {
	r := &redactor{}
	raw := json.RawMessage(`[{
		"id": "leg-1",
		"status": "legacy-string-status",
		"title": "ZZKNOTITLEZZ",
		"kill_needs_operator": {
			"kind": "handle",
			"path": "/srv/ZZKNOPATHZZ",
			"occupant": "feature/keep-branch",
			"refusal": "session \"ZZKNOTITLEZZ\" is tombstoned for backend \"ssh\", but its durable cleanup handle could not be rebuilt — run af sessions kill \"ZZKNOTITLEZZ\" to retry it now. Copy what you want to keep out of /home/alice/ZZKNOTITLEZZ first. See /home/alice/.agent-factory/instances/*/instances.json.",
			"at": "2026-12-10T10:00:00Z"
		}
	}]`)
	out := string(r.redactInstancesJSON(raw))
	// Every sensitive sentinel the refusal quotes must be gone: the session
	// title (in all three of its occurrences — the session %q lead, the af
	// sessions kill %q remedy, and the ~/title directory), the recorded
	// worktree path, and the AF-home glob the refusal instructs the operator
	// to read. Before the fix these all shipped verbatim because the generic
	// scrub family cannot see registered titles.
	for _, leak := range []string{
		"ZZKNOTITLEZZ", "ZZKNOPATHZZ",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("fallback path leaked %q from kill_needs_operator.refusal:\n%s", leak, out)
		}
	}
	// title is redacted (negative control proving the fallback arm ran).
	if strings.Contains(out, "ZZKNOTITLEZZ") {
		t.Errorf("fallback path leaked the title sentinel:\n%s", out)
	}
	// The kill_needs_operator and refusal keys survive (with a redacted
	// refusal value) so triage still sees the row had a needs-operator mark
	// and a refusal.
	for _, key := range []string{`"kill_needs_operator"`, `"refusal"`} {
		if !strings.Contains(out, key) {
			t.Errorf("fallback dropped the key %s — the marker should keep it for triage:\n%s", key, out)
		}
	}
	// The structural fields the typed path keeps survive here too: kind is the
	// bounded KillNeedsOperator* enum, occupant is the registered branch ref
	// or af-minted occupant kind, and at is the recorded timestamp — all
	// three are absent from sensitiveJSONKeys, so the key-driven walk passes
	// them through unchanged, exactly as redactInstanceData leaves
	// KillNeedsOperator.Kind/Occupant/At intact. Path is blanked by the
	// existing "path" entry, the same whole-value treatment every other
	// collapsePathField-collapsed scalar gets on this path.
	for _, keep := range []string{
		`"kind": "handle"`, `"occupant": "feature/keep-branch"`,
		`"at": "2026-12-10T10:00:00Z"`,
	} {
		if !strings.Contains(out, keep) {
			t.Errorf("fallback dropped safe kill_needs_operator structural field %q:\n%s", keep, out)
		}
	}
	// The refusal value itself is blanked (replaced by the marker) — NOT
	// scrubbed like the typed path's scrubDiagnostic. That is strictly more
	// private, which is the fallback's contract: a record the typed decode
	// rejects must never be less private than one it accepts. The generic
	// scrub family cannot consult r.titles, so blanking is the only way to
	// guarantee the embedded title does not leak.
	if !strings.Contains(out, `"refusal": "`+redactedMarker+`"`) {
		t.Errorf("fallback did not blank the refusal scalar — expected the marker:\n%s", out)
	}
	// The redaction marker is present.
	if !strings.Contains(out, redactedMarker) {
		t.Errorf("expected the redaction marker on the fallback path:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") || !strings.Contains(out, "legacy-string-status") {
		t.Errorf("fallback dropped safe structural fields:\n%s", out)
	}
}
