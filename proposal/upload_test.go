package proposal

import (
	"errors"
	"strings"
	"testing"
)

// The off-box checkpoint (#8654): a session whose agent cannot open the
// store's files sends each doc it edited in its working copy, with the commit
// the working copy read it at, and the store merges it against HEAD.

func mustHead(t *testing.T, s *Store) string {
	t.Helper()
	h, err := s.Head()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mustUpload(t *testing.T, s *Store, id string, docs ...DocUpload) *Checkpoint {
	t.Helper()
	cp, err := s.CheckpointUpload(id, "", docs)
	if err != nil {
		t.Fatal(err)
	}
	return cp
}

func docAtHead(t *testing.T, s *Store, rel string) string {
	t.Helper()
	text, err := s.fileAt(mustHead(t, s), rel)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func lastTrailers(t *testing.T, s *Store) string {
	t.Helper()
	out, err := s.git(nil, "log", "-1", "--format=%B", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUploadCommitsAsTheSessionAndMovesTheCursor(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals", "api")
	base := mustHead(t, s)
	cp := mustUpload(t, s, sessA,
		DocUpload{Doc: "goals", Text: "goals by A\n", Base: base},
		DocUpload{Doc: "api.md", Text: "api by A\n", Base: base})
	if cp.Commit == "" || cp.Cursor != cp.Commit || cp.Unseen != 0 {
		t.Fatalf("checkpoint = %+v, want one commit with the cursor on it", cp)
	}
	for _, d := range cp.Docs {
		if d.Status != UploadSaved || d.Base != cp.Commit || d.Text != "" {
			t.Fatalf("doc %+v: want saved at %s with no text echoed back", d, cp.Commit)
		}
	}
	if got := docAtHead(t, s, "p/goals.md"); got != "goals by A\n" {
		t.Fatalf("goals at HEAD = %q", got)
	}
	msg := lastTrailers(t, s)
	if !strings.Contains(msg, "Af-Author: agent") || !strings.Contains(msg, "Af-Session: "+sessA) {
		t.Fatalf("the commit must carry the session's stamp, got %q", msg)
	}
	if c := mustChanges(t, s, sessA); len(c.Edits) != 0 {
		t.Fatalf("a session's own upload must not show in its changes, got %+v", c.Edits)
	}
}

func TestUploadMergesSeparateEdits(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals")
	_, base, err := s.Write("p", "goals", "one\ntwo\nthree\nfour\nfive\n", agent(sessA))
	if err != nil {
		t.Fatal(err)
	}
	// Someone else edits the top, on disk, after the working copy was read.
	editOnDisk(t, s, "p", "goals.md", "ONE\ntwo\nthree\nfour\nfive\n")
	cp := mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: "one\ntwo\nthree\nfour\nFIVE\n", Base: base})
	want := "ONE\ntwo\nthree\nfour\nFIVE\n"
	if d := cp.Docs[0]; d.Status != UploadMerged || d.Text != want || d.Base != cp.Commit {
		t.Fatalf("doc = %+v, want merged %q at %s", d, want, cp.Commit)
	}
	if got := docAtHead(t, s, "p/goals.md"); got != want {
		t.Fatalf("HEAD = %q, want %q", got, want)
	}
	if cp.Unseen != 1 {
		t.Fatalf("the other edit is still unseen by changes, Unseen = %d", cp.Unseen)
	}
}

func TestUploadConflictKeepsBothVersionsAndCommitsNothing(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals", "api")
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	base := mustHead(t, s)
	mustUpload(t, s, sessB, DocUpload{Doc: "goals", Text: "B's line\n", Base: base})
	theirs := mustHead(t, s)
	cp := mustUpload(t, s, sessA,
		DocUpload{Doc: "goals", Text: "A's line\n", Base: base},
		DocUpload{Doc: "api", Text: "A's api\n", Base: base})
	var goals, api DocCheckpoint
	for _, d := range cp.Docs {
		switch d.Doc {
		case "goals.md":
			goals = d
		case "api.md":
			api = d
		}
	}
	if goals.Status != UploadConflict || goals.Base != theirs || goals.Theirs != "B's line\n" {
		t.Fatalf("goals = %+v, want a conflict against %s carrying B's text", goals, theirs)
	}
	for _, line := range []string{"<<<<<<< " + uploadOursLabel, "A's line", "B's line", ">>>>>>> " + uploadTheirsLabel(theirs)} {
		if !strings.Contains(goals.Text, line+"\n") {
			t.Fatalf("conflict text %q lacks %q", goals.Text, line)
		}
	}
	if got := docAtHead(t, s, "p/goals.md"); got != "B's line\n" {
		t.Fatalf("a conflict must leave B's commit in place, HEAD = %q", got)
	}
	if api.Status != UploadSaved || docAtHead(t, s, "p/api.md") != "A's api\n" {
		t.Fatalf("a conflict in one doc must not hold back another: api = %+v", api)
	}

	// Committing the marked text unresolved is refused; resolving it lands.
	cp = mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: goals.Text, Base: goals.Base})
	if d := cp.Docs[0]; d.Status != UploadUnresolved || cp.Commit != "" {
		t.Fatalf("unresolved markers: doc = %+v commit = %q, want refused", d, cp.Commit)
	}
	cp = mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: "A's line\nB's line\n", Base: goals.Base})
	if d := cp.Docs[0]; d.Status != UploadSaved || docAtHead(t, s, "p/goals.md") != "A's line\nB's line\n" {
		t.Fatalf("resolved: doc = %+v", d)
	}
}

