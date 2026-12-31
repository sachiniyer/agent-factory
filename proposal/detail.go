package proposal

import (
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// DocRef names one doc of a proposal.
type DocRef struct {
	Name string `json:"name"`
	File string `json:"file"`
	// OpenQuestions counts the doc's "> [!question]" callouts, so a client can
	// show per-doc counts without downloading every doc.
	OpenQuestions int `json:"open_questions"`
}

// Detail is what the Docs tab needs to draw a proposal.
type Detail struct {
	Slug string   `json:"slug"`
	Path string   `json:"path"`
	Head string   `json:"head"`
	Docs []DocRef `json:"docs"`
	// Templates are the template names the proposal does not use yet.
	Templates        []string `json:"templates"`
	OpenQuestions    int      `json:"open_questions"`
	AttachedSessions []string `json:"attached_sessions"`
}

// The callout rules of web/src/callouts.ts (findCallouts), which the Docs tab
// counts with: at most three spaces before ">", at most one space or tab after
// it, and nothing inside a fenced code block. testdata/question_counts.json pins
// both counters to the same cases.
var (
	questionHead = regexp.MustCompile(`(?i)^ {0,3}>[ \t]?\[!question\]`)
	calloutFence = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
)

// CountOpenQuestions counts the "> [!question]" callouts in text, outside
// fenced code blocks.
func CountOpenQuestions(text string) int {
	n := 0
	fence := ""
	for _, line := range strings.Split(text, "\n") {
		m := calloutFence.FindStringSubmatch(line)
		switch {
		case fence != "":
			if m != nil && m[1][0] == fence[0] && len(m[1]) >= len(fence) {
				fence = ""
			}
		case m != nil:
			fence = m[1]
		case questionHead.MatchString(line):
			n++
		}
	}
	return n
}

// Head returns the store's HEAD commit, or "" when the store has no repository
// yet.
func (s *Store) Head() (string, error) {
	if ok, err := s.present(); err != nil || !ok {
		return "", err
	}
	return s.head()
}

// Detail describes proposal slug. AttachedSessions is left for the caller,
// which knows the session titles.
func (s *Store) Detail(slug string) (*Detail, error) {
	if err := s.RequireSlug(slug); err != nil {
		return nil, err
	}
	files, err := s.Docs(slug)
	if err != nil {
		return nil, err
	}
	head, err := s.Head()
	if err != nil {
		return nil, err
	}
	d := &Detail{Slug: slug, Path: s.SlugPath(slug), Head: head, Docs: []DocRef{}, AttachedSessions: []string{}}
	used := map[string]bool{}
	for _, f := range files {
		name := strings.TrimSuffix(f, ".md")
		used[name] = true
		ref := DocRef{Name: name, File: f}
		// A doc af cannot read still belongs in the list, so the user can
		// find and repair it.
		if data, err := s.readDoc(slug, f); err == nil {
			ref.OpenQuestions = CountOpenQuestions(string(data))
		}
		d.OpenQuestions += ref.OpenQuestions
		d.Docs = append(d.Docs, ref)
	}
	names, err := TemplateNames()
	if err != nil {
		return nil, err
	}
	d.Templates = []string{}
	for _, n := range names {
		if !used[n] {
			d.Templates = append(d.Templates, n)
		}
	}
	return d, nil
}

// TemplateNames lists every template name: the built-in ones in display order,
// then user templates that are not built in, alphabetically.
func TemplateNames() ([]string, error) {
	names := append([]string(nil), BuiltinTemplates...)
	dir, err := userTemplateDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var extra []string
	for _, e := range entries {
		base, ok := strings.CutSuffix(e.Name(), ".md")
		if e.IsDir() || !ok || !namePattern.MatchString(base) || slices.Contains(names, base) {
			continue
		}
		extra = append(extra, base)
	}
	sort.Strings(extra)
	return append(names, extra...), nil
}

// ReadAt returns an existing doc together with the commit it is at. It first
// commits uncommitted edits of that doc as external, so the text is exactly the
// doc at the returned commit and can serve as the base of a later Save.
// snapshotted is true when it made that external commit.
func (s *Store) ReadAt(slug, doc string) (text, file, commit string, snapshotted bool, err error) {
	err = s.withLock(func() error {
		_, f, err := s.docPath(slug, doc)
		if err != nil {
			return err
		}
		file = f
		snap, err := s.commitPaths("snapshot external edits", AuthorExternal, "", slug+"/"+f)
		if err != nil {
			return err
		}
		snapshotted = snap != ""
		if commit, err = s.head(); err != nil {
			return err
		}
		text, err = s.fileAt(commit, slug+"/"+f)
		return err
	})
	return text, file, commit, snapshotted, err
}
