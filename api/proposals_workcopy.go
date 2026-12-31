package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
	"github.com/sachiniyer/agent-factory/proposal"
)

// A sandbox session's proposal working copy (#8654). The agent in a sandbox
// cannot open the docs in the daemon's store, so its own af keeps a copy in the
// session directory, next to the workspace and outside it:
// <session dir>/proposal/<slug>/<doc>.md for the agent, and
// <session dir>/proposal/.af/ for af's bookkeeping, a pristine copy of each doc
// as last synced and state.json with the commit it was read at. attach and
// changes pull into it, checkpoint sends each doc that differs from its
// pristine copy, and the daemon merges it. A doc the agent edited is never
// replaced, so edits stay in the sandbox until a checkpoint lands.

// proposalRequestLimit is the daemon's request body limit (maxHTTPBodyBytes).
const proposalRequestLimit = 16 << 20

type workingCopy struct{ proposal.WorkingCopy }

// proposalSessionDir is the sandbox's session directory, which holds the
// callback credential: the one the agent-server and the archive check use
// (runtimetoken.SessionDir), which sees through <session dir>/af being a link
// into the per-host binary cache. A directory without the credential is never
// used: on a host whose cache every session shares, a copy there would be
// shared too.
var proposalSessionDir = func() (string, error) {
	dir, err := runtimetoken.SessionDir()
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, pushcred.CallbackEnvFile)); err != nil {
		return "", fmt.Errorf("af proposal keeps a sandbox session's docs in its session directory, but %s has no %s: run the af in the session directory, from the session's own pane or by its full path", dir, pushcred.CallbackEnvFile)
	}
	return dir, nil
}

// offBox runs fn in place of a verb's local flow when this af runs in a
// sandbox session, under the callback credential bound to it. off is true when
// fn ran, or when finding out failed after the daemon reported a binding. A
// local session never gets here past the first check.
func offBox(fn func() (any, error)) (out any, off bool, err error) {
	if !apiclient.IsRemoteTarget() || !apiclient.HasDaemonToken() {
		return nil, false, nil
	}
	if _, off, err = pollCredentialBoundCaller(); err != nil || !off {
		return nil, err != nil, err
	}
	out, err = fn()
	return out, true, err
}

func openWorkingCopy(needSlug bool) (*workingCopy, error) {
	dir, err := proposalSessionDir()
	if err != nil {
		return nil, err
	}
	pwc, err := proposal.OpenWorkingCopy(dir)
	if err != nil {
		return nil, err
	}
	if needSlug && pwc.Slug == "" {
		return nil, errors.New("this session has no proposal working copy: run af proposal attach <slug>")
	}
	return &workingCopy{*pwc}, nil
}

// docFile turns a doc name the daemon sent into a file name, refusing any name
// that is not a plain doc name before it is used as a path.
func docFile(name string) (string, error) {
	base, err := proposal.NormalizeDocName(name)
	return base + ".md", err
}

// set records text at base as the doc's pristine copy and, with working, as the
// agent's file too. The pristine copy goes first: a file without one counts as
// edited, so an interrupted write never replaces it later.
func (wc *workingCopy) set(f, text, base string, working bool) error {
	if err := writeWC(wc.Pristine(f), text); err != nil {
		return err
	}
	if working {
		if err := writeWC(wc.File(f), text); err != nil {
			return err
		}
	}
	wc.Bases[f] = base
	delete(wc.Stale, f)
	return nil
}