func TestUploadAcceptsMarkersAfDidNotWrite(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals")
	example := "A conflict looks like this:\n\n<<<<<<< ours\nx\n=======\ny\n>>>>>>> theirs\n" +
		"<<<<<<< af: your edit (quoted)\n>>>>>>> af: proposal at main\n"
	cp := mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: example, Base: mustHead(t, s)})
	if d := cp.Docs[0]; d.Status != UploadSaved || docAtHead(t, s, "p/goals.md") != example {
		t.Fatalf("a doc quoting conflict markers must save, got %+v", d)
	}
}

func TestUploadOfARemovedDocIsReportedNotRecreated(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals", "api")
	base := mustHead(t, s)
	if _, _, err := s.RemoveDoc("p", "api", Committer{Author: AuthorHuman}); err != nil {
		t.Fatal(err)
	}
	cp := mustUpload(t, s, sessA,
		DocUpload{Doc: "api", Text: "edited after removal\n", Base: base},
		DocUpload{Doc: "goals", Text: "still here\n", Base: base})
	statuses := map[string]UploadStatus{}
	for _, d := range cp.Docs {
		statuses[d.Doc] = d.Status
	}
	if statuses["api.md"] != UploadRemoved || statuses["goals.md"] != UploadSaved {
		t.Fatalf("statuses = %v, want api removed and goals saved", statuses)
	}
	if docs, _ := s.Docs("p"); strings.Contains(strings.Join(docs, ","), "api") {
		t.Fatalf("a removed doc must not be recreated, docs = %v", docs)
	}
}

func TestUploadRetryAfterALostReplyIsANoOp(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals")
	base := mustHead(t, s)
	first := mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: "A\n", Base: base})
	again := mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: "A\n", Base: base})
	if again.Commit != "" || again.Docs[0].Status != UploadSaved || again.Docs[0].Base != first.Commit {
		t.Fatalf("retry = %+v, want nothing committed and the base moved to %s", again, first.Commit)
	}
}

func TestUploadSnapshotsLocalDiskEditsAsExternal(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals", "api")
	base := mustHead(t, s)
	// A local session's uncommitted edit to another doc must not be swept into
	// the off-box session's commit.
	editOnDisk(t, s, "p", "api.md", "local agent edit\n")
	cp := mustUpload(t, s, sessA, DocUpload{Doc: "goals", Text: "A\n", Base: base})
	files, _, err := s.commitDiff(cp.Commit, "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != "goals.md" {
		t.Fatalf("the upload commit touched %v, want only goals.md", files)
	}
	if got := docAtHead(t, s, "p/api.md"); got != "local agent edit\n" {
		t.Fatalf("the local edit must be committed before the upload, api at HEAD = %q", got)
	}
	parent, err := s.git(nil, "log", "-1", "--format=%B", cp.Commit+"^")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parent, "Af-Author: external") {
		t.Fatalf("the local edit must be committed as external, got %q", parent)
	}
}

