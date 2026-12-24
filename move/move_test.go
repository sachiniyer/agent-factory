package move

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func repoWithWork(t *testing.T) string {
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "feat")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644))
	run(t, dir, "add", "-A")
	run(t, dir, "commit", "-q", "-m", "base")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("two\n"), 0o644))         // modified
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("untracked\n"), 0o644)) // untracked
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("x\n"), 0o644))
	return dir
}

func TestSnapshotCapturesDirtyTreeWithoutTouchingTheSource(t *testing.T) {
	dir := repoWithWork(t)
	statusBefore := run(t, dir, "status", "--porcelain")
	refsBefore := run(t, dir, "for-each-ref")

	snap, err := TakeSnapshot(context.Background(), dir, "feat", "sess-1", t.TempDir())
	require.NoError(t, err)
	defer snap.Cleanup()
	require.True(t, snap.Dirty)
	require.NotEqual(t, snap.Head, snap.Commit)

	require.Equal(t, statusBefore, run(t, dir, "status", "--porcelain"))
	require.Equal(t, refsBefore, run(t, dir, "for-each-ref"), "no ref may leak into the source repo")
	require.Equal(t, "refs/af-move/sess-1/snapshot", snap.Ref)

	// Seed a fresh repo from the bundle and overlay: dirty work arrives
	// uncommitted, ignored files do not travel.
	dst := t.TempDir()
	run(t, dst, "init", "-q", "-b", "main")
	run(t, dst, "fetch", "-q", snap.BundlePath, "refs/heads/feat:refs/heads/feat", snap.Ref+":"+snap.Ref)
	run(t, dst, "checkout", "-q", "feat")
	require.Equal(t, snap.Head, run(t, dst, "rev-parse", "HEAD"))
	cmd := exec.Command("sh", "-c", snap.OverlayCommand())
	cmd.Dir = dst
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, snap.Head, run(t, dst, "rev-parse", "HEAD"))
	b, _ := os.ReadFile(filepath.Join(dst, "a.txt"))
	require.Equal(t, "two\n", string(b))
	b, _ = os.ReadFile(filepath.Join(dst, "new.txt"))
	require.Equal(t, "untracked\n", string(b))
	require.NoFileExists(t, filepath.Join(dst, "ignored.txt"))
	require.Contains(t, run(t, dst, "status", "--porcelain"), "?? new.txt")
	require.Contains(t, run(t, dst, "status", "--porcelain"), "M a.txt")
}

func TestSnapshotCleanTree(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "feat")
	run(t, dir, "commit", "-q", "--allow-empty", "-m", "c")
	snap, err := TakeSnapshot(context.Background(), dir, "feat", "sess-1", t.TempDir())
	require.NoError(t, err)
	defer snap.Cleanup()
	require.False(t, snap.Dirty)
	require.Equal(t, snap.Head, snap.Commit)
	require.Equal(t, "true", snap.OverlayCommand())
}

func TestSnapshotRefIsPerSessionAndNeverClobbers(t *testing.T) {
	dir := repoWithWork(t)
	run(t, dir, "update-ref", SnapshotRef("busy"), "HEAD")
	_, err := TakeSnapshot(context.Background(), dir, "feat", "busy", t.TempDir())
	require.ErrorContains(t, err, "already exists")
	require.Equal(t, run(t, dir, "rev-parse", "HEAD"), run(t, dir, "rev-parse", SnapshotRef("busy")), "foreign ref untouched")
	other, err := TakeSnapshot(context.Background(), dir, "feat", "other", t.TempDir())
	require.NoError(t, err)
	other.Cleanup()
	require.NotContains(t, run(t, dir, "for-each-ref", "refs/af-move/other"), "snapshot", "own ref deleted after the snapshot")
	_, err = TakeSnapshot(context.Background(), dir, "feat", "bad/key", t.TempDir())
	require.Error(t, err)
}

