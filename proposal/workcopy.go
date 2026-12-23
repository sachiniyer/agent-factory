package proposal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// A sandbox session's proposal working copy (#8654):
// <session dir>/proposal/<slug>/<doc>.md for the agent, and
// <session dir>/proposal/.af/ for af's bookkeeping, a pristine copy of each doc
// as last synced and state.json with the commit it was read at. The in-sandbox
// af proposal verbs keep it (api/proposals_workcopy.go); the in-sandbox
// agent-server reads it so archive can refuse to drop what was never
// checkpointed. Both decide that with Uncheckpointed, here.

// WorkingCopyDir is the working copy's directory in the session directory.
const WorkingCopyDir = "proposal"

// WorkingCopyState is state.json: the attached slug, each doc's base commit,
// and the docs others changed that are not pulled yet.
type WorkingCopyState struct {
	Slug  string            `json:"slug"`
	Bases map[string]string `json:"bases"`
	Stale map[string]bool   `json:"stale,omitempty"`
}

// WorkingCopy is the working copy under Dir, <session dir>/proposal.
type WorkingCopy struct {
	Dir string
	WorkingCopyState
}

// OpenWorkingCopy reads the working copy in sessionDir. One that was never
// attached has an empty Slug.
func OpenWorkingCopy(sessionDir string) (*WorkingCopy, error) {
	wc := &WorkingCopy{Dir: filepath.Join(sessionDir, WorkingCopyDir)}
	raw, err := os.ReadFile(wc.Meta("state.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &wc.WorkingCopyState); err != nil || ValidateSlug(wc.Slug) != nil {
			return nil, fmt.Errorf("%s is not a working copy af wrote: delete %s and run af proposal attach <slug>", wc.Meta("state.json"), wc.Meta(""))
		}
	}
	if wc.Bases == nil {
		wc.Bases = map[string]string{}
	}
	if wc.Stale == nil {
		wc.Stale = map[string]bool{}
	}
	return wc, nil
}

func (wc *WorkingCopy) Meta(name string) string { return filepath.Join(wc.Dir, ".af", name) }
func (wc *WorkingCopy) Path() string            { return filepath.Join(wc.Dir, wc.Slug) }
func (wc *WorkingCopy) File(f string) string    { return filepath.Join(wc.Path(), f) }
func (wc *WorkingCopy) Pristine(f string) string {
	return filepath.Join(wc.Meta("pristine"), f)
}

// Local reads the agent's file: ok is false when there is none.
func (wc *WorkingCopy) Local(f string) (text string, ok bool) {
	raw, err := os.ReadFile(wc.File(f))
	return string(raw), err == nil
}

// Edited reports whether the agent's file differs from the text af last wrote
// there. A file af has no pristine copy of counts as edited, so it is never
// replaced.
func (wc *WorkingCopy) Edited(f string) bool {
	w, ok := wc.Local(f)
	if !ok {
		return false
	}
	p, err := os.ReadFile(wc.Pristine(f))
	return err != nil || w != string(p)
}

// EditedDocs lists the docs the agent changed since they were last synced.
func (wc *WorkingCopy) EditedDocs() []string {
	var docs []string
	for f := range wc.Bases {
		if wc.Edited(f) {
			docs = append(docs, f)
		}
	}
	sort.Strings(docs)
	return docs
}

// Untracked lists the regular files under the working copy that are not docs
// af syncs: files the agent created, and docs others removed. A checkpoint
// never sends them, so they exist nowhere else.
func (wc *WorkingCopy) Untracked() ([]string, error) {
	var files []string
	if wc.Slug == "" {
		return nil, nil
	}
	err := filepath.WalkDir(wc.Path(), func(p string, e os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && p == wc.Path() {
			return filepath.SkipDir
		}
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(wc.Path(), p)
		if _, tracked := wc.Bases[rel]; err == nil && !tracked {
			files = append(files, filepath.ToSlash(rel))
		}
		return err
	})
	return files, err
}

// Uncheckpointed lists every file whose text a removal would lose: edited
// docs and untracked files. It is the one rule for "not checkpointed".
func (wc *WorkingCopy) Uncheckpointed() ([]string, error) {
	files, err := wc.Untracked()
	files = append(files, wc.EditedDocs()...)
	sort.Strings(files)
	return files, err
}

// UncheckpointedIn answers for the working copy in sessionDir: its directory
// and the files a removal would lose, relative to it. When af cannot read the
// working copy, no file can be shown to be checkpointed, so every regular file
// under it outside .af counts.
func UncheckpointedIn(sessionDir string) (path string, files []string, err error) {
	if wc, oerr := OpenWorkingCopy(sessionDir); oerr == nil {
		files, err = wc.Uncheckpointed()
		return wc.Path(), files, err
	}
	dir := filepath.Join(sessionDir, WorkingCopyDir)
	err = filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		switch {
		case errors.Is(err, os.ErrNotExist) && p == dir:
			return filepath.SkipDir
		case err != nil:
			return err
		case e.IsDir() && p == filepath.Join(dir, ".af"):
			return filepath.SkipDir
		case e.Type().IsRegular():
			rel, err := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(rel))
			return err
		}
		return nil
	})
	return dir, files, err
}
