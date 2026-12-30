package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/proposal"
)

// The working-copy proposal routes (#8654) through every transport they are
// served on — the operator's control socket, the operator's token over HTTP,
// and an off-box session's callback credential — each from the client's
// request to its effect on the store.

const seededGoals = "a\nb\nc\nd\ne\n"

// seedProposal creates proposal p in project repoID with one doc, goals,
// holding seededGoals, and returns the store.
func seedProposal(t *testing.T, repoID, slug string) *proposal.Store {
	t.Helper()
	store, err := proposal.Open(repoID)
	require.NoError(t, err)
	require.NoError(t, store.Create(slug, []string{"goals"}, proposal.Committer{Author: proposal.AuthorHuman}))
	_, _, err = store.Write(slug, "goals", seededGoals, proposal.Committer{Author: proposal.AuthorHuman})
	require.NoError(t, err)
	return store
}

// proposalTransport sends one proposal route and decodes its reply into resp.
// sessionID is what the request claims; a bound credential replaces it.
type proposalTransport struct {
	name string
	call func(t *testing.T, f *scopeFixture, route string, req, resp any) error
}

func httpProposalTransport(name string, token func(f *scopeFixture) string) proposalTransport {
	return proposalTransport{name: name, call: func(t *testing.T, f *scopeFixture, route string, req, resp any) error {
		raw, err := json.Marshal(req)
		require.NoError(t, err)
		code, out := f.call(t, token(f), "/v1/"+route, string(raw))
		var env struct {
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &env), out)
		if env.Error != nil {
			return &httpRouteError{code: code, msg: env.Error.Message}
		}
		require.Equal(t, http.StatusOK, code, out)
		return json.Unmarshal(env.Data, resp)
	}}
}

type httpRouteError struct {
	code int
	msg  string
}

func (e *httpRouteError) Error() string { return e.msg }

var proposalTransports = []proposalTransport{
	{name: "control socket", call: func(t *testing.T, f *scopeFixture, route string, req, resp any) error {
		server := rpc.NewServer()
		require.NoError(t, server.RegisterName(controlServiceName, &controlServer{manager: f.mgr}))
		srvConn, cliConn := net.Pipe()
		go server.ServeConn(srvConn)
		client := rpc.NewClient(cliConn)
		defer func() { _ = client.Close() }()
		return client.Call(controlServiceName+"."+route, req, resp)
	}},
	httpProposalTransport("operator token", func(*scopeFixture) string { return "operator-token" }),
	httpProposalTransport("sandbox credential", func(f *scopeFixture) string { return f.secret }),
}

func TestProposalWorkingCopyRoutes_EveryTransport(t *testing.T) {
	for _, tr := range proposalTransports {
		t.Run(tr.name, func(t *testing.T) {
			f := newScopeFixture(t)
			store := seedProposal(t, f.repoA, "p")
			svc := f.mgr.proposalService()
			// The peer is attached too, so it can see what the caller commits.
			_, err := svc.Attach(f.peer.ID, "p", false)
			require.NoError(t, err)
			bound := tr.name == "sandbox credential"
			me := f.me.ID

			// Attach: the caller is attached. A bound caller gets no host path.
			var info AttachProposalResponse
			require.NoError(t, tr.call(t, f, "AttachProposal", AttachProposalRequest{SessionID: me, Slug: "p", WorkingCopy: true}, &info))
			assert.Equal(t, "p", info.Slug)
			assert.Equal(t, []string{"goals.md"}, info.Docs)
			if bound {
				assert.Empty(t, info.Path, "no daemon-host path reaches a sandbox")
				assert.Empty(t, info.Rules, "the rules name the host path, so the in-sandbox af writes its own")
			} else {
				assert.Equal(t, store.SlugPath("p"), info.Path)
			}
			slug, err := svc.Attached(me)
			require.NoError(t, err)
			require.Equal(t, "p", slug)

			// Read: the doc and the commit it is at.
			var doc ReadProposalDocResponse
			require.NoError(t, tr.call(t, f, "ReadProposalDoc", ReadProposalDocRequest{SessionID: me, Slug: "p", Doc: "goals"}, &doc))
			assert.Equal(t, seededGoals, doc.Text)
			require.NotEmpty(t, doc.Commit)

			// Pull: the peer's edit is shown, and the cursor moves past it.
			_, err = svc.Write(proposal.Target{SessionID: f.peer.ID}, "p", "goals", "A\nb\nc\nd\ne\n", proposal.AuthorAgent)
			require.NoError(t, err)
			var changes PullProposalChangesResponse
			require.NoError(t, tr.call(t, f, "PullProposalChanges", PullProposalChangesRequest{SessionID: me, Slug: "p"}, &changes))
			require.Len(t, changes.Edits, 1)
			assert.Equal(t, f.peer.ID, changes.Edits[0].Session)
			assert.Equal(t, []string{"goals.md"}, changes.Edits[0].Files)

			// Checkpoint from the base read before the peer's edit: the two
			// separate edits merge, and the commit is the caller's.
			var cp CheckpointProposalResponse
			require.NoError(t, tr.call(t, f, "CheckpointProposal", CheckpointProposalRequest{
				SessionID: me, WorkingCopy: true, Slug: "p", Docs: []proposal.DocUpload{{Doc: "goals", Text: "a\nb\nc\nd\nE\n", Base: doc.Commit}},
			}, &cp))
			require.Len(t, cp.Docs, 1)
			assert.Equal(t, proposal.UploadMerged, cp.Docs[0].Status)
			assert.Equal(t, "A\nb\nc\nd\nE\n", cp.Docs[0].Text)
			require.NotEmpty(t, cp.Commit)
			peerSees, err := svc.ChangesOf(f.peer.ID, "")
			require.NoError(t, err)
			require.Len(t, peerSees.Edits, 1)
			assert.Equal(t, cp.Commit, peerSees.Edits[0].Commit)
			assert.Equal(t, proposal.AuthorAgent, peerSees.Edits[0].Author)
			assert.Equal(t, me, peerSees.Edits[0].Session, "the commit is stamped with the calling session")

			// Detach: the attachment is gone.
			var detached DetachProposalResponse
			require.NoError(t, tr.call(t, f, "DetachProposal", DetachProposalRequest{SessionID: me}, &detached))
			assert.True(t, detached.Detached)
			slug, err = svc.Attached(me)
			require.NoError(t, err)
			assert.Empty(t, slug)
		})
	}
}

