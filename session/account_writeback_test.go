package session

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Write-back is a versioned compare-and-swap from a bounded stream (#5864, #5865).
// These tables run the interleavings two sessions on ONE registry account can
// produce, against a real filesystem.

type sharedAccount struct {
	t        *testing.T
	registry string // the registry's credential file
	a, b     *sandboxWorkspace
}

// sharedCred mints a structurally valid refresh of the account the fixture
// registers: the same identity ("acct-shared"), rotating token — what the
// pulled-content gate passes. A DIFFERENT accountID mints a foreign credential
// the gate must refuse.
func sharedCred(token string) string { return fakeClaudeCred(token, "acct-shared") }
func otherCred(token string) string  { return fakeClaudeCred(token, "acct-other") }

func newSharedAccount(t *testing.T) *sharedAccount {
	t.Helper()
	acct := writeAccount(t, "claude", sharedCred("v0"))
	s := &sharedAccount{t: t, registry: filepath.Join(acct.Dir, ".credentials.json"),
		a: workspaceOn(t, acct, "box1"), b: workspaceOn(t, acct, "box1")}
	require.NoError(t, s.a.syncAccountIn(time.Minute))
	require.NoError(t, s.b.syncAccountIn(time.Minute))
	return s
}

// refresh is the agent on the host rotating its token inside its own scope.
func (s *sharedAccount) refresh(w *sandboxWorkspace, token string) {
	s.t.Helper()
	require.NoError(s.t, os.WriteFile(filepath.Join(w.AccountDir(), ".credentials.json"), []byte(sharedCred(token)), 0o600))
}

func (s *sharedAccount) reg() string {
	s.t.Helper()
	b, err := os.ReadFile(s.registry)
	require.NoError(s.t, err)
	return string(b)
}

func (s *sharedAccount) writeBack(w *sandboxWorkspace) accountWriteBack {
	s.t.Helper()
	res, err := w.writeBackAccount(time.Minute)
	require.NoError(s.t, err)
	return res
}

func TestWriteBackInterleavingsNeverLetAStaleSnapshotWin(t *testing.T) {
	wholeCopySync(t)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, s *sharedAccount)
	}{
		{"A refreshes, then B (unchanged, stale) tears down", func(t *testing.T, s *sharedAccount) {
			s.refresh(s.a, "A1")
			assert.Equal(t, 1, s.writeBack(s.a).Written)
			res := s.writeBack(s.b) // B's host copy is still v0: not a refresh
			assert.Zero(t, res.Written)
			assert.Empty(t, res.Skipped, "an unchanged file is not news, so it is not even a conflict")
			assert.Equal(t, sharedCred("A1"), s.reg(), "B's stale snapshot must not roll A's refresh back (#5864)")
		}},
		{"B tears down first (unchanged), then A refreshes", func(t *testing.T, s *sharedAccount) {
			assert.Zero(t, s.writeBack(s.b).Written)
			assert.Equal(t, sharedCred("v0"), s.reg())
			s.refresh(s.a, "A1")
			assert.Equal(t, 1, s.writeBack(s.a).Written)
			assert.Equal(t, sharedCred("A1"), s.reg())
		}},
		{"both refreshed: the second writer loses, visibly", func(t *testing.T, s *sharedAccount) {
			s.refresh(s.a, "A1")
			s.refresh(s.b, "B1")
			assert.Equal(t, 1, s.writeBack(s.a).Written)
			res := s.writeBack(s.b)
			assert.Zero(t, res.Written)
			assert.Equal(t, []string{".credentials.json"}, res.Skipped, "the skip is reported, not silent")
			assert.Equal(t, sharedCred("A1"), s.reg(), "a fresher registry is never overwritten by an older baseline")
		}},
		{"the same, in the other order", func(t *testing.T, s *sharedAccount) {
			s.refresh(s.a, "A1")
			s.refresh(s.b, "B1")
			assert.Equal(t, 1, s.writeBack(s.b).Written)
			assert.Equal(t, []string{".credentials.json"}, s.writeBack(s.a).Skipped)
			assert.Equal(t, sharedCred("B1"), s.reg())
		}},
		{"a session keeps writing back from what it last wrote", func(t *testing.T, s *sharedAccount) {
			s.refresh(s.a, "A1")
			assert.Equal(t, 1, s.writeBack(s.a).Written)
			s.refresh(s.a, "A2")
			assert.Equal(t, 1, s.writeBack(s.a).Written, "the baseline advanced with the write")
			assert.Equal(t, sharedCred("A2"), s.reg())
			assert.Zero(t, s.writeBack(s.a).Written, "and an unchanged file after that is not a refresh")
		}},
		{"the account was removed: never resurrected", func(t *testing.T, s *sharedAccount) {
			require.NoError(t, os.Remove(s.registry))
			s.refresh(s.a, "A1")
			res := s.writeBack(s.a)
			assert.Zero(t, res.Written)
			assert.Equal(t, []string{".credentials.json"}, res.Skipped)
			assert.NoFileExists(t, s.registry)
		}},
		{"a process with no sync-in baseline writes nothing back", func(t *testing.T, s *sharedAccount) {
			s.a.syncedVersion = nil
			s.refresh(s.a, "A1")
			res := s.writeBack(s.a)
			assert.Zero(t, res.Written)
			assert.Equal(t, []string{".credentials.json"}, res.Skipped)
			assert.Equal(t, sharedCred("v0"), s.reg())
		}},
		{"teardown goes through the same rule", func(t *testing.T, s *sharedAccount) {
			s.refresh(s.a, "A1")
			require.NoError(t, s.a.teardownAccount(time.Minute))
			require.NoError(t, s.b.teardownAccount(time.Minute))
			assert.Equal(t, sharedCred("A1"), s.reg())
			assert.NoDirExists(t, s.a.AccountDir())
			assert.NoDirExists(t, s.b.AccountDir())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newSharedAccount(t)) })
	}
}