// forget drops af's record of a doc. The agent's file stays.
func (wc *workingCopy) forget(f string) error {
	delete(wc.Bases, f)
	delete(wc.Stale, f)
	if err := os.Remove(wc.Pristine(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeWC(path, text string) error {
	if err := config.MkdirAllUnderAFHome(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return config.AtomicWriteFile(path, []byte(text), 0o600)
}

// save writes state.json, last, after every file it describes.
func (wc *workingCopy) save() error {
	raw, err := json.Marshal(wc.WorkingCopyState)
	if err != nil {
		return err
	}
	return writeWC(wc.Meta("state.json"), string(raw))
}

func (wc *workingCopy) requireNoEdits(verb string) error {
	files, err := wc.Uncheckpointed()
	if err != nil {
		return err
	}
	if len(files) > 0 {
		return fmt.Errorf("%s in %s holds text that was never checkpointed: run af proposal checkpoint, and move out any file that is not a doc of the proposal, before you %s", strings.Join(files, ", "), wc.Path(), verb)
	}
	return nil
}

// removeTracked deletes the docs af syncs and its bookkeeping, then the
// working copy's directory if nothing else is left in it. A doc edited since
// the caller checked is left in place with af's bookkeeping, and removeTracked
// returns it.
func (wc *workingCopy) removeTracked() (edited []string, err error) {
	for f := range wc.Bases {
		if wc.Edited(f) {
			edited = append(edited, f)
		} else if err := os.Remove(wc.File(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	sort.Strings(edited)
	if len(edited) > 0 {
		// Their pristine copies and bases stay, so attaching again and
		// checkpointing sends them as edits rather than unknown files.
		return edited, nil
	}
	if err := os.RemoveAll(wc.Meta("")); err != nil {
		return nil, err
	}
	if left, err := os.ReadDir(wc.Path()); err == nil && len(left) == 0 {
		return edited, os.Remove(wc.Path())
	}
	return edited, nil
}

// errAttachedElsewhere explains a working copy of slug held by a session now
// attached to current ("" when unknown): nothing was changed, and the way out
// keeps the copy's text.
func (wc *workingCopy) errAttachedElsewhere(current string) error {
	now := "another proposal"
	if current != "" {
		now = "proposal " + current
	}
	return fmt.Errorf("this session is now attached to %s, but the working copy in %s holds proposal %s with text that was never checkpointed: nothing was changed. To keep it, run af proposal attach %s, then af proposal checkpoint, then attach the other proposal again; or move the files out of %s and run af proposal attach", now, wc.Path(), wc.Slug, wc.Slug, wc.Path())
}

// attachedElsewhere turns the daemon's refusal of a request for another
// proposal than the session's into errAttachedElsewhere, naming both.
func (wc *workingCopy) attachedElsewhere(err error) error {
	if err == nil || !strings.Contains(err.Error(), "attached to another proposal") {
		return err
	}
	// Attaching with no slug reports the current proposal and changes nothing.
	var info daemon.AttachProposalResponse
	if wcCall("AttachProposal", daemon.AttachProposalRequest{WorkingCopy: true}, &info) != nil {
		info.Slug = ""
	}
	return wc.errAttachedElsewhere(info.Slug)
}

func keptField(kept []string) map[string]any {
	if len(kept) == 0 {
		return nil
	}
	return map[string]any{"kept": kept}
}

// refresh brings the working copy to the proposal's doc list: a new doc and a
// doc others changed are downloaded, and a doc others removed is deleted,
// unless the agent edited it, in which case it is kept for the next checkpoint
// to merge. With repair, every doc counts as changed, so a doc the agent
// deleted, or one a lost changes reply left old, is downloaded again. Every
// download finishes before anything is written, so a failed one leaves the
// working copy as it was. It returns the docs it kept.
func (wc *workingCopy) refresh(docs []string, repair bool) ([]string, error) {
	type download struct{ file, text, commit string }
	var got []download
	var kept []string
	current := map[string]bool{}
	for _, name := range docs {
		f, err := docFile(name)
		if err != nil {
			return nil, err
		}
		current[f] = true
		_, known := wc.Bases[f]
		if known && !repair && !wc.Stale[f] {
			continue
		}
		if known && wc.Edited(f) {
			kept = append(kept, f)
			continue
		}
		var doc daemon.ReadProposalDocResponse
		if err := wcCall("ReadProposalDoc", daemon.ReadProposalDocRequest{Slug: wc.Slug, Doc: f}, &doc); err != nil {
			return nil, fmt.Errorf("%w; nothing in %s was changed: run the command again", err, wc.Path())
		}
		if w, ok := wc.Local(f); !known && ok && w != doc.Text && wc.Edited(f) {
			return nil, fmt.Errorf("%s holds text af did not write, so af will not replace it with the proposal's %s: move it out of %s and run af proposal attach again; nothing was changed", wc.File(f), f, wc.Path())
		}
		got = append(got, download{f, doc.Text, doc.Commit})
	}
	for _, d := range got {
		// The agent may have saved the doc while the downloads ran: look again
		// right before replacing it.
		if w, ok := wc.Local(d.file); ok && w != d.text && wc.Edited(d.file) {
			kept = append(kept, d.file)
			continue
		}
		if err := wc.set(d.file, d.text, d.commit, true); err != nil {
			return nil, err
		}
	}
	for f := range wc.Bases {
		switch {
		case current[f]:
		case wc.Edited(f):
			kept = append(kept, f)
		default:
			if err := wc.forget(f); err != nil {
				return nil, err
			}
			if err := os.Remove(wc.File(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	sort.Strings(kept)
	return kept, wc.save()
}

// withFields adds fields to a reply, when there are any.
func withFields(resp any, fields map[string]any) (any, error) {
	if len(fields) == 0 {
		return resp, nil
	}
	raw, err := json.Marshal(resp)
	var out map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	for k, v := range fields {
		if out != nil {
			out[k] = v
		}
	}
	return out, err
}

// wcAttach attaches the session and fills its working copy.
func wcAttach(slug string) (any, error) {
	wc, err := openWorkingCopy(false)
	if err != nil {
		return nil, err
	}
	if slug != "" && wc.Slug != "" && slug != wc.Slug {
		if err := wc.requireNoEdits("attach " + slug); err != nil {
			return nil, err
		}
	}
	var info daemon.AttachProposalResponse
	if err := wcCall("AttachProposal", daemon.AttachProposalRequest{Slug: slug, WorkingCopy: true}, &info); err != nil {
		return nil, err
	}
	if err := proposal.ValidateSlug(info.Slug); err != nil {
		return nil, fmt.Errorf("the daemon answered attach with an invalid proposal: %w", err)
	}
	if info.Slug != wc.Slug {
		// A working copy holds one proposal. The old one goes only when none
		// of its files holds text that was never checkpointed. Otherwise the
		// copy and its bookkeeping stay untouched (the daemon attached the
		// session first, so an explicit slug was checked above and this is a
		// bare attach following an attachment made elsewhere).
		if left, err := wc.Uncheckpointed(); err != nil {
			return nil, err
		} else if len(left) > 0 {
			return nil, wc.errAttachedElsewhere(info.Slug)
		}
		if wc.Slug != "" {
			if edited, err := wc.removeTracked(); err != nil {
				return nil, err
			} else if len(edited) > 0 {
				return nil, wc.errAttachedElsewhere(info.Slug)
			}
		}
		if err := os.RemoveAll(wc.Meta("")); err != nil {
			return nil, err
		}
		wc.WorkingCopyState = proposal.WorkingCopyState{Slug: info.Slug, Bases: map[string]string{}, Stale: map[string]bool{}}
	}
	kept, err := wc.refresh(info.Docs, true)
	if err != nil {
		return nil, err
	}
	info.Path = wc.Path()
	info.Rules = proposal.WorkingCopyRules(info.Slug, info.Path)
	return withFields(info, keptField(kept))
}

// wcDetach detaches the session and removes its working copy, which holds no
// edits by then.
func wcDetach() (any, error) {
	wc, err := openWorkingCopy(false)
	if err != nil {
		return nil, err
	}
	if err := wc.requireNoEdits("detach"); err != nil {
		return nil, err
	}
	var resp daemon.DetachProposalResponse
	if err := wcCall("DetachProposal", daemon.DetachProposalRequest{}, &resp); err != nil {
		return nil, err
	}
	if edited, err := wc.removeTracked(); err != nil {
		return nil, err
	} else if len(edited) > 0 {
		return nil, fmt.Errorf("detached from %s, but %s changed while af detached and stays in %s, no longer synced: attach the proposal again and checkpoint it, or move it out", resp.Slug, strings.Join(edited, ", "), wc.Path())
	}
	return map[string]any{"slug": resp.Slug, "detached": resp.Detached}, nil
}

// wcChanges prints others' edits, as on the daemon's machine, and pulls them
// into every doc the agent has not edited.
func wcChanges() (any, error) {
	wc, err := openWorkingCopy(true)
	if err != nil {
		return nil, err
	}
	var resp daemon.PullProposalChangesResponse
	if err := wcCall("PullProposalChanges", daemon.PullProposalChangesRequest{Slug: wc.Slug}, &resp); err != nil {
		return nil, wc.attachedElsewhere(err)
	}
	if resp.Edits == nil {
		resp.Edits = []proposal.Edit{}
	}
	// The docs to read for a partial patch are in the working copy.
	resp.SetNext(wc.Path())
	for _, e := range resp.Edits {
		for _, name := range e.Files {
			if f, err := docFile(name); err == nil {
				wc.Stale[f] = true
			}
		}
	}
	if len(wc.Stale) == 0 {
		return resp, nil
	}
	// The cursor has moved past these edits, so remember which docs they
	// touched before downloading: a failed download is retried next time.
	if err := wc.save(); err != nil {
		return nil, err
	}
	// The doc list, to learn which docs others added or removed: attaching to
	// the attached slug again changes nothing.
	var info daemon.AttachProposalResponse
	if err := wcCall("AttachProposal", daemon.AttachProposalRequest{Slug: wc.Slug, WorkingCopy: true}, &info); err != nil {
		return nil, err
	}
	kept, err := wc.refresh(info.Docs, false)
	if err != nil {
		return nil, err
	}
	return withFields(resp, keptField(kept))
}

// wcCheckpoint sends every edited doc with its base and applies the result.
func wcCheckpoint() (any, error) {
	wc, err := openWorkingCopy(true)
	if err != nil {
		return nil, err
	}
	var docs []proposal.DocUpload
	sent := map[string]string{}
	for _, f := range wc.EditedDocs() {
		text, _ := wc.Local(f)
		docs = append(docs, proposal.DocUpload{Doc: f, Text: text, Base: wc.Bases[f]})
		sent[f] = text
	}
	req := daemon.CheckpointProposalRequest{WorkingCopy: true, Docs: docs, Slug: wc.Slug}
	if raw, err := json.Marshal(req); err != nil {
		return nil, err
	} else if len(raw) > proposalRequestLimit {
		return nil, fmt.Errorf("the edited docs come to %d bytes, more than the daemon's %d MiB limit for one checkpoint: nothing was sent, and your edits are still in %s; shorten the largest docs and checkpoint again", len(raw), proposalRequestLimit>>20, wc.Path())
	}
	var resp daemon.CheckpointProposalResponse
	if err := wcCall("CheckpointProposal", req, &resp); err != nil {
		if other := wc.attachedElsewhere(err); other != err {
			return nil, other
		}
		return nil, fmt.Errorf("%w; your edits are still in %s, and running af proposal checkpoint again is safe: a retry never repeats an edit that landed", err, wc.Path())
	}
	var failed []string
	markers, removed := false, false
	for i, d := range resp.Docs {
		f, err := docFile(d.Doc)
		text, ok := sent[f]
		if err != nil || !ok {
			continue
		}
		delete(sent, f)
		// A doc the agent changed again while the checkpoint ran keeps its
		// file and its old base, so the next checkpoint merges it again.
		w, _ := wc.Local(f)
		current := w == text
		switch d.Status {
		case proposal.UploadSaved:
			err = wc.set(f, text, d.Base, false)
		case proposal.UploadMerged:
			if current {
				err = wc.set(f, d.Text, d.Base, true)
			}
		case proposal.UploadConflict:
			if current {
				// Both versions go into the agent's file; the pristine copy
				// is the proposal's, so the resolved file counts as edited.
				if err = wc.set(f, d.Theirs, d.Base, false); err == nil {
					err = writeWC(wc.File(f), d.Text)
				}
			}
			markers = true
		case proposal.UploadRemoved:
			err, removed = wc.forget(f), true
		default:
			markers = markers || d.Status == proposal.UploadUnresolved
		}
		if err != nil {
			return nil, err
		}
		if d.Status != proposal.UploadSaved && d.Status != proposal.UploadMerged {
			failed = append(failed, f+" ("+string(d.Status)+")")
		}
		resp.Docs[i].Text, resp.Docs[i].Theirs = "", ""
	}
	// A doc the reply does not mention may not have landed; it stays edited,
	// so the next checkpoint sends it again.
	for _, f := range wc.EditedDocs() {
		if _, missing := sent[f]; missing {
			failed = append(failed, f+" (not confirmed: not in the daemon's reply)")
		}
	}
	if err := wc.save(); err != nil {
		return nil, err
	}
	// A file the agent created is never sent: say so, or the agent takes the
	// success for its new doc too.
	var note map[string]any
	if files, err := wc.Untracked(); err != nil {
		return nil, err
	} else if len(files) > 0 {
		note = map[string]any{"untracked": files, "untracked_note": "not sent: these files are not docs of the proposal, and a sandbox session cannot add a doc; ask the user to add it, then move your text into the new doc"}
	}
	out, err := withFields(resp, note)
	if err != nil || len(failed) == 0 {
		return out, err
	}
	if err := jsonOut(out); err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("not checkpointed: %s; any other edited doc was", strings.Join(failed, ", "))
	if markers {
		msg += fmt.Sprintf(". A conflicted doc in %s holds both versions between a \"<<<<<<< af: your edit\" line and a \">>>>>>> af: proposal at <commit>\" line: keep what both need, delete the marker lines, and run af proposal checkpoint again", wc.Path())
	}
	if removed {
		msg += fmt.Sprintf(". Someone removed a doc you edited: your file stays in %s, and af no longer syncs it; ask the user whether to add it back", wc.Path())
	}
	return nil, errors.New(msg)
}

// wcCall is callProposalRoute with the refusal an older daemon gives a sandbox
// credential explained: before #8654 no proposal route admitted it. The
// credential itself was just accepted for the caller lookup, so the route is
// what the daemon refused.
func wcCall(method string, req, resp any) error {
	err := callProposalRoute(method, req, resp)
	if err != nil && strings.HasPrefix(err.Error(), "unauthorized") {
		return fmt.Errorf("the daemon at %s refused %s for this sandbox session (%w): its af is older than this one and does not let a sandbox session work on a proposal. Upgrade af on the daemon's host (af upgrade there), then run this again", apiclient.RemoteTargetURL(), method, err)
	}
	return err
}