func TestUploadRefusesBadRequestsBeforeWriting(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals")
	base := mustHead(t, s)
	big := strings.Repeat("x", maxDocSize+1)
	for name, docs := range map[string][]DocUpload{
		"duplicate":    {{Doc: "goals", Text: "a", Base: base}, {Doc: "goals.md", Text: "b", Base: base}},
		"bad name":     {{Doc: "../x", Text: "a", Base: base}},
		"missing base": {{Doc: "goals", Text: "a"}},
		"ref as base":  {{Doc: "goals", Text: "a", Base: "HEAD"}},
		"unknown base": {{Doc: "goals", Text: "a", Base: strings.Repeat("e", 40)}},
		"too large":    {{Doc: "goals", Text: big, Base: base}},
	} {
		if _, err := s.CheckpointUpload(sessA, "", docs); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := s.CheckpointUpload(sessB, "", []DocUpload{{Doc: "goals", Text: "a", Base: base}}); err == nil {
		t.Error("an unattached session must be refused")
	}
	if mustHead(t, s) != base {
		t.Fatal("a refused upload must commit nothing")
	}
}

// A working copy with nothing edited still checkpoints: nothing is committed,
// and the reply carries the slug and cursor as an on-disk checkpoint's does.
func TestUploadWithNoDocsCommitsNothing(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA, "goals")
	base := mustHead(t, s)
	cp := mustUpload(t, s, sessA)
	if cp.Slug != "p" || cp.Commit != "" || len(cp.Docs) != 0 {
		t.Fatalf("got %+v, want slug p, no commit and no docs", cp)
	}
	if mustHead(t, s) != base {
		t.Fatal("an empty upload must commit nothing")
	}
}

func TestServiceUploadPublishesTheAgentCommit(t *testing.T) {
	svc, host, store := newTestService(t)
	if _, err := svc.Start(sessA, "p", []string{"goals"}, false); err != nil {
		t.Fatal(err)
	}
	host.takeEvents()
	cp, err := svc.CheckpointUpload(sessA, "", []DocUpload{{Doc: "goals", Text: "A\n", Base: mustHead(t, store)}})
	if err != nil {
		t.Fatal(err)
	}
	ev := host.takeEvents()
	if len(ev) != 1 || ev[0].Doc != "goals.md" || ev[0].Commit == nil || *ev[0].Commit != cp.Commit || ev[0].Author != AuthorAgent {
		t.Fatalf("an upload commit must publish its doc, got %+v", ev)
	}
}

// A working copy of p never writes into q (#8654): a session attached to q
// that checkpoints or pulls for p changes nothing in either proposal, and its
// cursor stays.
func TestServiceWorkingCopyForAnotherProposalChangesNothing(t *testing.T) {
	svc, _, store := newTestService(t)
	if _, err := svc.Start(sessA, "p", []string{"goals"}, false); err != nil {
		t.Fatal(err)
	}
	base := mustHead(t, store)
	if _, err := svc.Start(sessA, "q", []string{"goals"}, false); err != nil {
		t.Fatal(err)
	}
	head := mustHead(t, store)
	cursor := func() string {
		c, err := store.gitTrim("rev-parse", cursorRefPrefix+sessA)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	before := cursor()
	if _, err := svc.CheckpointUpload(sessA, "p", []DocUpload{{Doc: "goals", Text: "p's text\n", Base: base}}); !errors.Is(err, ErrOtherProposal) ||
		!strings.Contains(err.Error(), "attached to q, not p") {
		t.Fatalf("checkpoint for p while attached to q = %v", err)
	}
	if _, err := svc.ChangesOf(sessA, "p"); !errors.Is(err, ErrOtherProposal) {
		t.Fatalf("changes for p while attached to q = %v", err)
	}
	if mustHead(t, store) != head || cursor() != before {
		t.Fatal("a request for another proposal committed or moved the cursor")
	}
	if _, err := svc.CheckpointUpload(sessA, "q", nil); err != nil {
		t.Fatalf("the attached proposal still checkpoints: %v", err)
	}
}