func TestRunScriptContract(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "got")
	spec := ScriptSpec{Title: "t", Branch: "b", Host: "h", SourceWorktree: dir, DestWorkspace: "/w"}
	dump := `cat > ` + out + `.json; printf '%s|%s|%s' "$AF_SSH" "$AF_SSH_DEST" "$AF_SSH_FULL" > ` + out + `.env`

	// Split shape: AF_SSH excludes the destination.
	require.NoError(t, RunScript(context.Background(), dump, spec, Host{SSH: "ssh -p 2", SSHDest: "u@box"}))
	e, _ := os.ReadFile(out + ".env")
	require.Equal(t, "ssh -p 2|u@box|ssh -p 2 u@box", string(e))
	j, _ := os.ReadFile(out + ".json")
	require.Contains(t, string(j), `"dest_workspace":"/w"`)
	require.Contains(t, string(j), `"ssh":"ssh -p 2"`)
	require.Contains(t, string(j), `"ssh_dest":"u@box"`)
	require.Contains(t, string(j), `"ssh_full":"ssh -p 2 u@box"`)

	// Free-form shape: only the full command exists.
	require.NoError(t, RunScript(context.Background(), dump, spec, Host{SSHFullCmd: "ssh -J jump box"}))
	e, _ = os.ReadFile(out + ".env")
	require.Equal(t, "||ssh -J jump box", string(e))

	err := RunScript(context.Background(), `echo boom >&2; echo again; exit 3`, spec, Host{})
	require.EqualError(t, err, "move script failed (the session was not moved): exit status 3; last output:\n  boom\n  again",
		"the output is labelled, every line indented, so a bug report redacts it")
	err = RunScript(context.Background(), `exit 4`, spec, Host{})
	require.EqualError(t, err, "move script failed (the session was not moved): exit status 4; it printed nothing")
	require.NoError(t, RunScript(context.Background(), "  ", spec, Host{}))
}

type fakeSteps struct {
	calls   []string
	failAt  string
	reaped  int
	reapErr error
	// destTree, when set, is what the destination reports it holds.
	destTree string
	// verify, when set, computes the destination's tree from the snapshot.
	verify func(*Snapshot) (string, error)
	// onStart and onAccount run when the destination agent starts and when the
	// account syncs (to dirty the source at either point).
	onStart, onAccount func()
	// failRecord fails the n-th Record of a phase (1-based), keyed by phase.
	failRecord map[Phase]int
	recorded   map[Phase]int
	// reapHang makes the reap block until its context ends (or forever when
	// ignoreCtx is set).
	reapHang, ignoreCtx bool
	unblock             chan struct{}
}

