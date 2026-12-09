package tmux

// unquotePaneStartCommand is the only path that attributes a held-dead tmux
// pane to the process tab af launched (readPaneExit -> paneLaunchIsRecorded),
// so a mis-decode of tmux's pane_start_command recording is the difference
// between a finished command's exit being stamped and the tab reading Running
// forever. These tests pin the decoder against the recording real tmux 3.5a
// produces (verified against its args_escape + utf8_stravis under
// VIS_OCTAL|VIS_CSTYLE|VIS_TAB|VIS_NL|VIS_DQ): a literal newline is the two
// bytes \n, a tab \t, a CR \r, another control byte \NNN, and \, " and (ahead
// of a letter/_/{) $ are backslash-escaped — the four-escape assumption the
// original code shipped with (#6336) mis-decoded \n into "n" and so lost every
// control-byte launch.

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/shellquote"
)

// recordStartCommand renders the #{pane_start_command} recording real tmux 3.5a
// answers for af's wrapper of a program: the wrapper — af's executable, the
// sessionenv exec marker, the agent and an extras count, then the program — is
// the single argv tmux stored, so args_escape double-quote-wraps the whole
// thing and utf8_stravis VIS-escapes its control bytes. escapedTail is the
// program's shellquoted form as it appears inside that recording (its control
// bytes VIS-escaped), so each test pins tmux's real escaping rather than
// re-deriving it through a second encoder that could share the decoder's blind
// spots.
func recordStartCommand(escapedTail string) string {
	return `"/usr/bin/af ` + sessionenv.ExecMarker + ` sh 0 ` + escapedTail + `"`
}

// TestUnquotePaneStartCommand_PinsExactBytes pins the decoder's output for
// every escape tmux's VIS flags can emit inside a double-quoted recording,
// including the NUL ambiguity: VIS_CSTYLE renders NUL as \0 but pads it to
// \000 when the next byte is an octal digit, so a three-digit octal read
// consumes only the NUL.
func TestUnquotePaneStartCommand_PinsExactBytes(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`"a\nb"`, "a\nb"},
		{`"a\tb"`, "a\tb"},
		{`"a\rb"`, "a\rb"},
		{`"a\ab"`, "a\ab"},
		{`"a\bb"`, "a\bb"},
		{`"a\fb"`, "a\fb"},
		{`"a\vb"`, "a\vb"},
		{`"a\001b"`, "a\x01b"},
		{`"a\037b"`, "a\x1fb"},
		{`"a\177b"`, "a\x7fb"},
		{`"a\0b"`, "a\x00b"},     // NUL followed by a non-octal byte: \0
		{`"a\0001b"`, "a\x001b"}, // NUL followed by an octal digit: \000, then "1b"
		{`"a\\b"`, "a\\b"},       // \\ -> a single backslash
		{`"a\"b"`, "a\"b"},       // \" -> a double quote
		{`"a\$b"`, "a$b"},        // \$ -> a dollar
		{`"plain"`, "plain"},     // no escapes
		{`""`, ""},               // empty quoted content
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			require.Equal(t, tc.want, unquotePaneStartCommand(tc.in))
		})
	}
}

// TestUnquotePaneStartCommand_PassesThroughUnquotedRecordings confirms the
// function leaves a recording tmux did not double-quote (an older recording,
// or an existing fixture's quote-free shape) untouched, so attributing a plain
// launch keeps its existing behavior.
func TestUnquotePaneStartCommand_PassesThroughUnquotedRecordings(t *testing.T) {
	for _, s := range []string{
		shimStartCommand, // a quote-free af launch, as the fixtures use
		`sh -c 'exit 7'`, // a pane af did not launch
		"",               // nothing recorded
		`single`,         // a bare token
	} {
		t.Run(s, func(t *testing.T) {
			require.Equal(t, s, unquotePaneStartCommand(s))
		})
	}
}

