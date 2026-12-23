package proposal

import (
	"errors"
	"fmt"
	"regexp"
)

// The off-box checkpoint (#8654). A session whose agent cannot open the
// store's files edits a working copy in its own sandbox and checkpoints by
// sending each doc it changed there, with the commit the working copy read it
// at. The store merges each doc against HEAD the way a Docs tab save does:
// separate edits merge, overlapping ones come back as a conflict with both
// versions and are not committed, and nothing is silently overwritten.

// DocUpload is one doc of an off-box checkpoint: the whole text the working
// copy holds and the commit it read the doc at.
type DocUpload struct {
	Doc  string `json:"doc"`
	Text string `json:"text"`
	Base string `json:"base"`
}

// UploadStatus is what an off-box checkpoint did with one doc.
type UploadStatus string

const (
	// UploadSaved means the doc at HEAD is now the text sent.
	UploadSaved UploadStatus = "saved"
	// UploadMerged means the text sent was merged with others' edits; Text is
	// the result now at HEAD.
	UploadMerged UploadStatus = "merged"
	// UploadConflict means the edits overlap. Nothing was committed for the
	// doc; Text holds both versions between af's markers and Theirs the doc
	// at Base.
	UploadConflict UploadStatus = "conflict"
	// UploadRemoved means the doc is no longer in the proposal (removed or
	// renamed by someone else). Nothing was committed for it.
	UploadRemoved UploadStatus = "removed"
	// UploadUnresolved means the text still holds conflict markers af wrote.
	// Nothing was committed for it.
	UploadUnresolved UploadStatus = "unresolved"
)

// DocCheckpoint is the result for one uploaded doc.
type DocCheckpoint struct {
	Doc    string       `json:"doc"`
	Status UploadStatus `json:"status"`
	// Text is what the working copy should hold now, for merged and
	// conflict. A saved doc already holds it, so it is not sent back.
	Text string `json:"text,omitempty"`
	// Theirs is the doc at Base, for a conflict.
	Theirs string `json:"theirs,omitempty"`
	// Base is the commit the working copy now holds the doc at: the
	// checkpoint's HEAD for saved and merged, the HEAD it conflicted with
	// for a conflict. Empty when the working copy's base is unchanged.
	Base string `json:"base,omitempty"`
}

// UploadCheckpoint is the result of Store.CheckpointUpload.
type UploadCheckpoint struct {
	Checkpoint
	Docs []DocCheckpoint `json:"docs"`
}

// The labels af gives a conflict it writes into a working copy. Only these
// exact marker lines are refused on the way back in: a doc may quote other
// conflict markers.
const uploadOursLabel = "af: your edit"

func uploadTheirsLabel(head string) string { return "af: proposal at " + shortCommit(head) }

var afMarkerLine = regexp.MustCompile(`(?m)^(<<<<<<< ` + regexp.QuoteMeta(uploadOursLabel) + `|>>>>>>> af: proposal at [0-9a-f]{7,64})\r?$`)

// CheckpointUpload commits the docs an off-box session sends as its own, in
// one commit. Uncommitted edits on disk are snapshotted as external first, so
// a local writer's work is never committed under this session's name. A
// request that names a doc twice, an invalid name or base, or an oversize
// text is refused before anything is written. The cursor moves as for
// Checkpoint.
func (s *Store) CheckpointUpload(sessionID string, docs []DocUpload) (*UploadCheckpoint, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	files, err := validateUploads(docs)
	if err != nil {
		return nil, err
	}
	if ok, err := s.present(); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotAttached
	}
	var res *UploadCheckpoint
	err = s.withLock(func() error {
		slug, cursor, err := s.sessionState(sessionID)
		if err != nil {
			return err
		}
		bases := make([]string, len(docs))
		for i, d := range docs {
			if bases[i], err = s.gitTrim("rev-parse", "--verify", "--quiet", d.Base+"^{commit}"); err != nil {
				return fmt.Errorf("unknown base commit %q for %s: run af proposal changes", d.Base, files[i])
			}
		}
		if _, err := s.snapshot(); err != nil {
			return err
		}
		head, err := s.head()
		if err != nil {
			return err
		}
		res = &UploadCheckpoint{Docs: make([]DocCheckpoint, len(docs))}
		var writes []uploadWrite
		for i, d := range docs {
			rel := slug + "/" + files[i]
			out := &res.Docs[i]
			out.Doc = files[i]
			theirs, ok, err := s.blobAt(head, rel)
			switch {
			case err != nil:
				return err
			case !ok:
				out.Status = UploadRemoved
				continue
			case afMarkerLine.MatchString(d.Text):
				out.Status = UploadUnresolved
				continue
			}
			baseText, err := s.fileAt(bases[i], rel)
			if err != nil {
				return err
			}
			next, merged, clean, err := s.threeWay(d.Text, baseText, theirs, [3]string{uploadOursLabel, "base", uploadTheirsLabel(head)})
			if err != nil {
				return err
			}
			switch {
			case !clean:
				*out = DocCheckpoint{Doc: files[i], Status: UploadConflict, Text: next, Theirs: theirs, Base: head}
				continue
			case merged:
				out.Status, out.Text = UploadMerged, next
			default:
				out.Status = UploadSaved
			}
			if next != theirs {
				writes = append(writes, uploadWrite{i, theirs, next})
			}
		}
		var rels []string
		for n, w := range writes {
			if err := s.writeDoc(slug, files[w.i], []byte(w.next)); err != nil {
				return s.restoreDocs(slug, files, writes[:n], err)
			}
			rels = append(rels, slug+"/"+files[w.i])
		}
		if len(rels) > 0 {
			if res.Commit, err = s.commitPaths("checkpoint "+slug, AuthorAgent, sessionID, rels...); err != nil {
				return s.restoreDocs(slug, files, writes, err)
			}
		}
		at := head
		if res.Commit != "" {
			at = res.Commit
		}
		for i := range res.Docs {
			if st := res.Docs[i].Status; st == UploadSaved || st == UploadMerged {
				res.Docs[i].Base = at
			}
		}
		res.Slug = slug
		res.Cursor, res.Unseen, err = s.advanceCursor(slug, sessionID, cursor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// uploadWrite is one doc an upload replaces: docs[i], from old to next.
type uploadWrite struct {
	i         int
	old, next string
}

// restoreDocs puts back the docs a failed checkpoint already wrote.
func (s *Store) restoreDocs(slug string, files []string, written []uploadWrite, cause error) error {
	for _, w := range written {
		cause = s.restoreDoc(slug, files[w.i], []byte(w.old), cause)
	}
	return cause
}

func validateUploads(docs []DocUpload) ([]string, error) {
	if len(docs) == 0 {
		return nil, errors.New("no docs to checkpoint")
	}
	files := make([]string, len(docs))
	seen := map[string]bool{}
	for i, d := range docs {
		n, err := NormalizeDocName(d.Doc)
		if err != nil {
			return nil, err
		}
		files[i] = docFile(n)
		if seen[files[i]] {
			return nil, fmt.Errorf("%s is named twice in one checkpoint", files[i])
		}
		seen[files[i]] = true
		if !commitIDPattern.MatchString(d.Base) {
			return nil, fmt.Errorf("%s needs the commit the working copy read it at as its base, got %q", files[i], d.Base)
		}
		if len(d.Text) > maxDocSize {
			return nil, fmt.Errorf("%s is larger than %d MiB; af does not write proposal docs that large", files[i], maxDocSize>>20)
		}
	}
	return files, nil
}