func (f *fakeSteps) step(name string) error {
	f.calls = append(f.calls, name)
	if f.failAt == name {
		return errors.New(name + " failed")
	}
	return nil
}
func (f *fakeSteps) Record(_ context.Context, _ Session, p Phase) error {
	name := "record:" + string(p)
	if p == PhaseNone {
		name = "record:none"
	}
	if f.recorded == nil {
		f.recorded = map[Phase]int{}
	}
	f.recorded[p]++
	if n, ok := f.failRecord[p]; ok && n == f.recorded[p] {
		f.calls = append(f.calls, name)
		return errors.New(name + " failed")
	}
	return f.step(name)
}
func (f *fakeSteps) StopSource(context.Context, Session) error { return f.step("stop") }
func (f *fakeSteps) Snapshot(ctx context.Context, s Session, dir string) (*Snapshot, error) {
	return LocalSnapshot(ctx, s, dir)
}
func (f *fakeSteps) SourceUnchanged(ctx context.Context, s Session, snap *Snapshot) error {
	return SourceUnchanged(ctx, s.Worktree, snap)
}
func (f *fakeSteps) SourceRestorable(context.Context, Session) error {
	return f.step("restorable")
}
func (f *fakeSteps) ResumeSource(context.Context, Session) error { return f.step("resume") }
func (f *fakeSteps) Provision(context.Context, Session, Host, *Snapshot) (string, func(context.Context) error, error) {
	return "/ws", func(ctx context.Context) error {
		// A hanging reap touches nothing: Run returns while it is still running.
		if f.reapHang {
			if f.ignoreCtx {
				<-f.unblock
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}
		f.calls = append(f.calls, "reap")
		f.reaped++
		return f.reapErr
	}, f.step("provision")
}
func (f *fakeSteps) VerifyDestination(_ context.Context, _ Session, _ Host, snap *Snapshot) (string, error) {
	if err := f.step("verify"); err != nil {
		return "", err
	}
	if f.verify != nil {
		return f.verify(snap)
	}
	if f.destTree != "" {
		return f.destTree, nil
	}
	return snap.Tree, nil
}
func (f *fakeSteps) SyncAccount(context.Context, Session, Host) error {
	if f.onAccount != nil {
		f.onAccount()
	}
	return f.step("account")
}
func (f *fakeSteps) StartAgent(context.Context, Session, Host) error {
	if f.onStart != nil {
		f.onStart()
	}
	return f.step("start")
}
func (f *fakeSteps) ReleaseSource(context.Context, Session) error { return f.step("release") }

// indexOf fails the test when name was never called.
func indexOf(t *testing.T, calls []string, name string) int {
	t.Helper()
	for i, c := range calls {
		if c == name {
			return i
		}
	}
	t.Fatalf("%s never called: %v", name, calls)
	return -1
}

// #8656: the source is stopped before the snapshot and before any destination
// exists, the phase is recorded before the effect it guards, and the commit is
// recorded only after the destination agent is confirmed.
func TestRunOrder(t *testing.T) {
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	h := Host{Name: "h", SSH: "ssh", SSHDest: "h", MoveCmd: "true"}

	f := &fakeSteps{}
	out, err := Run(context.Background(), f, s, h, Options{TempDir: t.TempDir()})
	require.NoError(t, err)
	require.Equal(t, Moved, out)
	require.Equal(t, []string{
		"record:stopping", "stop",
		"record:provisioning", "provision", "verify", "account",
		"record:starting", "start",
		"record:committed", "release", "record:none",
	}, f.calls)
	require.Zero(t, f.reaped)
}

// #8656: every failure before the commit reaps a destination that may exist and
// relaunches the source only after the reap is confirmed; nothing after the
// commit rolls back.
func TestRunAbort(t *testing.T) {
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	h := Host{Name: "h", SSH: "ssh", SSHDest: "h"}
	opt := Options{TempDir: t.TempDir()}

	for _, tc := range []struct {
		failAt string
		reaps  bool
	}{
		{"stop", false},
		{"record:provisioning", false},
		{"provision", true},
		{"verify", true},
		{"account", true},
		{"record:starting", true},
		{"start", true},
		{"record:committed", true},
	} {
		f := &fakeSteps{failAt: tc.failAt}
		out, err := Run(context.Background(), f, s, h, opt)
		require.ErrorContains(t, err, tc.failAt+" failed")
		require.Equal(t, Resumed, out, tc.failAt)
		require.NotContains(t, f.calls, "release", tc.failAt)
		require.Equal(t, "resume", f.calls[len(f.calls)-1], tc.failAt)
		if tc.reaps {
			require.Equal(t, 1, f.reaped, tc.failAt)
			require.Less(t, indexOf(t, f.calls, "restorable"), indexOf(t, f.calls, "reap"), tc.failAt)
			require.Less(t, indexOf(t, f.calls, "reap"), indexOf(t, f.calls, "resume"), tc.failAt)
		} else {
			require.Zero(t, f.reaped, tc.failAt)
		}
	}

	// Recording the move at all failed: nothing was stopped, so nothing resumes.
	f := &fakeSteps{failAt: "record:stopping"}
	out, err := Run(context.Background(), f, s, h, opt)
	require.Error(t, err)
	require.Equal(t, Resumed, out)
	require.Equal(t, []string{"record:stopping"}, f.calls)

	// A failing script aborts before the agent starts.
	f = &fakeSteps{}
	out, err = Run(context.Background(), f, s, Host{Name: "h", MoveCmd: "exit 1"}, opt)
	require.Error(t, err)
	require.Equal(t, Resumed, out)
	require.NotContains(t, f.calls, "start")
	require.Equal(t, 1, f.reaped)

	// A reap that fails never relaunches the source: no two live agents.
	f = &fakeSteps{failAt: "start", reapErr: errors.New("delete_cmd exit 1")}
	out, err = Run(context.Background(), f, s, h, opt)
	require.Equal(t, Held, out)
	require.ErrorContains(t, err, "could not be confirmed gone")
	require.NotContains(t, f.calls, "resume")

	// A relaunch that fails is reported as held, not resumed.
	f2 := &failTwice{fakeSteps: &fakeSteps{failAt: "verify"}}
	out, err = Run(context.Background(), f2, s, h, opt)
	require.Equal(t, Held, out)
	require.ErrorContains(t, err, "relaunching the session where it was failed")

	// A source that cannot be restored is held before anything is reaped.
	f = &fakeSteps{failAt: "restorable"}
	f3 := &failTwiceAt{fakeSteps: f, first: "start"}
	out, err = Run(context.Background(), f3, s, h, opt)
	require.Equal(t, Held, out)
	require.ErrorContains(t, err, "cannot be restored where it was")
	require.NotContains(t, f.calls, "reap")
	require.NotContains(t, f.calls, "resume")

	// After the commit, a release failure is reported and never rolled back.
	f = &fakeSteps{failAt: "release"}
	out, err = Run(context.Background(), f, s, h, opt)
	require.Equal(t, Moved, out)
	require.ErrorContains(t, err, "moved to h")
	require.Zero(t, f.reaped)
	require.NotContains(t, f.calls, "resume")
	require.NotContains(t, f.calls, "record:none", "the record keeps the release owed")
}

// failTwiceAt fails the step named first and the one named by failAt.
type failTwiceAt struct {
	*fakeSteps
	first string
}

func (f *failTwiceAt) StartAgent(ctx context.Context, s Session, h Host) error {
	if f.first == "start" {
		f.calls = append(f.calls, "start")
		return errors.New("start failed")
	}
	return f.fakeSteps.StartAgent(ctx, s, h)
}

// failTwice fails both the step named by failAt and the source relaunch.
type failTwice struct{ *fakeSteps }

func (f *failTwice) ResumeSource(context.Context, Session) error {
	f.calls = append(f.calls, "resume")
	return errors.New("resume failed")
}

// #8656: a write to the source worktree after the snapshot (by something other
// than the stopped agent) rolls the move back instead of being left behind.
func TestRunRechecksTheSourceBeforeTheCommit(t *testing.T) {
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	f := &fakeSteps{onStart: func() {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "late.txt"), []byte("late\n"), 0o644))
	}}
	out, err := Run(context.Background(), f, s, Host{Name: "h"}, Options{TempDir: t.TempDir()})
	require.Equal(t, Resumed, out)
	require.ErrorContains(t, err, "changed after the snapshot")
	require.NotContains(t, f.calls, "record:committed")
	require.Equal(t, 1, f.reaped)

	// An ignored file written meanwhile is not work the snapshot carries, and
	// does not block the move.
	dir = repoWithWork(t)
	s.Worktree = dir
	f = &fakeSteps{onStart: func() {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("changed\n"), 0o644))
	}}
	out, err = Run(context.Background(), f, s, Host{Name: "h"}, Options{TempDir: t.TempDir()})
	require.NoError(t, err)
	require.Equal(t, Moved, out)
}