// Forged claims change nothing: the credential's own session is attached,
// read for and stamped, whatever session or project the request names.
func TestSandboxProposals_TheCredentialIsTheCaller(t *testing.T) {
	f := newScopeFixture(t)
	seedProposal(t, f.repoA, "p")
	svc := f.mgr.proposalService()
	_, err := svc.Attach(f.peer.ID, "p", false)
	require.NoError(t, err)

	var info AttachProposalResponse
	code, out := f.mailCall(t, f.secret, "/v1/AttachProposal",
		`{"slug":"p","working_copy":true,"session_id":"`+f.peer.ID+`"}`, &info)
	require.Equal(t, http.StatusOK, code, out)
	slug, err := svc.Attached(f.me.ID)
	require.NoError(t, err)
	assert.Equal(t, "p", slug, "the credential's session is attached, not the one the request names")

	var doc ReadProposalDocResponse
	code, out = f.mailCall(t, f.secret, "/v1/ReadProposalDoc", `{"slug":"p","doc":"goals","repo_id":"`+f.repoB+`"}`, &doc)
	require.Equal(t, http.StatusOK, code, out)

	var cp CheckpointProposalResponse
	code, out = f.mailCall(t, f.secret, "/v1/CheckpointProposal", `{"session_id":"`+f.peer.ID+`","working_copy":true,"slug":"p","docs":[{"doc":"goals","text":"mine\n","base":"`+doc.Commit+`"}]}`, &cp)
	require.Equal(t, http.StatusOK, code, out)
	require.NotEmpty(t, cp.Commit)
	peerSees, err := svc.ChangesOf(f.peer.ID, "")
	require.NoError(t, err)
	require.Len(t, peerSees.Edits, 1)
	assert.Equal(t, f.me.ID, peerSees.Edits[0].Session, "the daemon stamps the credential's session, never the request's")
}