// Two teardowns racing, both holding a refresh: exactly one wins, whole — the
// registry is never a mix and never lost.
func TestConcurrentTeardownsPickExactlyOneWinner(t *testing.T) {
	wholeCopySync(t)
	for i := 0; i < 25; i++ {
		s := newSharedAccount(t)
		s.refresh(s.a, "A1")
		s.refresh(s.b, "B1")
		var wg sync.WaitGroup
		results := make([]accountWriteBack, 2)
		for n, w := range []*sandboxWorkspace{s.a, s.b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := w.writeBackAccount(time.Minute)
				assert.NoError(t, err)
				results[n] = res
			}()
		}
		wg.Wait()
		assert.Equal(t, 1, results[0].Written+results[1].Written, "exactly one write-back lands")
		assert.Equal(t, 1, len(results[0].Skipped)+len(results[1].Skipped), "the other is a reported skip")
		assert.Contains(t, []string{sharedCred("A1"), sharedCred("B1")}, s.reg())
	}
}

// --- the bound ---

// archiveOf builds a tar of the named files.
func archiveOf(t *testing.T, files map[string][]byte, order []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range order {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(files[name])), Typeflag: tar.TypeReg}))
		_, err := tw.Write(files[name])
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// A host that sends an oversized or truncated archive is refused whole, and the
// registry is left exactly as it was — nothing is written until every entry parsed.
func TestWriteBackRefusesAnOversizedOrTruncatedArchive(t *testing.T) {
	acct := writeAccount(t, "gemini", fakeGeminiOAuthCreds("g0", "acct-gem"))
	creds := map[string][]byte{}
	rels := accountCredentialRel["gemini"]
	for _, rel := range rels {
		creds[rel] = []byte(fakeGeminiCredFile(rel, "refreshed", "acct-gem"))
	}
	good := archiveOf(t, creds, rels)

	for _, tc := range []struct {
		name string
		out  []byte
		want string
	}{
		{"oversized: more bytes than the bound", bytes.Repeat([]byte("x"), int(accountArchiveLimit("gemini"))+10), "bound"},
		{"truncated mid-entry", good[:len(good)-700], "unreadable archive"},
		{"truncated after the first entry", good[:512+512+512], ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &sandboxWorkspace{shell: fixedOutputShell{out: tc.out}, SessionDir: "/s",
				spec:          ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
				syncedVersion: map[string]string{}}
			for _, rel := range rels {
				b, _ := os.ReadFile(filepath.Join(acct.Dir, filepath.FromSlash(rel)))
				if b != nil {
					w.syncedVersion[rel] = accountVersion(b)
				}
			}
			before, _ := os.ReadFile(filepath.Join(acct.Dir, rels[0]))
			_, err := w.writeBackAccount(time.Second)
			require.Error(t, err)
			if tc.want != "" {
				assert.Contains(t, err.Error(), tc.want)
			}
			after, _ := os.ReadFile(filepath.Join(acct.Dir, rels[0]))
			assert.Equal(t, string(before), string(after), "a refused archive writes nothing, not even its valid entries")
		})
	}
}

// The bound holds WHILE STREAMING: past the limit the writer refuses and cancels,
// and never holds more than the limit.
func TestLimitWriterNeverHoldsPastItsLimit(t *testing.T) {
	cancelled := false
	lw := &limitWriter{limit: 100, cancel: func() { cancelled = true }}
	n, err := lw.Write(bytes.Repeat([]byte("a"), 60))
	require.NoError(t, err)
	assert.Equal(t, 60, n)
	n, err = lw.Write(bytes.Repeat([]byte("b"), 60))
	require.ErrorIs(t, err, ErrOutputOverLimit)
	assert.Equal(t, 40, n, "only the room that was left is accepted")
	assert.True(t, cancelled, "the command is cancelled the moment the limit is crossed")
	assert.LessOrEqual(t, lw.buf.Len(), 100)
	_, err = lw.Write([]byte("more"))
	require.ErrorIs(t, err, ErrOutputOverLimit)
	assert.LessOrEqual(t, lw.buf.Len(), 100)
}

// The production path: a command that would stream forever is killed at the bound,
// through the real command composition, and returns promptly with the bound error.
func TestRunLimitedKillsAnEndlessStreamAtTheBound(t *testing.T) {
	p := &sandboxProvisioner{sshCmd: "sh -c"} // runs the script locally, same composition as ssh
	start := time.Now()
	done := make(chan struct{})
	var out []byte
	var err error
	go func() {
		out, err = p.RunLimited(30*time.Second, "yes x", nil, 4096)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("RunLimited did not return: the endless stream was not killed at the bound")
	}
	require.ErrorIs(t, err, ErrOutputOverLimit)
	assert.Nil(t, out, "nothing past the bound is returned")
	assert.Less(t, time.Since(start), 15*time.Second)

	// Within the bound it behaves like Run.
	ok, err := p.RunLimited(30*time.Second, "printf hello", nil, 4096)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(ok))
}