// TestPaneLaunchIsRecorded_AttributesAControlByteLaunch is the round-trip the
// original decoder could not make: feed the recording real tmux produces for
// af's wrapper of a program carrying a control byte and confirm attribution
// succeeds — the decoded tail equals the shellquoted form af wrote, control
// byte and all. Before the fix each control case decoded to a mangled string
// (\n -> "n", \001 -> "001", \" -> "b" lost, \$ -> "b" lost) and af's own
// held-dead pane read as foreign.
func TestPaneLaunchIsRecorded_AttributesAControlByteLaunch(t *testing.T) {
	cases := []struct {
		name        string
		program     string // the raw program af stores, with real control bytes
		escapedTail string // shellquote.Quote(program) with control bytes VIS-escaped, as tmux records it
	}{
		{"newline", "printf hi\nsleep 1", `'printf hi\nsleep 1'`},
		{"tab", "printf a\tb c", `'printf a\tb c'`},
		{"carriage return", "printf a\rb c", `'printf a\rb c'`},
		{"bell", "printf a\x07b c", `'printf a\ab c'`},
		{"backspace", "printf a\x08b c", `'printf a\bb c'`},
		{"form feed", "printf a\x0cb c", `'printf a\fb c'`},
		{"vertical tab", "printf a\x0bb c", `'printf a\vb c'`},
		{"control octet 0x01", "printf a\x01b c", `'printf a\001b c'`},
		{"control octet 0x1f", "printf a\x1fb c", `'printf a\037b c'`},
		{"NUL then letter", "printf a\x00b c", `'printf a\0b c'`},
		{"NUL then octal digit", "printf a\x001b c", `'printf a\0001b c'`},
		{"DEL", "printf a\x7fb c", `'printf a\177b c'`},
		{"backslash", "printf a\\bc d", `'printf a\\bc d'`},
		{"double quote", `printf a"b c`, `'printf a\"b c'`},
		{"dollar before letter", "echo $HOME", `'echo \$HOME'`},
		{"dollar before digit (unescaped)", "echo $1", `'echo $1'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recording := recordStartCommand(tc.escapedTail)
			decoded := unquotePaneStartCommand(recording)

			wantTail := " " + shellquote.Quote(tc.program)
			require.True(t, strings.HasSuffix(decoded, wantTail),
				"decoded %q does not end with the raw program tail %q", decoded, wantTail)

			ts := newTmuxSession(toTmuxName("unquote-"+tc.name, ""), tc.program,
				NewMockPtyFactory(t), cmd_test.MockCmdExec{})
			require.True(t, ts.paneLaunchIsRecorded([]string{recording}),
				"attribution failed for a control-byte program af launched")
		})
	}
}

// TestProbePaneExit_AttributesAHeldDeadPaneWhoseCommandHasANewline closes the
// consequence chain the bug report describes: under remain-on-exit a pane af
// launched for a command containing a newline is held dead with a collected
// status, and the probe attributes it (dead, with status) rather than leaving
// the tab reading Running — so stampTabExit/RecordTabExits can stamp the real
// exit and FinishedAndQuiet can preserve the output instead of killing the
// pane.
func TestProbePaneExit_AttributesAHeldDeadPaneWhoseCommandHasANewline(t *testing.T) {
	shrinkPaneStatusWait(t)
	gone := exitedProcess(t).PID

	program := "printf hi\nsleep 1" // real newline, as `af tabs create --command $'...\n...'` carries
	recording := recordStartCommand(`'printf hi\nsleep 1'`)
	state := paneState{deaths: "1", tty: "/dev/pts/0",
		stampCmd: recording, startCmd: recording}

	ts := NewTmuxSessionWithDeps("pane-exit-control-char", program, nil,
		deadPaneExec(t, strconv.Itoa(gone), strconv.Itoa(gone)+":0:/dev/pts/0",
			state, "0", "", "1726000000", nil))

	dead, status, statusKnown, _, known := ts.ProbePaneExit()
	require.True(t, known, "af's own held-dead pane must be known")
	require.True(t, dead,
		"a held-dead pane af launched for a newline command is attributed, not left reading alive")
	require.True(t, statusKnown)
	require.Equal(t, 0, status)
}

// TestPaneLaunchIsRecorded_PassThroughAndForeignPanes pins the no-regression
// boundary: a quote-free recording still attributes af's own launch, and a
// pane af did not launch — whether it carries af's marker with the wrong
// program tail, no marker at all, or an empty program — never attributes.
func TestPaneLaunchIsRecorded_PassThroughAndForeignPanes(t *testing.T) {
	t.Run("quote-free own launch still attributes", func(t *testing.T) {
		ts := newTmuxSession(toTmuxName("plain", ""), "true",
			NewMockPtyFactory(t), cmd_test.MockCmdExec{})
		require.True(t, ts.paneLaunchIsRecorded([]string{shimStartCommand}))
	})

	t.Run("marker present but wrong program tail does not attribute", func(t *testing.T) {
		ts := newTmuxSession(toTmuxName("other", ""), "true",
			NewMockPtyFactory(t), cmd_test.MockCmdExec{})
		require.False(t, ts.paneLaunchIsRecorded([]string{recordStartCommand(`'sleep 999'`)}),
			"the marker alone is not launch provenance")
	})

	t.Run("no marker does not attribute", func(t *testing.T) {
		ts := newTmuxSession(toTmuxName("foreign", ""), "true",
			NewMockPtyFactory(t), cmd_test.MockCmdExec{})
		require.False(t, ts.paneLaunchIsRecorded([]string{`"sh -c 'exit 7'"`}))
	})

	t.Run("empty program does not attribute", func(t *testing.T) {
		ts := newTmuxSession(toTmuxName("empty", ""), "",
			NewMockPtyFactory(t), cmd_test.MockCmdExec{})
		require.False(t, ts.paneLaunchIsRecorded([]string{recordStartCommand(`'true'`)}))
	})
}
