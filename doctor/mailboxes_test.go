package doctor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/stretchr/testify/require"
)

// mailSeq keeps message ids unique across writeMailbox calls: the store
// skips a repeated id, as it should.
var mailSeq int

// writeMailbox writes n unhandled messages to recipient into a project's
// mail log, straight to disk as the daemon's store would hold them.
func writeMailbox(t *testing.T, home, repoID, recipient string, n int) {
	t.Helper()
	dir := filepath.Join(home, "mail", repoID)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	var buf bytes.Buffer
	for i := 0; i < n; i++ {
		mailSeq++
		fmt.Fprintf(&buf, `{"v":1,"kind":"message","id":"%s-%s-%08d","from":"coord","to":%q,"recipients":[%q],"type":"message","created_at":"2026-12-24T00:00:00Z"}`+"\n",
			repoID, recipient, mailSeq, recipient, recipient)
	}
	f, err := os.OpenFile(filepath.Join(dir, "mail.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.Write(buf.Bytes())
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// writeSessions records the project's sessions on disk, as the daemon's
// instances file holds them (live and archived alike).
func writeSessions(t *testing.T, repoID string, titles ...string) {
	t.Helper()
	rows := make([]map[string]string, 0, len(titles))
	for _, title := range titles {
		rows = append(rows, map[string]string{"title": title})
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	require.NoError(t, config.SaveRepoInstances(repoID, raw))
}

func runMailboxCheck(t *testing.T, home string) CheckResult {
	t.Helper()
	report := &Report{}
	checkMailboxes(&scanContext{opts: Options{ConfigDir: home}}, report)
	rows := findCheckRows(report, "mailboxes")
	require.Len(t, rows, 1)
	for _, f := range report.Findings {
		require.Nil(t, f.fix, "only the recipient can mark mail handled: nothing for --fix")
	}
	return rows[0]
}

// The mailbox check (#8842) warns from 80 % of the cap, naming the mailbox,
// its project and count, and `af mail check` as what clears it; below that
// it passes, and with no mail at all it says so.
func TestCheckMailboxesWarnsFromEightyPercent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home) // an empty project registry: projects are named by repo id

	c := runMailboxCheck(t, home)
	require.Equal(t, StatusPass, c.Status)
	require.Equal(t, "no mail stored", c.Detail)

	writeSessions(t, "repoa", "w1", "w2")
	writeSessions(t, "repob", "coord")
	writeMailbox(t, home, "repoa", "w1", mailboxWarnAt-1)
	writeMailbox(t, home, "repoa", "w2", 3)
	c = runMailboxCheck(t, home)
	require.Equal(t, StatusPass, c.Status, "one under 80 %% is not a warning: %s", c.Detail)
	require.Contains(t, c.Detail, "2 mailbox(es)")

	writeMailbox(t, home, "repoa", "w1", 1)
	c = runMailboxCheck(t, home)
	require.Equal(t, StatusWarn, c.Status)
	require.True(t, c.Problem, "a mailbox about to refuse mail is actionable")
	require.Equal(t, `mailbox "w1" in repoa holds 8000 unhandled message(s) of 10000 (nearly full)`, c.Detail)
	require.Equal(t, mailboxRemedy, c.Remediation)
	for _, want := range []string{"`af mail check`", "`--limit N`", "restore it first if it is archived",
		`the "human" mailbox from a terminal outside any session in that project`, "`af doctor --fix` has nothing to do"} {
		require.Contains(t, c.Remediation, want, "the remedy covers a live session, an archived one, and human")
	}

	writeMailbox(t, home, "repob", "coord", mail.MaxUnhandledMessages)
	c = runMailboxCheck(t, home)
	require.Equal(t, StatusWarn, c.Status)
	require.Equal(t, `mailbox "coord" in repob holds 10000 unhandled message(s) of 10000 (full, refusing new mail)`+
		` · mailbox "w1" in repoa holds 8000 unhandled message(s) of 10000 (nearly full)`, c.Detail,
		"every mailbox over the line, fullest first, across projects")
}

// A mail log that cannot be read leaves the check incomplete — "could not
// look" is never a pass — and the other projects are still counted.
func TestCheckMailboxesUnreadableLogIsIncomplete(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	writeSessions(t, "repoa", "w1")
	writeMailbox(t, home, "repoa", "w1", mailboxWarnAt)
	bad := filepath.Join(home, "mail", "repob")
	require.NoError(t, os.MkdirAll(bad, 0o700))
	require.NoError(t, os.Symlink(filepath.Join(home, "elsewhere"), filepath.Join(bad, "mail.jsonl")))

	report := &Report{}
	checkMailboxes(&scanContext{opts: Options{ConfigDir: home}}, report)
	require.Contains(t, report.Incomplete, "mailboxes")
	rows := findCheckRows(report, "mailboxes")
	require.Len(t, rows, 2)
	require.Contains(t, rows[0].Detail, "could not read mail: repob: ")
	require.Contains(t, rows[1].Detail, `mailbox "w1" in repoa holds 8000`)
}

// A mailbox no session holds any more — killed, not archived — is left out:
// sends to it are refused already and nothing could clear it. "human" always
// counts, having no session; and a session list that cannot be read keeps
// the warning rather than dropping it.
func TestCheckMailboxesLeavesOutAKilledSessionsMailbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	writeSessions(t, "repoa", "archived-one")
	writeMailbox(t, home, "repoa", "killed", mailboxWarnAt)
	writeMailbox(t, home, "repoa", "archived-one", mailboxWarnAt)
	writeMailbox(t, home, "repoa", "human", mailboxWarnAt)

	c := runMailboxCheck(t, home)
	require.Equal(t, StatusWarn, c.Status)
	require.Equal(t, `mailbox "archived-one" in repoa holds 8000 unhandled message(s) of 10000 (nearly full)`+
		` · mailbox "human" in repoa holds 8000 unhandled message(s) of 10000 (nearly full)`, c.Detail,
		"the killed session's mailbox is left out; the archived one and human stay")

	writeMailbox(t, home, "repob", "w9", mailboxWarnAt)
	path := filepath.Join(home, "instances", "repob", config.InstancesFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
	c = runMailboxCheck(t, home)
	require.Contains(t, c.Detail, `mailbox "w9" in repob holds 8000`,
		"an unreadable session list keeps the warning")
	require.NotContains(t, c.Detail, `"killed"`)
}