// A slug that does not exist, one in another project, one this session is not
// attached to, and a malformed one all get the same text, so the routes are
// no existence oracle. So does a forged session, repo id or repo path.
func TestSandboxProposals_OneRefusalForEverythingOutOfScope(t *testing.T) {
	f := newScopeFixture(t)
	seedProposal(t, f.repoA, "p")
	seedProposal(t, f.repoA, "unattached")
	seedProposal(t, f.repoB, "foreign")
	otherPath := setupControlRepo(t)
	unavailable := errSandboxOutOfScope.Error() + ": " + refuseProposalUnavailable

	refusal := func(path, body string) string {
		t.Helper()
		code, out := f.call(t, f.secret, path, body)
		require.NotEqualf(t, http.StatusOK, code, "%s %s must be refused: %s", path, body, out)
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &env), out)
		return env.Error.Message
	}

	// Before any attachment, no doc can be read, even in the session's own project.
	assert.Equal(t, unavailable, refusal("/v1/ReadProposalDoc", `{"slug":"p","doc":"goals"}`))
	assert.Equal(t, errSandboxOutOfScope.Error()+": "+refuseProposalNotAttached, refusal("/v1/PullProposalChanges", `{"slug":"p"}`))

	for _, slug := range []string{"foreign", "nope", "Bad/../x", ""} {
		if slug == "" {
			// With no slug and no attachment, attach reports the session is not attached.
			assert.Equal(t, errSandboxOutOfScope.Error()+": "+refuseProposalNotAttached,
				refusal("/v1/AttachProposal", `{"working_copy":true}`))
			continue
		}
		assert.Equalf(t, unavailable, refusal("/v1/AttachProposal", `{"working_copy":true,"slug":`+jsonQuoted(slug)+`}`), "attach %q", slug)
	}

	code, out := f.call(t, f.secret, "/v1/AttachProposal", `{"working_copy":true,"slug":"p"}`)
	require.Equal(t, http.StatusOK, code, out)
	for _, body := range []string{
		`{"slug":"foreign","doc":"goals"}`,
		`{"slug":"unattached","doc":"goals"}`,
		`{"slug":"nope","doc":"goals"}`,
		`{"slug":"Bad/../x","doc":"goals"}`,
		`{"slug":"foreign","doc":"goals","session_id":"` + f.other.ID + `"}`,
		`{"slug":"foreign","doc":"goals","repo_id":"` + f.repoB + `"}`,
		`{"slug":"foreign","doc":"goals","repo_path":"` + otherPath + `"}`,
	} {
		assert.Equalf(t, unavailable, refusal("/v1/ReadProposalDoc", body), "read %s", body)
	}
	// The attached slug reads, and a doc name that is a path is still refused.
	code, out = f.call(t, f.secret, "/v1/ReadProposalDoc", `{"slug":"p","doc":"goals"}`)
	require.Equal(t, http.StatusOK, code, out)
	code, out = f.call(t, f.secret, "/v1/ReadProposalDoc", `{"slug":"p","doc":"../../../etc/passwd"}`)
	require.NotEqual(t, http.StatusOK, code, out)
	assert.NotContains(t, out, "root:")
}

// An older in-sandbox af gets a message that says so: an attach without
// working_copy would point its agent at docs it cannot open, a checkpoint
// without it would commit the store's files on disk under its name, and a
// pull or checkpoint without slug could reach a proposal the session was
// attached to after its working copy was made.
func TestSandboxProposals_AnOlderClientIsToldWhy(t *testing.T) {
	f := newScopeFixture(t)
	store := seedProposal(t, f.repoA, "p")
	head, err := store.Head()
	require.NoError(t, err)
	oldClient := errSandboxOutOfScope.Error() + ": " + refuseProposalOldClient
	for _, tc := range [][2]string{
		{"/v1/AttachProposal", `{"slug":"p"}`},
		{"/v1/CheckpointProposal", `{"docs":[]}`},
		{"/v1/CheckpointProposal", `{"working_copy":true,"docs":[]}`},
		{"/v1/PullProposalChanges", `{}`},
	} {
		_, out := f.call(t, f.secret, tc[0], tc[1])
		assert.Containsf(t, out, oldClient, "%s %s", tc[0], tc[1])
	}
	slug, err := f.mgr.proposalService().Attached(f.me.ID)
	require.NoError(t, err)
	assert.Empty(t, slug, "the refused attach attached nothing")
	after, err := store.Head()
	require.NoError(t, err)
	assert.Equal(t, head, after, "the refused checkpoint committed nothing")
}

// A checkpoint over the request limit is refused before any handler runs, and
// the sandbox reads why rather than the boundary's generic text.
func TestSandboxProposals_AnOversizeCheckpointSaysSo(t *testing.T) {
	f := newScopeFixture(t)
	orig := maxHTTPBodyBytes
	maxHTTPBodyBytes = 1 << 10
	t.Cleanup(func() { maxHTTPBodyBytes = orig })
	body := `{"working_copy":true,"docs":[{"doc":"goals","text":"` + strings.Repeat("x", 2<<10) + `","base":"` + strings.Repeat("e", 40) + `"}]}`
	code, out := f.call(t, f.secret, "/v1/CheckpointProposal", body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, code, out)
	assert.Contains(t, out, sandboxTooLargeMsg)
}