// #8656 (Codex on 0ff0b16a): the one source check also sees what the tree hash
// cannot — a commit of the snapshotted files (same tree, new tip), a different
// branch checked out, and an edit inside a submodule.
func TestRunRechecksBranchTipAndSubmodules(t *testing.T) {
	withSub := func(t *testing.T) string {
		sub := t.TempDir()
		run(t, sub, "init", "-q", "-b", "main")
		run(t, sub, "commit", "-q", "--allow-empty", "-m", "s")
		dir := t.TempDir()
		run(t, dir, "init", "-q", "-b", "feat")
		run(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sm")
		run(t, dir, "commit", "-q", "-m", "add sub")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("dirty\n"), 0o644))
		return dir
	}
	for name, tc := range map[string]struct {
		repo   func(*testing.T) string
		change func(t *testing.T, dir string)
		want   string
	}{
		"committed": {repoWithWork, func(t *testing.T, dir string) {
			run(t, dir, "add", "-A")
			run(t, dir, "commit", "-q", "-m", "user commit")
		}, "feat moved"},
		"other branch": {repoWithWork, func(t *testing.T, dir string) {
			run(t, dir, "checkout", "-q", "-b", "other")
		}, "no longer checked out"},
		"submodule edit": {withSub, func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sm", "x"), []byte("x"), 0o644))
		}, "submodule"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := tc.repo(t)
			s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
			f := &fakeSteps{onStart: func() { tc.change(t, dir) }}
			out, err := Run(context.Background(), f, s, Host{Name: "h"}, Options{TempDir: t.TempDir()})
			require.Equal(t, Resumed, out)
			require.ErrorContains(t, err, "changed after the snapshot")
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, f.calls, "record:committed")
			require.Equal(t, 1, f.reaped)
		})
	}
}

