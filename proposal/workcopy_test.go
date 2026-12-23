package proposal

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTestFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Uncheckpointed is the one rule the in-sandbox af proposal verbs and the
// archive check share (#8654): an edited doc, a doc af has no pristine copy
// of, and any file that is not a tracked doc count; an unedited doc and a doc
// the agent deleted do not.
func TestWorkingCopyUncheckpointed(t *testing.T) {
	session := t.TempDir()
	wc, err := OpenWorkingCopy(session)
	if err != nil {
		t.Fatal(err)
	}
	if files, err := wc.Uncheckpointed(); err != nil || len(files) != 0 {
		t.Fatalf("a sandbox with no working copy: got %v, %v", files, err)
	}

	dir := filepath.Join(session, WorkingCopyDir)
	writeTestFile(t, filepath.Join(dir, ".af", "state.json"), `{"slug":"p","bases":{"same.md":"c1","edited.md":"c1","nopristine.md":"c1","deleted.md":"c1"}}`)
	for _, f := range []string{"same.md", "edited.md", "deleted.md"} {
		writeTestFile(t, filepath.Join(dir, ".af", "pristine", f), "base\n")
	}
	writeTestFile(t, filepath.Join(dir, "p", "same.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "p", "edited.md"), "mine\n")
	writeTestFile(t, filepath.Join(dir, "p", "nopristine.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "p", "notes.md"), "new\n")
	writeTestFile(t, filepath.Join(dir, "p", "sub", "x.txt"), "new\n")

	wc, err = OpenWorkingCopy(session)
	if err != nil {
		t.Fatal(err)
	}
	files, err := wc.Uncheckpointed()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"edited.md", "nopristine.md", "notes.md", "sub/x.txt"}
	if len(files) != len(want) {
		t.Fatalf("got %v, want %v", files, want)
	}
	for i := range want {
		if files[i] != want[i] {
			t.Fatalf("got %v, want %v", files, want)
		}
	}
}

// A state.json af cannot read leaves no rule to apply, so the sandbox, which
// did answer, lists every file of the working copy outside .af (#8654 review).
func TestUncheckpointedInDamagedState(t *testing.T) {
	session := t.TempDir()
	if path, files, err := UncheckpointedIn(session); err != nil || len(files) != 0 || path != filepath.Join(session, WorkingCopyDir) {
		t.Fatalf("no working copy: got %q %v %v", path, files, err)
	}
	dir := filepath.Join(session, WorkingCopyDir)
	writeTestFile(t, filepath.Join(dir, ".af", "state.json"), `{not json`)
	writeTestFile(t, filepath.Join(dir, ".af", "pristine", "a.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "p", "a.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "old", "b.md"), "x\n")
	path, files, err := UncheckpointedIn(session)
	if err != nil || path != dir {
		t.Fatalf("got %q, %v", path, err)
	}
	if len(files) != 2 || files[0] != "old/b.md" || files[1] != "p/a.md" {
		t.Fatalf("got %v, want every file outside .af", files)
	}
}

// The archive deletes all of proposal/, so it counts every file there that is
// not a checkpointed doc, not only the attached proposal's folder (#8729
// review): the reviewer's scratch case.
func TestUncheckpointedInWholeDirectory(t *testing.T) {
	session := t.TempDir()
	dir := filepath.Join(session, WorkingCopyDir)
	writeTestFile(t, filepath.Join(dir, ".af", "state.json"), `{"slug":"p","bases":{"a.md":"c1"}}`)
	writeTestFile(t, filepath.Join(dir, ".af", "pristine", "a.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "p", "a.md"), "base\n")
	writeTestFile(t, filepath.Join(dir, "notes.md"), "agent text\n")
	writeTestFile(t, filepath.Join(dir, "old", "goals.md"), "agent text\n")
	path, files, err := UncheckpointedIn(session)
	if err != nil || path != dir {
		t.Fatalf("got %q, %v", path, err)
	}
	if len(files) != 2 || files[0] != "notes.md" || files[1] != "old/goals.md" {
		t.Fatalf("got %v, want the files outside the proposal's folder and not its unedited doc", files)
	}
	// attach and detach look at the attached proposal's folder only.
	wc, err := OpenWorkingCopy(session)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := wc.Uncheckpointed(); err != nil || len(got) != 0 {
		t.Fatalf("Uncheckpointed = %v, %v; want none in p/", got, err)
	}
}