// RunLimited captures the command's stderr into a bounded buffer, but cmd.Stderr
// is set, which disables execgroup's own attachment of that capture to an
// *exec.ExitError. A failed read-back must therefore attach the bounded stderr
// itself, the same way execgroup.Output and tmux's probe_liveness do; otherwise
// the ssh/remote diagnostics ("Permission denied", "Connection refused", a tar
// error) are captured and then dropped on every return path, leaving only a bare
// "exit status N".
func TestRunLimitedAttachesCapturedStderrToExitError(t *testing.T) {
	p := &sandboxProvisioner{sshCmd: "sh -c"} // runs the script locally, same composition as ssh
	out, err := p.RunLimited(30*time.Second, "echo AF-RUNLIMITED-MARKER-9f3c >&2; exit 3", nil, 1<<20)
	require.Error(t, err)
	assert.Empty(t, out, "the marker is on stderr; nothing reaches stdout")

	var ee *exec.ExitError
	require.True(t, errors.As(err, &ee), "RunLimited returns the *exec.ExitError: %v", err)
	assert.Equal(t, 3, ee.ExitCode())
	require.NotNil(t, ee.Stderr, "the bounded stderr must be attached, not captured and dropped")
	assert.Contains(t, string(ee.Stderr), "AF-RUNLIMITED-MARKER-9f3c",
		"the ssh/remote diagnostics must travel with the *exec.ExitError")

	// A failure with nothing on stderr leaves Stderr unset: no spurious attachment.
	_, err = p.RunLimited(30*time.Second, "exit 3", nil, 1<<20)
	require.Error(t, err)
	require.True(t, errors.As(err, &ee))
	assert.Equal(t, 3, ee.ExitCode())
	assert.Empty(t, ee.Stderr, "a failure with no stderr attaches nothing")
}

// The operator's only signal for a failed read-back is a warning log that renders
// the error with %v, and %v on an *exec.ExitError renders only "exit status N". So
// the captured stderr must also reach the error's own message — the same way
// syncAccountIn and reap embed captured output — not only the Stderr field.
func TestWriteBackSurfacesStderrFromAFailedReadBack(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	// sshCmd fails the read-back with a marker on stderr, the way a real ssh
	// failure ("Permission denied", "Connection refused") or a remote tar error
	// would. buildRunCommand runs it through the real composition, so the marker
	// genuinely flows into RunLimited's boundedBuffer.
	p := &sandboxProvisioner{sshCmd: "sh -c 'echo AF-READBACK-MARKER-9f3c >&2; exit 3'"}
	w := &sandboxWorkspace{shell: p, SessionDir: "/s",
		spec:          ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
		syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))}}
	_, err := w.writeBackAccount(time.Second)
	require.Error(t, err)

	// The marker is the operator's diagnosis; it must be in the logged message.
	assert.Contains(t, err.Error(), "AF-READBACK-MARKER-9f3c")
	assert.Contains(t, err.Error(), "reading account", "the read-back framing is preserved")

	// And on the *exec.ExitError for errors.As consumers.
	var ee *exec.ExitError
	require.True(t, errors.As(err, &ee))
	assert.Contains(t, string(ee.Stderr), "AF-READBACK-MARKER-9f3c")

	// A failed read-back never reaches the archive parser, so the registry is untouched.
	got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
	assert.Equal(t, sharedCred("v0"), string(got))
}

// A read-back that fails with no stderr keeps the bare message form — no empty
// ": :" artifact is introduced by the detail embedding.
func TestWriteBackKeepsTheBareMessageWhenStderrIsEmpty(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	p := &sandboxProvisioner{sshCmd: "sh -c 'exit 3'"}
	w := &sandboxWorkspace{shell: p, SessionDir: "/s",
		spec:          ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
		syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))}}
	_, err := w.writeBackAccount(time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `reading account "work-claude" back from the host failed: exit status 3`)
	assert.NotContains(t, err.Error(), "failed: :",
		"no empty-detail artifact when the failure carried no stderr")
}

// A timed-out read-back is the case where the diagnostic matters most: a stalled
// remote tar, or an ssh auth prompt, writes its reason to stderr and then stays
// alive until the deadline. The timeout branch used to replace the error with one
// that wrapped only ctx.Err(), so the stderr RunLimited had captured was dropped
// and the operator saw a bare timeout (#7323). The error must carry the stderr
// AND stay classifiable as a timeout.
func TestRunLimitedKeepsCapturedStderrOnTimeout(t *testing.T) {
	p := &sandboxProvisioner{sshCmd: "sh -c"} // runs the script locally, same composition as ssh
	start := time.Now()
	out, err := p.RunLimited(time.Second, "echo AF-RUNLIMITED-TIMEOUT-MARKER-7323 >&2; sleep 60", nil, 1<<20)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 30*time.Second, "the deadline ended the command, not the sleep")
	assert.Empty(t, out, "the marker is on stderr; nothing reaches stdout")
	require.ErrorIs(t, err, context.DeadlineExceeded, "a timeout stays classifiable as a timeout")
	assert.Contains(t, err.Error(), "timed out after", "the timeout framing is preserved")
	assert.Equal(t, "AF-RUNLIMITED-TIMEOUT-MARKER-7323", accountReadBackStderr(err),
		"the bounded stderr must travel with the timeout, not be captured and dropped")

	// A timeout with nothing on stderr carries none: no spurious attachment.
	_, err = p.RunLimited(time.Second, "sleep 60", nil, 1<<20)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, accountReadBackStderr(err), "a timeout with no stderr attaches nothing")
}

// And it reaches the message the operator's warning log renders, with the same
// framing a failed read-back gets.
func TestWriteBackSurfacesStderrFromATimedOutReadBack(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	// The marker is assembled by the command, so it exists only in what the
	// command WROTE. The timeout message quotes sshCmd; a marker spelled out in
	// sshCmd would be in the error whether or not the stderr was kept.
	p := &sandboxProvisioner{sshCmd: "sh -c 'printf AF-READBACK-%s-7323 TIMEOUT-MARKER >&2; sleep 60'"}
	w := &sandboxWorkspace{shell: p, SessionDir: "/s",
		spec:          ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
		syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))}}
	_, err := w.writeBackAccount(time.Second)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded, "the read-back timed out, and still says so")
	assert.Contains(t, err.Error(), "AF-READBACK-TIMEOUT-MARKER-7323")
	assert.Contains(t, err.Error(), "reading account", "the read-back framing is preserved")

	// A timed-out read-back never reaches the archive parser, so the registry is untouched.
	got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
	assert.Equal(t, sharedCred("v0"), string(got))
}