// #8656 review: a commit write that failed may still have reached disk, so the
// phase is written back to starting before anything is reaped; when that write
// fails too, nothing is reaped or relaunched and the destination keeps the work.
func TestRunTakesBackAFailedCommitBeforeReaping(t *testing.T) {
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	opt := Options{TempDir: t.TempDir()}

	f := &fakeSteps{failRecord: map[Phase]int{PhaseCommitted: 1}}
	out, err := Run(context.Background(), f, s, Host{Name: "h"}, opt)
	require.Equal(t, Resumed, out)
	require.ErrorContains(t, err, "record:committed failed")
	tail := f.calls[indexOf(t, f.calls, "record:committed"):]
	require.Equal(t, []string{"record:committed", "record:starting", "restorable", "reap", "resume"}, tail)

	f = &fakeSteps{failRecord: map[Phase]int{PhaseCommitted: 1, PhaseStarting: 2}}
	out, err = Run(context.Background(), f, s, Host{Name: "h"}, opt)
	require.Equal(t, Held, out)
	require.ErrorContains(t, err, "could not be confirmed or taken back")
	require.NotContains(t, f.calls, "reap")
	require.NotContains(t, f.calls, "resume")
	require.NotContains(t, f.calls, "release")
}

// #8656 review: the rollback is bounded. A reap that does not finish in time is
// not confirmed, so the source is not relaunched — whether or not the reap
// honours its context.
func TestRunBoundsTheReap(t *testing.T) {
	defer func(d time.Duration) { abortTimeout = d }(abortTimeout)
	abortTimeout = 200 * time.Millisecond
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	for _, ignoreCtx := range []bool{false, true} {
		f := &fakeSteps{failAt: "start", reapHang: true, ignoreCtx: ignoreCtx, unblock: make(chan struct{})}
		t.Cleanup(func() { close(f.unblock) })
		done := make(chan struct{})
		var out Outcome
		var err error
		go func() {
			out, err = Run(context.Background(), f, s, Host{Name: "h"}, Options{TempDir: t.TempDir()})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("rollback not bounded (ignoreCtx=%v)", ignoreCtx)
		}
		require.Equal(t, Held, out, ignoreCtx)
		require.ErrorContains(t, err, "did not finish in time")
		require.NotContains(t, f.calls, "resume")
	}
}

