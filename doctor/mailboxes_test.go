package doctor

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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
	for _, want := range []string{"`af mail check`", "restore it first if it is archived or gone",
		`the "human" mailbox from a terminal outside any session in that project`, "`af doctor --fix` has nothing to do"} {
		require.Contains(t, c.Remediation, want, "the remedy covers a live session, an archived or gone one, and human")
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
