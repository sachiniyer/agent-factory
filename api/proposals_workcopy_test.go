package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
)

// sandboxProposalDaemon is the fake daemon a sandbox session's af talks to: the
// in-process proposal service behind the scoped routes, acting as the bound
// session the way the daemon's sandbox handlers do.
type sandboxProposalDaemon struct {
	t        *testing.T
	dir      string // the session directory
	repoID   string
	operator func(method string, req, resp any) error
	calls    []sandboxCall
	// refuse, when set, answers a call in place of the daemon.
	refuse func(method string, n int) error
	// reply, when set, may change the daemon's reply.
	reply func(method string, resp any)
}

type sandboxCall struct {
	method string
	req    map[string]any
}

func stubSandboxProposalDaemon(t *testing.T) *sandboxProposalDaemon {
	t.Helper()
	setupRepoForCmd(t)
	host, _ := stubProposalDaemon(t)
	d := &sandboxProposalDaemon{t: t, dir: t.TempDir(), repoID: host.repoID, operator: callProposalRoute}
	t.Setenv("AF_DAEMON_URL", "http://127.0.0.1:1")
	t.Setenv("AF_DAEMON_TOKEN", "sandbox-token")
	stubCallerSession(t, func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{ID: proposalTestSessionID, Title: "me"}, true, nil
	})
	prevDir := proposalSessionDir
	proposalSessionDir = func() (string, error) { return d.dir, nil }
	t.Cleanup(func() { proposalSessionDir = prevDir })
	prev := callProposalRoute
	callProposalRoute = func(method string, req, resp any) error {
		raw, err := json.Marshal(req)
		if err != nil {
			return err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		d.calls = append(d.calls, sandboxCall{method, m})
		if d.refuse != nil {
			if err := d.refuse(method, len(d.calls)); err != nil {
				return err
			}
		}
		if (method == "AttachProposal" || method == "CheckpointProposal") && m["working_copy"] != true {
			return errors.New("the af in this sandbox is too old to keep a proposal working copy")
		}
		m["session_id"] = proposalTestSessionID
		err = d.operator(method, m, resp)
		if err == nil && d.reply != nil {
			d.reply(method, resp)
		}
		return err
	}
	t.Cleanup(func() { callProposalRoute = prev })
	// The proposal, created by a local session and edited by the user.
	if err := d.operator("StartProposal", daemon.StartProposalRequest{SessionID: proposalTestSessionID, Slug: "p", Docs: []string{"goals", "api"}}, &daemon.StartProposalResponse{}); err != nil {
		t.Fatal(err)
	}
	d.peerWrite("goals", "line one\nline two\nline three\n")
	d.peerWrite("api", "api one\n")
	// The session has seen those edits, so changes shows only later ones.
	if err := d.operator("PullProposalChanges", daemon.PullProposalChangesRequest{SessionID: proposalTestSessionID}, &daemon.PullProposalChangesResponse{}); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *sandboxProposalDaemon) peerWrite(doc, text string) {
	d.t.Helper()
	if err := d.operator("WriteProposalDoc", daemon.WriteProposalDocRequest{RepoID: d.repoID, Slug: "p", Doc: doc, Text: text, Author: "human"}, &daemon.WriteProposalDocResponse{}); err != nil {
		d.t.Fatal(err)
	}
}

func (d *sandboxProposalDaemon) storeText(doc string) string {
	d.t.Helper()
	var resp daemon.ReadProposalDocResponse
	if err := d.operator("ReadProposalDoc", daemon.ReadProposalDocRequest{RepoID: d.repoID, Slug: "p", Doc: doc}, &resp); err != nil {
		d.t.Fatal(err)
	}
	return resp.Text
}

func (d *sandboxProposalDaemon) doc(name string) string {
	return filepath.Join(d.dir, "proposal", "p", name+".md")
}

func (d *sandboxProposalDaemon) read(name string) string {
	d.t.Helper()
	raw, err := os.ReadFile(d.doc(name))
	if err != nil {
		d.t.Fatal(err)
	}
	return string(raw)
}