// #8656 review: a write to the source before the destination agent starts fails
// the move before that agent exists, so no work of its own can be reaped.
func TestRunRechecksTheSourceBeforeTheStart(t *testing.T) {
	dir := repoWithWork(t)
	s := Session{ID: "sess-1", Title: "t", Branch: "feat", Worktree: dir}
	f := &fakeSteps{onAccount: func() {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edited meanwhile\n"), 0o644))
	}}
	out, err := Run(context.Background(), f, s, Host{Name: "h"}, Options{TempDir: t.TempDir()})
	require.Equal(t, Resumed, out)
	require.ErrorContains(t, err, "changed after the snapshot")
	require.NotContains(t, f.calls, "record:starting")
	require.NotContains(t, f.calls, "start")
	require.Equal(t, 1, f.reaped)
}

// #8656: every recorded phase maps to the one restart action that cannot leave
// two live agents; a phase from a newer af is left alone.
func TestRecover(t *testing.T) {
	for p, want := range map[Phase]Action{
		PhaseNone:         ActionNone,
		PhaseStopping:     ActionResumeSource,
		PhaseProvisioning: ActionReapThenResume,
		PhaseStarting:     ActionReapThenResume,
		PhaseCommitted:    ActionRelease,
		"verifying":       ActionHold,
	} {
		require.Equal(t, want, Recover(p), p)
	}
}

func TestScriptKillsDescendantsAndBoundsOutput(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "late")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := RunScript(ctx, `(sleep 1; touch `+marker+`) & wait`, ScriptSpec{SourceWorktree: dir}, Host{})
	require.Error(t, err)
	time.Sleep(1500 * time.Millisecond)
	require.NoFileExists(t, marker, "descendant outlived the aborted script")

	err = RunScript(context.Background(), `yes x | head -c 5000000; exit 1`, ScriptSpec{SourceWorktree: dir}, Host{})
	require.Error(t, err)
	require.Less(t, len(err.Error()), 3000)

	// One line longer than the bound keeps its end, still labelled.
	err = RunScript(context.Background(), `head -c 5000 /dev/zero | tr '\0' x; echo y; exit 1`, ScriptSpec{SourceWorktree: dir}, Host{})
	require.Error(t, err)
	require.Less(t, len(err.Error()), 3000)
	require.Contains(t, err.Error(), "; last output:\n  xxx")
	require.True(t, strings.HasSuffix(err.Error(), "xy"), err.Error()[len(err.Error())-20:])
}

func TestSnapshotRefusesDirtySubmodule(t *testing.T) {
	sub := t.TempDir()
	run(t, sub, "init", "-q", "-b", "main")
	run(t, sub, "commit", "-q", "--allow-empty", "-m", "s")
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "feat")
	run(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sm")
	run(t, dir, "commit", "-q", "-m", "add sub")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sm", "x"), []byte("x"), 0o644))
	_, err := TakeSnapshot(context.Background(), dir, "feat", "s", t.TempDir())
	require.ErrorContains(t, err, "submodule")
}

// recoverV1_0_388 is v1.0.388's Recover, copied as it shipped: the build a
// downgrade lands on. It must not be updated with this package.
func recoverV1_0_388(p string) Action {
	switch p {
	case "":
		return ActionNone
	case "stopping":
		return ActionResumeSource
	case "provisioning", "starting":
		return ActionReapThenResume
	case "committed":
		return ActionRelease
	default:
		return ActionHold
	}
}

// #8656 (independent review of 23dda529, P2): a move back to local records its
// steps under names v1.0.388 does not know, so a downgrade holds the record —
// that build would otherwise leave the local agent running and drop the
// sandbox's cleanup identity — while this build recovers each step as its own.
func TestMoveBackPhasesHoldOnAnOlderAF(t *testing.T) {
	for _, p := range []Phase{PhaseStopping, PhaseProvisioning, PhaseStarting, PhaseCommitted} {
		back := p.Back()
		require.Equal(t, ActionHold, recoverV1_0_388(string(back)), "v1.0.388 must hold %q", back)
		require.Equal(t, Recover(p), Recover(back), "this build recovers %q as %q", back, p)
		require.Equal(t, p, back.Base())
		require.Equal(t, back, back.Back())
	}
	require.Equal(t, ActionHold, Recover("back-unknown"))
}
