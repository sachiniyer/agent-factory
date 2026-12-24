package doctor

import (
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

// checkMailboxes warns about every mailbox at 80 % or more of
// mail.MaxUnhandledMessages, naming the mailbox, its project and its count,
// and the one thing that clears it: `af mail check` run in that session.
// There is nothing for --fix to do: only the recipient may mark its mail
// handled.
//
// It reads each project's mail.jsonl directly and writes nothing
// (mail.ReadUnhandledCounts), so it needs no daemon and never holds one up:
// the daemon's writer takes no file lock, and a final line it is still
// appending is skipped. Cost: one sequential read of every mail log under
// the AF home, one project at a time, keeping only message ids and
// recipients. Measured on a synthetic 60 MB log (35,000 messages): about
// 0.7 s, 126 MB allocated in total and about 35 MB live (#8842).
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
		for address, n := range counts {
			boxes++
			if n >= mailboxWarnAt {
				near = append(near, mailbox{e.Name(), address, n})
			}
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
		"run `af mail check` in that session to read its mail and mark it handled; only the recipient can, so `af doctor --fix` has nothing to do",
		true)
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