func (d *sandboxProposalDaemon) write(name, text string) {
	d.t.Helper()
	if err := os.WriteFile(d.doc(name), []byte(text), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

func (d *sandboxProposalDaemon) last(method string) map[string]any {
	d.t.Helper()
	for i := len(d.calls) - 1; i >= 0; i-- {
		if d.calls[i].method == method {
			return d.calls[i].req
		}
	}
	d.t.Fatalf("no %s call", method)
	return nil
}

func runProposalJSON(t *testing.T, cmd func() ([]byte, error)) map[string]any {
	t.Helper()
	out, err := cmd()
	if err != nil {
		t.Fatalf("%v (stdout %s)", err, out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("output is not a JSON object (%q): %v", out, err)
	}
	return m
}

func attachP(t *testing.T) ([]byte, error) {
	return runCmdCaptureStdout(t, proposalAttachCmd, []string{"p"})
}
func changesP(t *testing.T) ([]byte, error) { return runCmdCaptureStdout(t, proposalChangesCmd, nil) }
func checkpointP(t *testing.T) ([]byte, error) {
	return runCmdCaptureStdout(t, proposalCheckpointCmd, nil)
}

func TestProposalSandboxAttachChangesCheckpoint(t *testing.T) {
	d := stubSandboxProposalDaemon(t)

	got := runProposalJSON(t, func() ([]byte, error) { return attachP(t) })
	if got["path"] != filepath.Join(d.dir, "proposal", "p") {
		t.Fatalf("path = %v, want the working copy in the session directory", got["path"])
	}
	if want := proposal.WorkingCopyRules("p", filepath.Join(d.dir, "proposal", "p")); got["rules"] != want {
		t.Fatalf("rules = %v, want the working-copy rules", got["rules"])
	}
	if d.read("goals") != "line one\nline two\nline three\n" || d.read("api") != "api one\n" {
		t.Fatal("attach did not download the docs")
	}

	// A local edit and a peer's edit to another doc: changes pulls the peer's
	// and leaves the local one alone.
	d.write("goals", "line one\nline two, mine\nline three\n")
	d.peerWrite("api", "api one\napi two\n")
	got = runProposalJSON(t, func() ([]byte, error) { return changesP(t) })
	if edits, _ := got["edits"].([]any); len(edits) != 1 {
		t.Fatalf("changes = %v, want the peer's edit", got)
	}
	if d.read("api") != "api one\napi two\n" || d.read("goals") != "line one\nline two, mine\nline three\n" {
		t.Fatal("changes must pull the peer's doc and keep the edited one")
	}

	// A peer edits goals elsewhere; the checkpoint merges both.
	d.peerWrite("goals", "line zero\nline one\nline two\nline three\n")
	got = runProposalJSON(t, func() ([]byte, error) { return checkpointP(t) })
	req := d.last("CheckpointProposal")
	if docs, _ := req["docs"].([]any); req["working_copy"] != true || len(docs) != 1 || docs[0].(map[string]any)["doc"] != "goals.md" {
		t.Fatalf("checkpoint sent %v, want working_copy and only goals.md", req)
	}
	merged := "line zero\nline one\nline two, mine\nline three\n"
	if d.storeText("goals") != merged || d.read("goals") != merged {
		t.Fatalf("store %q, local %q; want both merged", d.storeText("goals"), d.read("goals"))
	}
	if docs, _ := got["docs"].([]any); len(docs) != 1 || docs[0].(map[string]any)["status"] != "merged" || docs[0].(map[string]any)["text"] != nil {
		t.Fatalf("checkpoint output = %v, want one merged doc without its text", got)
	}

	// Nothing edited: an empty checkpoint still says working_copy.
	runProposalJSON(t, func() ([]byte, error) { return checkpointP(t) })
	if req := d.last("CheckpointProposal"); req["working_copy"] != true || req["docs"] != nil {
		t.Fatalf("empty checkpoint sent %v, want working_copy and no docs", req)
	}
	if d.last("AttachProposal")["working_copy"] != true {
		t.Fatal("attach must send working_copy")
	}

	// The working copy is never in the workspace, and detach removes it.
	runProposalJSON(t, func() ([]byte, error) { return runCmdCaptureStdout(t, proposalDetachCmd, nil) })
	if _, err := os.Stat(filepath.Join(d.dir, "proposal", "p")); !os.IsNotExist(err) {
		t.Fatalf("detach left the working copy: %v", err)
	}
}

func TestProposalSandboxConflictKeepsLocalText(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	mine := "line one\nline two, mine\nline three\n"
	d.write("goals", mine)
	d.peerWrite("goals", "line one\nline two, theirs\nline three\n")

	// changes and a repeated attach both keep the edited doc.
	got := runProposalJSON(t, func() ([]byte, error) { return changesP(t) })
	if kept, _ := got["kept"].([]any); len(kept) != 1 || kept[0] != "goals.md" || d.read("goals") != mine {
		t.Fatalf("changes = %v, local %q; want goals.md kept", got, d.read("goals"))
	}
	if _, err := attachP(t); err != nil || d.read("goals") != mine {
		t.Fatalf("repeated attach: %v, local %q", err, d.read("goals"))
	}

	_, err := checkpointP(t)
	if err == nil || !strings.Contains(err.Error(), "goals.md (conflict)") || !strings.Contains(err.Error(), "delete the marker lines") {
		t.Fatalf("checkpoint = %v, want the conflict named with what to do", err)
	}
	conflicted := d.read("goals")
	for _, want := range []string{"<<<<<<< af: your edit", "line two, mine", "line two, theirs", ">>>>>>> af: proposal at "} {
		if !strings.Contains(conflicted, want) {
			t.Fatalf("conflicted doc lacks %q:\n%s", want, conflicted)
		}
	}
	if d.storeText("goals") != "line one\nline two, theirs\nline three\n" {
		t.Fatal("a conflict must commit nothing")
	}

	// An unresolved retry and another attach keep the markers on disk.
	if _, err := checkpointP(t); err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("unresolved checkpoint = %v", err)
	}
	if _, err := attachP(t); err != nil || d.read("goals") != conflicted {
		t.Fatalf("attach after a conflict: %v, local changed", err)
	}

	resolved := "line one\nline two, mine and theirs\nline three\n"
	d.write("goals", resolved)
	runProposalJSON(t, func() ([]byte, error) { return checkpointP(t) })
	if d.storeText("goals") != resolved || d.read("goals") != resolved {
		t.Fatal("the resolved doc did not land")
	}
}

func TestProposalSandboxRemovedDocStaysLocal(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("api", "api edited\n")
	if err := d.operator("RemoveProposalDoc", daemon.RemoveProposalDocRequest{RepoID: d.repoID, Slug: "p", Doc: "api", Author: "human"}, &daemon.RemoveProposalDocResponse{}); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpointP(t); err == nil || !strings.Contains(err.Error(), "api.md (removed)") {
		t.Fatalf("checkpoint = %v, want api.md reported removed", err)
	}
	if d.read("api") != "api edited\n" {
		t.Fatal("the removed doc's local text must stay")
	}
	runProposalJSON(t, func() ([]byte, error) { return checkpointP(t) })
	if docs := d.last("CheckpointProposal")["docs"]; docs != nil {
		t.Fatalf("a removed doc is sent again: %v", docs)
	}
}

func TestProposalSandboxPartialAttachWritesNothing(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	reads := 0
	d.refuse = func(method string, _ int) error {
		if method == "ReadProposalDoc" {
			if reads++; reads == 2 {
				return errors.New("callback unreachable")
			}
		}
		return nil
	}
	if _, err := attachP(t); err == nil || !strings.Contains(err.Error(), "nothing in") {
		t.Fatalf("attach = %v, want the failure and that nothing changed", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(d.dir, "proposal", "p")); len(entries) != 0 {
		t.Fatalf("a failed attach left docs behind: %v", entries)
	}
	if _, err := changesP(t); err == nil || !strings.Contains(err.Error(), "run af proposal attach") {
		t.Fatalf("changes after a failed attach = %v, want no working copy", err)
	}

	// A doc file af did not write is never replaced.
	d.refuse = nil
	if err := os.MkdirAll(filepath.Join(d.dir, "proposal", "p"), 0o700); err != nil {
		t.Fatal(err)
	}
	d.write("goals", "written by hand\n")
	if _, err := attachP(t); err == nil || !strings.Contains(err.Error(), "did not write") || d.read("goals") != "written by hand\n" {
		t.Fatalf("attach over a foreign file = %v, local %q", err, d.read("goals"))
	}
}

func TestProposalSandboxFailedPullIsRetried(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.peerWrite("api", "api two\n")
	d.refuse = func(method string, _ int) error {
		if method == "ReadProposalDoc" {
			return errors.New("callback unreachable")
		}
		return nil
	}
	if _, err := changesP(t); err == nil {
		t.Fatal("changes must report the failed download")
	}
	d.refuse = nil
	got := runProposalJSON(t, func() ([]byte, error) { return changesP(t) })
	if edits, _ := got["edits"].([]any); len(edits) != 0 || d.read("api") != "api two\n" {
		t.Fatalf("second changes = %v, local %q; want the earlier edit pulled", got, d.read("api"))
	}
}

func TestProposalSandboxOlderDaemonAndSizeLimit(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	d.refuse = func(string, int) error { return errors.New("unauthorized: missing or invalid bearer token") }
	if _, err := attachP(t); err == nil || !strings.Contains(err.Error(), "Upgrade af on the daemon's host") {
		t.Fatalf("attach against an older daemon = %v", err)
	}
	d.refuse = nil
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("goals", strings.Repeat("x", proposalRequestLimit))
	before := len(d.calls)
	if _, err := checkpointP(t); err == nil || !strings.Contains(err.Error(), "16 MiB") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("oversize checkpoint = %v", err)
	}
	if len(d.calls) != before {
		t.Fatal("an oversize checkpoint must not be sent")
	}
}

// A local session's af proposal is untouched: no working copy, no caller
// lookup, no working_copy field, and the daemon's reply printed as is.
func TestProposalLocalSessionOutputUnchanged(t *testing.T) {
	setupRepoForCmd(t)
	stubProposalSelf(t)
	stubProposalDaemon(t)
	stubCallerSession(t, func(context.Context) (session.InstanceData, bool, error) {
		t.Fatal("a local session must not look up a bound caller")
		return session.InstanceData{}, false, nil
	})
	prevDir := proposalSessionDir
	proposalSessionDir = func() (string, error) { t.Fatal("a local session has no working copy"); return "", nil }
	t.Cleanup(func() { proposalSessionDir = prevDir })
	inner := callProposalRoute
	var replies []any
	callProposalRoute = func(method string, req, resp any) error {
		if raw, _ := json.Marshal(req); strings.Contains(string(raw), "working_copy") {
			t.Fatalf("%s sent working_copy: %s", method, raw)
		}
		err := inner(method, req, resp)
		replies = append(replies, resp)
		return err
	}
	t.Cleanup(func() { callProposalRoute = inner })
	if _, err := runCmdCaptureStdout(t, proposalStartCmd, []string{"p"}); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []struct {
		name string
		run  func() ([]byte, error)
		want func(reply any) any
	}{
		{"attach", func() ([]byte, error) { return attachP(t) }, func(r any) any { return *r.(*daemon.AttachProposalResponse) }},
		{"checkpoint", func() ([]byte, error) { return checkpointP(t) }, func(r any) any { return *r.(*daemon.CheckpointProposalResponse) }},
	} {
		out, err := cmd.run()
		if err != nil {
			t.Fatalf("%s: %v", cmd.name, err)
		}
		reply := cmd.want(replies[len(replies)-1])
		data, err := marshalHuman(reply, "  ")
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != string(data)+"\n" {
			t.Fatalf("%s output changed:\n%s\nwant:\n%s", cmd.name, out, data)
		}
	}
}

// Text that exists only in the working copy is never deleted: a file the agent
// created and a doc others removed block detach and a slug change, and the
// slug change without a slug keeps the old directory.
func TestProposalSandboxDetachKeepsUntrackedFiles(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("notes", "the agent's own notes\n")
	d.write("api", "api edited\n")
	if err := d.operator("RemoveProposalDoc", daemon.RemoveProposalDocRequest{RepoID: d.repoID, Slug: "p", Doc: "api", Author: "human"}, &daemon.RemoveProposalDocResponse{}); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpointP(t); err == nil {
		t.Fatal("the removed doc must be reported")
	}
	for _, run := range []func() ([]byte, error){
		func() ([]byte, error) { return runCmdCaptureStdout(t, proposalDetachCmd, nil) },
		func() ([]byte, error) { return runCmdCaptureStdout(t, proposalAttachCmd, []string{"q"}) },
	} {
		if _, err := run(); err == nil || !strings.Contains(err.Error(), "api.md, notes.md") {
			t.Fatalf("detach or a slug change = %v, want api.md and notes.md named", err)
		}
	}
	if d.read("notes") != "the agent's own notes\n" || d.read("api") != "api edited\n" {
		t.Fatal("a refused detach lost a file")
	}

	// The session is attached elsewhere: attach without a slug refuses, and
	// the copy and its bookkeeping stay as they were.
	if err := d.operator("StartProposal", daemon.StartProposalRequest{SessionID: proposalTestSessionID, Slug: "q", Docs: []string{"goals"}}, &daemon.StartProposalResponse{}); err != nil {
		t.Fatal(err)
	}
	state, _ := os.ReadFile(filepath.Join(d.dir, "proposal", ".af", "state.json"))
	if _, err := runCmdCaptureStdout(t, proposalAttachCmd, nil); err == nil || !strings.Contains(err.Error(), "proposal q") || !strings.Contains(err.Error(), "af proposal attach p") {
		t.Fatalf("bare attach over uncheckpointed text = %v, want both proposals named", err)
	}
	if after, _ := os.ReadFile(filepath.Join(d.dir, "proposal", ".af", "state.json")); string(after) != string(state) {
		t.Fatal("the refused attach changed the bookkeeping")
	}
	if d.read("notes") != "the agent's own notes\n" || d.read("api") != "api edited\n" {
		t.Fatal("the refused attach lost a file")
	}

	// Moved out, the bare attach follows the session: only what af tracks is
	// removed, then the empty folder.
	for _, f := range []string{"notes", "api"} {
		if err := os.Rename(d.doc(f), filepath.Join(d.dir, f+".md")); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := runCmdCaptureStdout(t, proposalAttachCmd, nil); err != nil || !strings.Contains(string(out), filepath.Join(d.dir, "proposal", "q")) {
		t.Fatalf("attach = %s, %v; want the q working copy", out, err)
	}
	if _, err := os.Stat(filepath.Join(d.dir, "proposal", "p")); !os.IsNotExist(err) {
		t.Fatalf("the old copy's folder stayed: %v", err)
	}
	runProposalJSON(t, func() ([]byte, error) { return runCmdCaptureStdout(t, proposalDetachCmd, nil) })
	if _, err := os.Stat(filepath.Join(d.dir, "proposal", "q")); !os.IsNotExist(err) {
		t.Fatalf("detach left q behind: %v", err)
	}
}

// A file the agent created is named in the checkpoint reply, with what to do.
func TestProposalSandboxCheckpointNamesNewFiles(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("notes", "a new doc\n")
	got := runProposalJSON(t, func() ([]byte, error) { return checkpointP(t) })
	if files, _ := got["untracked"].([]any); len(files) != 1 || files[0] != "notes.md" {
		t.Fatalf("checkpoint = %v, want notes.md named as untracked", got)
	}
	if note, _ := got["untracked_note"].(string); !strings.Contains(note, "cannot add a doc") || !strings.Contains(note, "ask the user") {
		t.Fatalf("untracked_note = %q", note)
	}
	if docs := d.last("CheckpointProposal")["docs"]; docs != nil {
		t.Fatalf("an untracked file was sent: %v", docs)
	}
}

// A repeated attach repairs the copy: a doc the agent deleted, and a doc a
// lost changes reply left old, come back; an edited doc is still kept.
func TestProposalSandboxAttachRepairs(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.doc("goals")); err != nil {
		t.Fatal(err)
	}
	d.peerWrite("api", "api two\n")
	// The reply to this pull is lost: the cursor moves, the CLI never sees it.
	if err := d.operator("PullProposalChanges", daemon.PullProposalChangesRequest{SessionID: proposalTestSessionID}, &daemon.PullProposalChangesResponse{}); err != nil {
		t.Fatal(err)
	}
	if got := runProposalJSON(t, func() ([]byte, error) { return changesP(t) }); len(got["edits"].([]any)) != 0 || d.read("api") != "api one\n" {
		t.Fatalf("precondition: changes = %v, api %q", got, d.read("api"))
	}
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	if d.read("goals") != "line one\nline two\nline three\n" || d.read("api") != "api two\n" {
		t.Fatalf("attach did not repair: goals %q, api %q", d.read("goals"), d.read("api"))
	}
	d.write("api", "mine\n")
	d.peerWrite("api", "theirs\n")
	got := runProposalJSON(t, func() ([]byte, error) { return attachP(t) })
	if kept, _ := got["kept"].([]any); len(kept) != 1 || d.read("api") != "mine\n" {
		t.Fatalf("attach = %v, api %q; want the edited doc kept", got, d.read("api"))
	}
}

// P1: a working copy of p never checkpoints into, or pulls from, the proposal
// the session was attached to elsewhere since. The message names both.
func TestProposalSandboxNeverWritesIntoAnotherProposal(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("goals", "p's text\n")
	if err := d.operator("StartProposal", daemon.StartProposalRequest{SessionID: proposalTestSessionID, Slug: "q", Docs: []string{"goals"}}, &daemon.StartProposalResponse{}); err != nil {
		t.Fatal(err)
	}
	var qBefore daemon.ReadProposalDocResponse
	if err := d.operator("ReadProposalDoc", daemon.ReadProposalDocRequest{RepoID: d.repoID, Slug: "q", Doc: "goals"}, &qBefore); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() ([]byte, error){
		"checkpoint": func() ([]byte, error) { return checkpointP(t) },
		"changes":    func() ([]byte, error) { return changesP(t) },
	} {
		if _, err := run(); err == nil || !strings.Contains(err.Error(), "proposal q") || !strings.Contains(err.Error(), "holds proposal p") {
			t.Fatalf("%s while attached to q = %v, want both named", name, err)
		}
		if req := d.last(map[string]string{"checkpoint": "CheckpointProposal", "changes": "PullProposalChanges"}[name]); req["slug"] != "p" {
			t.Fatalf("%s sent %v, want slug p", name, req)
		}
	}
	var qAfter daemon.ReadProposalDocResponse
	if err := d.operator("ReadProposalDoc", daemon.ReadProposalDocRequest{RepoID: d.repoID, Slug: "q", Doc: "goals"}, &qAfter); err != nil {
		t.Fatal(err)
	}
	if qAfter.Text != qBefore.Text || qAfter.Commit != qBefore.Commit || d.storeText("goals") != "line one\nline two\nline three\n" {
		t.Fatal("a checkpoint for p changed q or p")
	}
	if d.read("goals") != "p's text\n" {
		t.Fatal("the working copy's text changed")
	}
}

// An edit saved while changes downloads other docs is not replaced.
func TestProposalSandboxEditDuringDownloadIsKept(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.peerWrite("goals", "peer goals\n")
	d.peerWrite("api", "peer api\n")
	d.refuse = func(method string, _ int) error {
		if method == "ReadProposalDoc" && d.last(method)["doc"] == "api.md" {
			d.write("goals", "agent edit\n")
		}
		return nil
	}
	got := runProposalJSON(t, func() ([]byte, error) { return changesP(t) })
	if d.read("goals") != "agent edit\n" || d.read("api") != "peer api\n" {
		t.Fatalf("goals %q, api %q: the agent's edit must survive the download", d.read("goals"), d.read("api"))
	}
	if kept, _ := got["kept"].([]any); len(kept) != 1 || kept[0] != "goals.md" {
		t.Fatalf("changes = %v, want goals.md kept", got)
	}

	// The same during detach: the doc stays and the command says so.
	// Undo the edit, so nothing is uncheckpointed, and attach to sync.
	d.refuse = nil
	d.write("goals", "line one\nline two\nline three\n")
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.refuse = func(method string, _ int) error {
		if method == "DetachProposal" {
			d.write("api", "edited while detaching\n")
		}
		return nil
	}
	if _, err := runCmdCaptureStdout(t, proposalDetachCmd, nil); err == nil || !strings.Contains(err.Error(), "api.md changed while af detached") {
		t.Fatalf("detach = %v, want the late edit named", err)
	}
	if d.read("api") != "edited while detaching\n" {
		t.Fatal("detach deleted a doc edited during it")
	}
}

// A reply that names an invalid proposal, or leaves out a doc that was sent,
// is never taken as success.
func TestProposalSandboxDistrustsAMalformedReply(t *testing.T) {
	d := stubSandboxProposalDaemon(t)
	d.reply = func(method string, resp any) {
		if r, ok := resp.(*daemon.AttachProposalResponse); ok {
			r.Slug = ".."
		}
	}
	if _, err := attachP(t); err == nil || !strings.Contains(err.Error(), "invalid proposal") {
		t.Fatalf("attach with a bad slug = %v", err)
	}
	if entries, _ := os.ReadDir(d.dir); len(entries) != 0 {
		t.Fatalf("a bad slug wrote into the session directory: %v", entries)
	}
	d.reply = nil
	if _, err := attachP(t); err != nil {
		t.Fatal(err)
	}
	d.write("goals", "mine\n")
	d.reply = func(method string, resp any) {
		if r, ok := resp.(*daemon.CheckpointProposalResponse); ok {
			r.Docs = nil
		}
	}
	if _, err := checkpointP(t); err == nil || !strings.Contains(err.Error(), "goals.md (not confirmed") {
		t.Fatalf("checkpoint with goals missing from the reply = %v", err)
	}
}

// The session directory is the one runtimetoken.SessionDir names; without the
// callback credential in it, af refuses rather than keep a copy there (a
// directory every session on a host shares would share the copy).
func TestProposalSessionDirNeedsTheCallbackCredential(t *testing.T) {
	_, err := proposalSessionDir()
	if err == nil || !strings.Contains(err.Error(), "has no af-callback.env") {
		t.Fatalf("proposalSessionDir from the test binary's directory = %v, want the refusal", err)
	}
}

// A doc edited after the caller checked keeps af's bookkeeping too (#8727
// review P3): without its pristine copy, attaching again would meet a file af
// cannot tell from an unknown one, and the archive check could not name it as
// an edit of the proposal.
func TestProposalSandboxRemoveTrackedKeepsBookkeepingForEditedDocs(t *testing.T) {
	dir := t.TempDir()
	wcDir := filepath.Join(dir, proposal.WorkingCopyDir)
	for path, text := range map[string]string{
		filepath.Join(wcDir, ".af", "state.json"):       `{"slug":"p","bases":{"a.md":"c1","b.md":"c1"}}`,
		filepath.Join(wcDir, ".af", "pristine", "a.md"): "base\n",
		filepath.Join(wcDir, ".af", "pristine", "b.md"): "base\n",
		filepath.Join(wcDir, "p", "a.md"):               "base\n",
		filepath.Join(wcDir, "p", "b.md"):               "edited meanwhile\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pwc, err := proposal.OpenWorkingCopy(dir)
	if err != nil {
		t.Fatal(err)
	}
	wc := &workingCopy{*pwc}
	edited, err := wc.removeTracked()
	if err != nil || len(edited) != 1 || edited[0] != "b.md" {
		t.Fatalf("removeTracked = %v, %v; want [b.md]", edited, err)
	}
	if _, err := os.Stat(filepath.Join(wcDir, ".af", "pristine", "b.md")); err != nil {
		t.Fatalf("the edited doc's pristine copy must stay: %v", err)
	}
	path, files, err := proposal.UncheckpointedIn(dir)
	if err != nil || path != filepath.Join(wcDir, "p") || len(files) != 1 || files[0] != "b.md" {
		t.Fatalf("the archive check must still see the edit under its proposal, got %q %v %v", path, files, err)
	}
}
