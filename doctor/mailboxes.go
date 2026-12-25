package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
)

// mailboxWarnAt is where the mailbox check starts warning: 80 % of the
// unhandled-message cap past which a mailbox refuses mail (#8833, #8842).
const mailboxWarnAt = mail.MaxUnhandledMessages * 80 / 100

// mailboxRemedy is right for each kind of mailbox left in the check: a live
// session, an archived one (restored first), and "human", which is read
// outside any session. `--limit` reads a full mailbox in batches; each batch
// is marked handled as it is returned.
const mailboxRemedy = "the mailbox's owner clears it with `af mail check` (add `--limit N` to read it in batches): " +
	"a session runs it from inside itself (restore it first if it is archived), and the \"human\" mailbox from a " +
	"terminal outside any session in that project; only the recipient can mark its mail handled, so " +
	"`af doctor --fix` has nothing to do"

// checkMailboxes warns about every mailbox at 80 % or more of
// mail.MaxUnhandledMessages, naming the mailbox, its project and its count,
// and what clears it (mailboxRemedy). A mailbox whose session was killed —
// no session, live or archived, holds its title — is left out: sends to it
// are refused already, and nothing could clear it. "human" always counts.
// There is nothing for --fix to do: only the recipient may mark its mail
// handled.
//
// It reads each project's mail.jsonl directly and writes nothing
// (mail.ReadUnhandledCounts), so it needs no daemon and never holds one up:
// the daemon's writer takes no file lock, and a final line it is still
// appending is skipped. Cost: one sequential read of every mail log under
// the AF home, one project at a time, holding that project's decoded messages
// for a moment. Measured on a synthetic 60 MB log (35,000 messages): about
// 0.75-1.0 s, 177 MB allocated in total and about 100 MB live (#8842).
func checkMailboxes(ctx *scanContext, report *Report) {
	const name = "mailboxes"
	root := filepath.Join(ctx.opts.ConfigDir, "mail")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		report.Pass(sectionAutomations, name, "no mail stored")
		return
	}
	if err != nil {
		report.markIncomplete(name)
		report.Warn(sectionAutomations, name, fmt.Sprintf("could not read %s: %v", root, err),
			"check that the agent-factory home is readable, then rerun `af doctor`", false)
		return
	}

	type mailbox struct {
		repoID, address string
		unhandled       int
	}
	var near []mailbox
	var unreadable []string
	boxes := 0
	for _, e := range entries {
		if !e.IsDir() || config.ValidateRepoID(e.Name()) != nil {
			continue
		}
		counts, err := mail.ReadUnhandledCounts(filepath.Join(root, e.Name()))
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s: %v", e.Name(), err))
			continue
		}
		var titles map[string]bool // read once per project, and only if needed
		var titlesErr error
		for address, n := range counts {
			boxes++
			if n < mailboxWarnAt {
				continue
			}
			if address != "human" {
				if titles == nil && titlesErr == nil {
					titles, titlesErr = sessionTitles(e.Name())
				}
				// No session, live or archived, holds the title: it was
				// killed, and sends to it are refused already, so a full
				// mailbox harms nobody and nothing could clear it. An
				// unreadable session list keeps the warning.
				if titlesErr == nil && !titles[address] {
					continue
				}
			}
			near = append(near, mailbox{e.Name(), address, n})
		}
	}
	sort.Slice(near, func(i, j int) bool {
		if near[i].unhandled != near[j].unhandled {
			return near[i].unhandled > near[j].unhandled
		}
		if near[i].repoID != near[j].repoID {
			return near[i].repoID < near[j].repoID
		}
		return near[i].address < near[j].address
	})

	if len(unreadable) > 0 {
		report.markIncomplete(name)
		report.Warn(sectionAutomations, name, "could not read mail: "+strings.Join(unreadable, " · "),
			"check that the mail directories under the agent-factory home are readable, then rerun `af doctor`", false)
	}
	if len(near) == 0 {
		if len(unreadable) == 0 {
			report.Pass(sectionAutomations, name,
				fmt.Sprintf("%d mailbox(es) with unhandled mail, none at %d or more of the %d cap", boxes, mailboxWarnAt, mail.MaxUnhandledMessages))
		}
		return
	}

	projects := projectRootsByRepoID()
	details := make([]string, 0, len(near))
	for _, b := range near {
		project := b.repoID
		if r, ok := projects[b.repoID]; ok {
			project = r
		}
		state := "nearly full"
		if b.unhandled >= mail.MaxUnhandledMessages {
			state = "full, refusing new mail"
		}
		details = append(details, fmt.Sprintf("mailbox %q in %s holds %d unhandled message(s) of %d (%s)",
			b.address, project, b.unhandled, mail.MaxUnhandledMessages, state))
	}
	report.Warn(sectionAutomations, name, strings.Join(details, " · "),
		mailboxRemedy,
		true)
}

// sessionTitles returns the titles of every session the project has on disk,
// live or archived — the sessions whose mailboxes can still be read — from
// the same instances file the daemon resolves a mail recipient against. It
// reads the file and writes nothing.
func sessionTitles(repoID string) (map[string]bool, error) {
	raw, err := config.LoadRepoInstances(repoID)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("parse the session list of %s: %w", repoID, err)
	}
	titles := make(map[string]bool, len(rows))
	for _, r := range rows {
		titles[r.Title] = true
	}
	return titles, nil
}

// projectRootsByRepoID names projects by their root for the warning, best
// effort: a registry that does not read leaves the repo id as the name.
func projectRootsByRepoID() map[string]string {
	projects, err := config.ListProjects()
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(projects))
	for _, p := range projects {
		if _, seen := out[p.RepoID]; !seen && p.RepoID != "" {
			out[p.RepoID] = p.Root
		}
	}
	return out
}