// An empty working-copy checkpoint over the control socket, where gob decodes
// an empty list as nil, commits nothing under the session's name: a doc edited
// on the host is committed as external, never as this session's edit.
func TestProposalWorkingCopyCheckpoint_EmptyOverGobCommitsNothingAsTheSession(t *testing.T) {
	f := newScopeFixture(t)
	store := seedProposal(t, f.repoA, "p")
	svc := f.mgr.proposalService()
	for _, id := range []string{f.me.ID, f.peer.ID} {
		_, err := svc.Attach(id, "p", false)
		require.NoError(t, err)
	}
	require.NoError(t, os.WriteFile(filepath.Join(store.SlugPath("p"), "goals.md"), []byte("edited on the host\n"), 0o644))

	var cp CheckpointProposalResponse
	require.NoError(t, proposalTransports[0].call(t, f, "CheckpointProposal",
		CheckpointProposalRequest{SessionID: f.me.ID, WorkingCopy: true, Docs: []proposal.DocUpload{}}, &cp))
	assert.Empty(t, cp.Commit, "nothing was sent, so nothing is committed as the session")
	peerSees, err := svc.ChangesOf(f.peer.ID, "")
	require.NoError(t, err)
	require.Len(t, peerSees.Edits, 1)
	assert.Equal(t, proposal.AuthorExternal, peerSees.Edits[0].Author, "the host edit is the store's external snapshot")
	assert.Empty(t, peerSees.Edits[0].Session)
}

// A working copy of p never writes into, or pulls from, q (#8654): a session
// attached to q since its copy was made is refused for p with one constant
// text, before anything is committed or its cursor moves.
func TestSandboxProposals_AnotherProposalsCopyChangesNothing(t *testing.T) {
	f := newScopeFixture(t)
	store := seedProposal(t, f.repoA, "p")
	seedProposal(t, f.repoA, "q")
	var doc ReadProposalDocResponse
	code, out := f.call(t, f.secret, "/v1/AttachProposal", `{"working_copy":true,"slug":"p"}`)
	require.Equal(t, http.StatusOK, code, out)
	code, out = f.mailCall(t, f.secret, "/v1/ReadProposalDoc", `{"slug":"p","doc":"goals"}`, &doc)
	require.Equal(t, http.StatusOK, code, out)
	_, err := f.mgr.proposalService().AttachWorkingCopy(f.me.ID, "q")
	require.NoError(t, err)
	head, err := store.Head()
	require.NoError(t, err)

	other := errSandboxOutOfScope.Error() + ": " + refuseProposalOtherSlug
	for _, tc := range [][2]string{
		{"/v1/CheckpointProposal", `{"working_copy":true,"slug":"p","docs":[{"doc":"goals","text":"p's text\n","base":"` + doc.Commit + `"}]}`},
		{"/v1/PullProposalChanges", `{"slug":"p"}`},
	} {
		code, out := f.call(t, f.secret, tc[0], tc[1])
		require.NotEqualf(t, http.StatusOK, code, "%s: %s", tc[0], out)
		assert.Containsf(t, out, other, "%s", tc[0])
	}
	after, err := store.Head()
	require.NoError(t, err)
	assert.Equal(t, head, after, "nothing is committed to either proposal")
	// The cursor did not move: q's own pull still sees nothing new and succeeds.
	var changes PullProposalChangesResponse
	code, out = f.mailCall(t, f.secret, "/v1/PullProposalChanges", `{"slug":"q"}`, &changes)
	require.Equal(t, http.StatusOK, code, out)
	text, _, err := store.Read("q", "goals")
	require.NoError(t, err)
	assert.Equal(t, seededGoals, text, "q's doc is untouched")
}

// A cut-off changes reply (#8965) reaches a sandbox without its next hint,
// which names the daemon's proposal folder: the raw body carries no host path,
// while remaining and truncated still let the working copy write its own.
func TestSandboxProposals_ChangesNextNeverReachesSandbox(t *testing.T) {
	f := newScopeFixture(t)
	store := seedProposal(t, f.repoA, "p")
	code, out := f.call(t, f.secret, "/v1/AttachProposal", `{"working_copy":true,"slug":"p"}`)
	require.Equal(t, http.StatusOK, code, out)
	var big strings.Builder
	for i := 0; big.Len() < 100<<10; i++ {
		fmt.Fprintf(&big, "line %d\n", i)
	}
	human := proposal.Committer{Author: proposal.AuthorHuman}
	_, _, err := store.Write("p", "goals", big.String(), human)
	require.NoError(t, err)
	_, _, err = store.Write("p", "goals", "small\n", human)
	require.NoError(t, err)

	code, out = f.call(t, f.secret, "/v1/PullProposalChanges", `{"slug":"p"}`)
	require.Equal(t, http.StatusOK, code, out)
	assert.NotContains(t, out, store.SlugPath("p"), "no daemon-host path reaches a sandbox")
	assert.NotContains(t, out, `"next"`, "next is daemon text naming the host folder")
	var env struct {
		Data PullProposalChangesResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env), out)
	require.Len(t, env.Data.Edits, 1)
	assert.True(t, env.Data.Edits[0].Truncated)
	assert.Equal(t, 1, env.Data.Remaining)
}