// Reaching the bound through the shell interface is the same refusal.
type overLimitShell struct{}

func (overLimitShell) Run(time.Duration, string, io.Reader, bool) ([]byte, error) {
	return nil, errors.New("unused")
}
func (overLimitShell) RunLimited(time.Duration, string, io.Reader, int64) ([]byte, error) {
	return nil, ErrOutputOverLimit
}

func TestWriteBackUsesTheBoundedStreamWhenTheShellOffersIt(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	w := &sandboxWorkspace{shell: overLimitShell{}, SessionDir: "/s", spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	_, err := w.writeBackAccount(time.Second)
	require.ErrorIs(t, err, ErrOutputOverLimit)
	_ = context.Background()
}

// --- #5928 (go/zipslip): the archive is untrusted, and no archive-controlled name
// ever reaches a path. Every hostile shape is refused WHOLE — including when a valid
// entry precedes it — and nothing is written, inside the registry or outside it.

func hostileArchive(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		require.NoError(t, tw.WriteHeader(h))
		if h.Size > 0 {
			_, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func TestReadAccountArchiveRefusesEveryHostileNameWhole(t *testing.T) {
	valid := &tar.Header{Name: ".credentials.json", Mode: 0o600, Size: 4, Typeflag: tar.TypeReg}
	for name, hostile := range map[string]*tar.Header{
		"dot-dot":          {Name: "../x", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"deep dot-dot":     {Name: "../../etc/x", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"dot-slash dotdot": {Name: "./../x", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"absolute":         {Name: "/etc/x", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"nested absolute":  {Name: "/home/u/.claude/.credentials.json", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"unlisted":         {Name: "settings.json", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		// #8296: the seed writes .claude.json into the REMOTE scope, but the
		// credential allowlist is the only thing that may ever ride back —
		// the seeded state file must never reach the registry.
		"seeded state file":      {Name: ".claude.json", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg},
		"symlink":                {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"symlink by listed name": {Name: ".credentials.json", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"hardlink":               {Name: "h", Typeflag: tar.TypeLink, Linkname: ".credentials.json"},
		"directory":              {Name: "d/", Typeflag: tar.TypeDir, Mode: 0o700},
	} {
		t.Run(name, func(t *testing.T) {
			for _, order := range [][]*tar.Header{{hostile}, {valid, hostile}, {hostile, valid}} {
				_, err := readAccountArchive(hostileArchive(t, order...), accountCredentialRel["claude"])
				require.Error(t, err, "the archive is rejected whole, whatever order the hostile entry is in")
			}
		})
	}
	// Control: the valid entry alone is accepted, keyed by the allowlisted name.
	got, err := readAccountArchive(hostileArchive(t, valid), accountCredentialRel["claude"])
	require.NoError(t, err)
	assert.Contains(t, got, ".credentials.json")
	for key := range got {
		assert.True(t, filepath.IsLocal(key))
	}
}

// #8341: the codex seed appends folder trust to config.toml in the REMOTE
// scope. Only auth.json may ride back to a codex account's registry, so an
// archive carrying the seeded config — beside the credential or alone — is
// refused whole.
func TestReadAccountArchiveRefusesTheSeededCodexConfig(t *testing.T) {
	valid := &tar.Header{Name: "auth.json", Mode: 0o600, Size: 4, Typeflag: tar.TypeReg}
	seeded := &tar.Header{Name: "config.toml", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg}
	for _, order := range [][]*tar.Header{{seeded}, {valid, seeded}, {seeded, valid}} {
		_, err := readAccountArchive(hostileArchive(t, order...), accountCredentialRel["codex"])
		require.Error(t, err, "the seeded config.toml must never reach the registry")
	}
	got, err := readAccountArchive(hostileArchive(t, valid), accountCredentialRel["codex"])
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Contains(t, got, "auth.json")
}

func TestHostileArchiveWritesNothingAnywhere(t *testing.T) {
	wholeCopySync(t)
	outside := t.TempDir()
	acct := writeAccount(t, "claude", sharedCred("v0"))
	w := &sandboxWorkspace{SessionDir: "/s", spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
		syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))}}
	for _, name := range []string{"../" + filepath.Base(outside) + "/pwned", outside + "/pwned"} {
		w.shell = fixedOutputShell{out: hostileArchive(t,
			&tar.Header{Name: ".credentials.json", Mode: 0o600, Size: 5, Typeflag: tar.TypeReg},
			&tar.Header{Name: name, Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})}
		_, err := w.writeBackAccount(time.Second)
		require.Error(t, err)
		got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
		assert.Equal(t, sharedCred("v0"), string(got), "not even the valid first entry is written")
		entries, _ := os.ReadDir(outside)
		assert.Empty(t, entries, "nothing is created outside the registry")
	}
}

// --- #5902: the registry is replaced ONLY from a fully validated archive.

// failingTar stands in for the host's tar: it writes a complete, valid archive and
// then exits non-zero, as GNU tar does for "File shrank … padding with zeros".
func failingTar(t *testing.T) {
	t.Helper()
	real, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on this machine")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\n" + real + " \"$@\"\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tar"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestWriteBackKeepsCredentialsWhenTarFails(t *testing.T) {
	wholeCopySync(t)
	s := newSharedAccount(t)
	s.refresh(s.a, "A1-refreshed")
	failingTar(t)
	_, err := s.a.writeBackAccount(time.Minute)
	require.Error(t, err, "tar's failure must fail the read — no limiter in the pipeline may mask it")
	assert.Equal(t, sharedCred("v0"), s.reg(), "the existing credential is kept")
}

func TestWriteBackRefusesCorruptedContentWhateverTheTransportSaid(t *testing.T) {
	wholeCopySync(t)
	for name, content := range map[string][]byte{
		"zero-padded (a file that shrank under tar)": append([]byte("{\"t\":1}"), make([]byte, 64)...),
		"empty (truncated to nothing)":               {},
		"NUL in the middle":                          []byte("ab\x00cd"),
	} {
		t.Run(name, func(t *testing.T) {
			acct := writeAccount(t, "claude", sharedCred("v0"))
			w := &sandboxWorkspace{SessionDir: "/s", spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
				syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))},
				shell:         fixedOutputShell{out: archiveOf(t, map[string][]byte{".credentials.json": content}, []string{".credentials.json"})}}
			_, err := w.writeBackAccount(time.Second)
			require.Error(t, err)
			got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
			assert.Equal(t, sharedCred("v0"), string(got), "a valid credential is never replaced by corrupted content")
		})
	}
}

func TestWriteBackRefusesDuplicateAndUnterminatedArchives(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	mk := func(out []byte) *sandboxWorkspace {
		return &sandboxWorkspace{SessionDir: "/s", spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target},
			syncedVersion: map[string]string{".credentials.json": accountVersion([]byte(sharedCred("v0")))}, shell: fixedOutputShell{out: out}}
	}
	one := map[string][]byte{".credentials.json": []byte(sharedCred("fresh"))}
	good := archiveOf(t, one, []string{".credentials.json"})

	_, err := mk(archiveOf(t, one, []string{".credentials.json", ".credentials.json"})).writeBackAccount(time.Second)
	require.ErrorContains(t, err, "twice")

	// Cut at a block boundary after a whole entry: no end-of-archive marker.
	_, err = mk(good[:1024]).writeBackAccount(time.Second)
	require.ErrorContains(t, err, "end-of-archive")

	got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
	assert.Equal(t, sharedCred("v0"), string(got))
	res, err := mk(good).writeBackAccount(time.Second)
	require.NoError(t, err, "control: the intact archive is accepted")
	assert.Equal(t, 1, res.Written)
	got, _ = os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
	assert.Equal(t, sharedCred("fresh"), string(got), "and its refresh commits")
}

// --- #5901: the bound is tar's own arithmetic, so a credential AT the cap fits.

func TestAccountArchiveLimitIsTarsRealArithmetic(t *testing.T) {
	// One max-size file under GNU tar's default 10,240-byte record: 512 header +
	// 1 MiB data + 1,024 trailer = 1,050,112, padded up to 1,054,720.
	assert.Equal(t, int64(1054720), tarArchiveSize([]int64{accountSyncMaxFileBytes}, tarRecord))
	assert.Equal(t, int64(1050112), tarArchiveSize([]int64{accountSyncMaxFileBytes}, tarBlock), "with -b 1 the padding is a block")
	assert.GreaterOrEqual(t, accountArchiveLimit("claude"), int64(1054720))

	// And the real thing: a credential of EXACTLY the cap, archived by this
	// machine's tar with its defaults, fits under the bound.
	real, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on this machine")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "auth.json"), bytes.Repeat([]byte("a"), accountSyncMaxFileBytes), 0o600))
	cmd := exec.Command(real, "-cf", "-", "-C", dir, "auth.json")
	out, err := cmd.Output()
	require.NoError(t, err)
	assert.LessOrEqual(t, int64(len(out)), accountArchiveLimit("codex"), "a max-size credential must not be refused for tar's own padding")
}

func TestWriteBackAcceptsACredentialExactlyAtTheCap(t *testing.T) {
	wholeCopySync(t)
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar on this machine")
	}
	acct := writeAccount(t, "claude", fakeClaudeCredSized("a", "acct-cap", accountSyncMaxFileBytes))
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute), "sync-in admits a credential of exactly the cap")
	refreshed := fakeClaudeCredSized("b", "acct-cap", accountSyncMaxFileBytes)
	require.NoError(t, os.WriteFile(filepath.Join(w.AccountDir(), ".credentials.json"), []byte(refreshed), 0o600))

	res, err := w.writeBackAccount(time.Minute)
	require.NoError(t, err, "write-back must not refuse what sync-in admitted")
	assert.Equal(t, 1, res.Written)
	got, _ := os.ReadFile(filepath.Join(acct.Dir, ".credentials.json"))
	assert.Equal(t, refreshed, string(got))
}

// --- #8287: the commit into the registry is content-gated on EVERY path ---
//
// The periodic reconcile gated the pulled bytes; teardown's write-back and the
// handoff's outgoing write-back committed the same bytes un-gated, so a remote
// user — or a prompt-injected agent — could write another account's credential
// or garbage into its own scope after the last reconcile tick and have it fan
// out to every sibling session on the account. commitPulledCredential runs
// validatePulledCredential inside the same CAS on every commit path now.

// A pulled file that is not a refresh of THIS account does not commit at
// teardown — exactly the refusal table the reconcile's gate is tested against.
// The refusal names the account and the reason, never the refused bytes, and
// teardown still removes the scope.
func TestTeardownWriteBackRefusesNonCredentialContent(t *testing.T) {
	wholeCopySync(t)
	for _, tc := range []struct {
		name   string
		poison string
	}{
		{"not JSON", "not a credential file"},
		{"JSON but wrong shape", `{"token":"garbage"}`},
		{"another account's credential", otherCred("v2")},
		{"dropped identity field", `{"claudeAiOauth":{"accessToken":"x","refreshToken":"r","expiresAt":4102444800000}}`},
		{"null token", `{"claudeAiOauth":{"accessToken":null,"refreshToken":"rt-v1","expiresAt":4102444800000,"accountUuid":"acct-shared","subscriptionType":"pro","scopes":["user:inference","user:profile"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acct := writeAccount(t, "claude", sharedCred("v0"))
			w := workspaceOn(t, acct, "box1")
			require.NoError(t, w.syncAccountIn(time.Minute))
			writeScopeCred(t, w, tc.poison)

			buf := captureWarningLog(t)
			require.NoError(t, w.teardownAccount(time.Minute),
				"a refused write-back never blocks teardown")

			assert.Equal(t, sharedCred("v0"), registryCred(t, w),
				"the registry keeps its copy — the poisoned file dies with the session")
			assert.NoDirExists(t, w.AccountDir(), "the scope is still removed")
			out := buf.String()
			assert.Contains(t, out, `"`+acct.Name+`"`, "the warning names the account")
			assert.Contains(t, out, "not a refresh", "and the reason")
			assert.NotContains(t, out, tc.poison, "never the refused bytes")
		})
	}
}

// The contrast arm: a real refresh — same account, rotating fields only —
// still commits at teardown, so the gate refuses poison without wedging sync.
func TestTeardownWriteBackCommitsALegitimateRefresh(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	writeScopeCred(t, w, sharedCred("fresh"))

	require.NoError(t, w.teardownAccount(time.Minute))
	assert.Equal(t, sharedCred("fresh"), registryCred(t, w),
		"a legitimate refresh still comes home")
	assert.NoDirExists(t, w.AccountDir())
}

// The commit fails closed on a registry read error (#8287): a path that exists
// but cannot be read — here a directory — is neither "account removed" nor
// "stale version". The gate cannot judge the pulled bytes against a copy it
// could not prove it read, so the write-back errors instead of committing
// blind: previously a transient read error could skip the gate while the CAS's
// own read still landed the commit.
func TestCommitPulledCredentialFailsClosedOnARegistryReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".credentials.json")
	require.NoError(t, os.Mkdir(path, 0o700)) // exists, unreadable as a file

	commit, err := commitPulledCredential(path, ".credentials.json",
		accountVersion([]byte(sharedCred("v0"))), []byte(sharedCred("fresh")))
	assert.False(t, commit.committed)
	assert.Nil(t, commit.refused, "a read error is not a gate verdict — it fails closed")
	require.Error(t, err)
	entries, derr := os.ReadDir(path)
	require.NoError(t, derr)
	assert.Empty(t, entries, "no credential materialized inside")
}

// And at the teardown boundary the same refusal holds: the write-back reports
// the failure (a warning alone would hide an unreadable registry), the pulled
// refresh commits nothing, and the scope is still removed.
func TestTeardownWriteBackFailsClosedWhenTheRegistryCopyIsUnreadable(t *testing.T) {
	wholeCopySync(t)
	acct := writeAccount(t, "claude", sharedCred("v0"))
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	writeScopeCred(t, w, sharedCred("fresh"))

	path := filepath.Join(acct.Dir, ".credentials.json")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o700))

	err := w.teardownAccount(time.Minute)
	require.Error(t, err, "an unreadable registry copy refuses the write-back — it cannot be proven what the pulled file refreshes")
	entries, derr := os.ReadDir(path)
	require.NoError(t, derr)
	assert.Empty(t, entries, "nothing was committed")
	assert.NoDirExists(t, w.AccountDir(), "teardown still removes the scope")
}

// gemini's THREE credential files each take their own gate on the teardown
// write-back (#8287): a real refresh of each commits, so no file's refresh is
// silently dropped — oauth_creds.json on the identity rule,
// google_accounts.json on an added field, and the FileKeychain file on its
// sealed-blob rule, which is all that can be proven about it.
func TestTeardownWriteBackCommitsEveryGeminiRefresh(t *testing.T) {
	refresh := map[string]string{
		".gemini/oauth_creds.json":        fakeGeminiOAuthCreds("g-rotated", "acct-gem"),
		".gemini/google_accounts.json":    `{"active":"acct-gem","old":["prev@example.com"]}`,
		".gemini/gemini-credentials.json": fakeGeminiCredFile(".gemini/gemini-credentials.json", "g-resealed", "acct-gem"),
	}
	for _, rel := range accountCredentialRel["gemini"] {
		t.Run(rel, func(t *testing.T) {
			acct := writeAccount(t, "gemini", fakeGeminiOAuthCreds("g0", "acct-gem"))
			// The other two files ride the same sync: seed them so the pull
			// carries all three and only the refreshed one is news.
			for _, other := range accountCredentialRel["gemini"] {
				p := filepath.Join(acct.Dir, filepath.FromSlash(other))
				if _, err := os.Stat(p); os.IsNotExist(err) {
					require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
					require.NoError(t, os.WriteFile(p, []byte(fakeGeminiCredFile(other, "g0", "acct-gem")), 0o600))
				}
			}
			w := workspaceOn(t, acct, "box1")
			require.NoError(t, w.syncAccountIn(time.Minute))

			require.NoError(t, os.WriteFile(filepath.Join(w.AccountDir(), filepath.FromSlash(rel)), []byte(refresh[rel]), 0o600))
			require.NoError(t, w.teardownAccount(time.Minute))

			got, err := os.ReadFile(filepath.Join(acct.Dir, filepath.FromSlash(rel)))
			require.NoError(t, err)
			assert.Equal(t, refresh[rel], string(got), "the refresh of %s committed", rel)
		})
	}
}

// The FileKeychain file's gate is a format proof — the only thing provable
// about a seal — so the table pairs well-formed seals (commit) with everything
// else (refuse): the JSON object the file does NOT contain, a two-field blob,
// a non-hex field, a truncated ciphertext.
func TestValidatePulledCredential_GeminiKeychainIsASealedBlob(t *testing.T) {
	good := fakeGeminiCredFile(geminiKeychainRel, "g0", "acct-gem")
	require.NoError(t, validatePulledCredential(geminiKeychainRel, []byte(good), []byte(good)),
		"a well-formed seal is the only refresh this file can carry")
	other := fakeGeminiCredFile(geminiKeychainRel, "g-OTHER", "acct-other")
	require.NoError(t, validatePulledCredential(geminiKeychainRel, []byte(other), []byte(good)),
		"and the gate cannot tell its seals apart — documented limit of an opaque blob")

	for _, pulled := range []string{
		`{"token":"cr-x","account":"a"}`, // the JSON the file does NOT hold
		"not a credential file",
		"deadbeef:cafebabe", // two fields, no ciphertext
		"zz:beefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeefbeef:aa",    // non-hex iv
		"beefbeefbeefbeefbeefbeefbeefbeefbeefbeef:beefbeefbeefbeefbeefbeefbeefbeefbeefbeef:",    // empty ciphertext
		"beefbeefbeefbeefbeefbeefbeefbeefbeefbeef:beefbeefbeefbeefbeefbeefbeefbeefbeefbeef:abc", // odd-length ciphertext
	} {
		require.Error(t, validatePulledCredential(geminiKeychainRel, []byte(pulled), []byte(good)),
			"pulled %q must be refused", pulled)
	}
}

// A symlink at a credential rel is honest host state: the read-back's [ -f ] follows
// it, so without the [ ! -L ] exclusion tar would archive it as a TypeSymlink member
// and readAccountArchive would refuse the whole archive — killing every write-back
// and reconcile pass (commit 2c9d53ca). The read-back must exclude the symlink so it
// reads back as a per-file absence, while a regular file at the same rel is still read.
func TestReadBackAccountFilesExcludesASymlinkedCredential(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar on this machine")
	}
	acct := writeAccount(t, "claude", secretV1)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	scopePath := filepath.Join(w.AccountDir(), ".credentials.json")
	original, err := os.ReadFile(scopePath)
	require.NoError(t, err)

	// A symlink to a regular file holding the content it synced in.
	target := filepath.Join(t.TempDir(), "real-credentials.json")
	require.NoError(t, os.WriteFile(target, original, 0o600))
	require.NoError(t, os.Remove(scopePath))
	require.NoError(t, os.Symlink(target, scopePath))

	// The symlinked rel reads back as absent — no symlink member reaches the
	// archive parser, so no whole-archive refusal.
	files, err := w.readBackAccountFiles(w.AccountDir(), time.Minute)
	require.NoError(t, err, "a symlinked credential path is excluded, not refused")
	assert.NotContains(t, files, ".credentials.json",
		"the symlinked rel must not appear in the read-back map")

	// Control: a regular file at the same rel is still read back, with its
	// content, so the exclusion is a per-file skip — not a blanket refusal.
	require.NoError(t, os.Remove(scopePath))
	require.NoError(t, os.WriteFile(scopePath, []byte(secretV2), 0o600))
	files, err = w.readBackAccountFiles(w.AccountDir(), time.Minute)
	require.NoError(t, err)
	assert.Equal(t, []byte(secretV2), files[".credentials.json"], "a regular file is read back as before")

	// And a scope that is entirely gone still reads back as nothing, not an error.
	require.NoError(t, os.RemoveAll(w.AccountDir()))
	files, err = w.readBackAccountFiles(w.AccountDir(), time.Minute)
	require.NoError(t, err)
	assert.Nil(t, files, "a missing scope reads back as an empty map, not an error")
}

// --- #8330: an in-session gemini re-auth to another Google account must not
// switch sibling sessions ---

// geminiFile reads one of gemini's credential files from dir (a registry or
// scope dir), the way scopeCred/registryCred do for claude's single file.
func geminiFile(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	require.NoError(t, err)
	return string(b)
}

// writeGeminiFile writes one of gemini's credential files into dir (a scope or
// registry dir), the same way writeScopeCred writes claude's.
func writeGeminiFile(t *testing.T, dir, rel, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(data), 0o600))
}

// seedGeminiFiles seeds the registry with every credential file gemini defines
// (writeAccount only writes the first), each structurally valid for accountID,
// the way a real login would land them all in the account dir.
func seedGeminiFiles(t *testing.T, dir, token, accountID string) {
	t.Helper()
	for _, rel := range accountCredentialRel["gemini"] {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if _, err := os.Stat(p); os.IsNotExist(err) {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
			require.NoError(t, os.WriteFile(p, []byte(fakeGeminiCredFile(rel, token, accountID)), 0o600))
		}
	}
}

// On the periodic reconcile path: re-authenticating gemini to a different
// Google account in one session rewrites oauth_creds.json (other account's
// tokens + id_token) and google_accounts.json (active switched). Before the
// id_token binding (#8330), the per-file verdict let the foreign token file
// commit while its paired google_accounts.json was refused, leaving the registry
// with the other account's tokens over the original account's identity, and
// fanning those tokens out to every sibling. The gate now refuses the token
// file on its own id_token claim, so neither file commits, the registry keeps
// the original account, and no sibling is switched.
func TestAccountReconcileRefusesAGeminiAccountSwitch(t *testing.T) {
	// A shared gemini account synced into two sibling sessions.
	acct := writeAccount(t, "gemini", fakeGeminiOAuthCreds("g0", "acct-gem"))
	seedGeminiFiles(t, acct.Dir, "g0", "acct-gem")
	a := workspaceOn(t, acct, "box1")
	b := workspaceOn(t, acct, "box1")
	require.NoError(t, a.syncAccountIn(time.Minute))
	require.NoError(t, b.syncAccountIn(time.Minute))

	// In session A, the user re-authenticates gemini to ANOTHER Google account:
	// gemini-cli rewrites both credential files with the other account's identity.
	writeGeminiFile(t, a.AccountDir(), ".gemini/oauth_creds.json", fakeGeminiOAuthCreds("g-other", "acct-OTHER"))
	writeGeminiFile(t, a.AccountDir(), ".gemini/google_accounts.json", `{"active":"acct-OTHER","old":["acct-gem"]}`)

	// A's reconcile: the foreign oauth_creds.json is refused (its id_token names
	// another account), the foreign google_accounts.json is refused (active
	// changed), and the registry keeps the original account on BOTH files — no
	// mixed state, no committed foreign token.
	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Written, "the foreign token file must not commit")
	assert.ElementsMatch(t, []string{".gemini/google_accounts.json", ".gemini/oauth_creds.json"}, res.Skipped)
	assert.Equal(t, fakeGeminiOAuthCreds("g0", "acct-gem"), geminiFile(t, acct.Dir, ".gemini/oauth_creds.json"),
		"the registry keeps the original account's tokens")
	assert.Equal(t, `{"active":"acct-gem"}`, geminiFile(t, acct.Dir, ".gemini/google_accounts.json"),
		"the registry keeps the original account identity — no mixed state")

	// A's scope converges back to the registry's original copies: the refused
	// foreign files do not survive the tick.
	assert.Equal(t, fakeGeminiOAuthCreds("g0", "acct-gem"), geminiFile(t, a.AccountDir(), ".gemini/oauth_creds.json"),
		"the foreign token is converged back out of A's scope")

	// The sibling is unchanged: its next reconcile pushes nothing new — the
	// foreign tokens never reached the registry, so they never reach a sibling.
	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Empty(t, res.Pushed, "no foreign token reached the sibling")
	assert.Equal(t, fakeGeminiOAuthCreds("g0", "acct-gem"), geminiFile(t, b.AccountDir(), ".gemini/oauth_creds.json"),
		"the sibling stays on the original account's tokens")
	assert.Equal(t, `{"active":"acct-gem"}`, geminiFile(t, b.AccountDir(), ".gemini/google_accounts.json"),
		"the sibling stays on the original account")
}

// On the teardown write-back path: the same re-auth flows through the same
// commit gate (#8287), so the foreign token file is refused there too — it
// dies with the session instead of committing, and the registry keeps the
// original account on both files. A refused write-back never blocks teardown.
func TestTeardownWriteBackRefusesAGeminiAccountSwitch(t *testing.T) {
	acct := writeAccount(t, "gemini", fakeGeminiOAuthCreds("g0", "acct-gem"))
	seedGeminiFiles(t, acct.Dir, "g0", "acct-gem")
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))

	// Re-auth to another Google account: both files rewritten in the scope.
	writeGeminiFile(t, w.AccountDir(), ".gemini/oauth_creds.json", fakeGeminiOAuthCreds("g-other", "acct-OTHER"))
	writeGeminiFile(t, w.AccountDir(), ".gemini/google_accounts.json", `{"active":"acct-OTHER","old":["acct-gem"]}`)

	buf := captureWarningLog(t)
	require.NoError(t, w.teardownAccount(time.Minute), "a refused write-back never blocks teardown")

	// The registry keeps the original account on both files — no mixed state.
	assert.Equal(t, fakeGeminiOAuthCreds("g0", "acct-gem"), geminiFile(t, acct.Dir, ".gemini/oauth_creds.json"),
		"the foreign token dies with the session; the registry keeps the original account's tokens")
	assert.Equal(t, `{"active":"acct-gem"}`, geminiFile(t, acct.Dir, ".gemini/google_accounts.json"),
		"the registry keeps the original account identity too")
	assert.NoDirExists(t, w.AccountDir(), "the scope is still removed")

	out := buf.String()
	assert.Contains(t, out, "not a refresh", "the refusal is logged")
	assert.Contains(t, out, "oauth_creds.json", "the token file's refusal is named")
	assert.NotContains(t, out, "g-other", "never the refused bytes")
}

// The contrast arm: a real refresh of the SAME gemini account — tokens rotate
// but the id_token keeps the account's sub/email — still commits and reaches a
// sibling, so the id_token binding refuses the accidental switch without wedging
// the legitimate refresh it was written for.
func TestAccountReconcileCommitsALegitGeminiRefreshToASibling(t *testing.T) {
	acct := writeAccount(t, "gemini", fakeGeminiOAuthCreds("g0", "acct-gem"))
	seedGeminiFiles(t, acct.Dir, "g0", "acct-gem")
	a := workspaceOn(t, acct, "box1")
	b := workspaceOn(t, acct, "box1")
	require.NoError(t, a.syncAccountIn(time.Minute))
	require.NoError(t, b.syncAccountIn(time.Minute))

	// A rotates its tokens; the id_token keeps the same account claim.
	writeGeminiFile(t, a.AccountDir(), ".gemini/oauth_creds.json", fakeGeminiOAuthCreds("g-rotated", "acct-gem"))

	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written, "the refresh of the same account commits")
	assert.Equal(t, fakeGeminiOAuthCreds("g-rotated", "acct-gem"), geminiFile(t, acct.Dir, ".gemini/oauth_creds.json"))

	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{".gemini/oauth_creds.json"}, res.Pushed, "the refresh reaches the sibling")
	assert.Equal(t, fakeGeminiOAuthCreds("g-rotated", "acct-gem"), geminiFile(t, b.AccountDir(), ".gemini/oauth_creds.json"))
}
