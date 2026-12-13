package session

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"mvdan.cc/sh/v3/syntax"
)

// caseInsideCmdSubst names every case statement nested inside a $(...) in
// script. bash 3.2, which is macOS's /bin/sh, does not parse a command
// substitution properly. It counts parentheses, so the first unparenthesized
// ")" of a case pattern ends the substitution early. The rest of the body is
// then read as literal text. The seed probe's symref scan had exactly that
// shape, so on macOS its $(...) was never empty and every plain clone was
// declined as SYMREF (#8444). Linux's sh (dash) and bash 4+ parse it
// correctly, which is why only the macOS leg failed.
func caseInsideCmdSubst(t *testing.T, script string) []string {
	t.Helper()
	f, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(script), "")
	require.NoError(t, err, "the script must parse as POSIX sh")
	var found []string
	syntax.Walk(f, func(n syntax.Node) bool {
		cs, ok := n.(*syntax.CmdSubst)
		if !ok {
			return true
		}
		syntax.Walk(cs, func(inner syntax.Node) bool {
			if cc, ok := inner.(*syntax.CaseClause); ok {
				found = append(found, fmt.Sprintf("case at %s inside the $(...) at %s", cc.Pos(), cs.Pos()))
			}
			return true
		})
		return false
	})
	return found
}

// Every script af runs on a seed host must survive bash 3.2 as /bin/sh: no
// case statement may sit inside a $(...). Put the case in a function and call
// the function from the substitution. This test runs on any platform. It
// fails on the pre-#8444 probe, whose inline symref scan made every macOS
// adoption of a plain clone decline as SYMREF.
func TestWorkspaceSeedScriptsHaveNoCaseInsideCommandSubstitution(t *testing.T) {
	const url = "https://github.com/acme/widgets.git"
	root := `"$HOME/.af-sessions"`
	for name, script := range map[string]string{
		"decline probe":  workspaceSeedDeclineProbe,
		"check":          workspaceSeedCheckScript("/s", url, root),
		"adopt (create)": workspaceSeedAdoptScript("/s", "sess/branch", "", url, "", root),
		"adopt (restore)": workspaceSeedAdoptScript("/s", "sess/branch", "sess/branch", url,
			"git config --local credential.helper x", root),
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, caseInsideCmdSubst(t, script),
				"bash 3.2 (macOS /bin/sh) would end these command substitutions early")
		})
	}
}

// The detector must see the exact pre-#8444 shape. Without this, a parser
// change that hid nested case clauses would turn the guard above into a
// vacuous pass.
func TestCaseInsideCmdSubstCatchesThePre8444SymrefScan(t *testing.T) {
	pre := `if [ -n "$(find "$cdir/refs" -type f 2>/dev/null | while read -r rf; do
    IFS= read -r first < "$rf" 2>/dev/null || continue
    case "$first" in ref:\ *) ;; *) continue ;; esac
  done)" ]; then echo SYMREF; fi
`
	require.Len(t, caseInsideCmdSubst(t, pre), 1)
	fixed := `scan() { case "$1" in ref:\ *) echo y ;; esac; }
if [ -n "$(scan "$x")" ]; then echo SYMREF; fi
`
	require.Empty(t, caseInsideCmdSubst(t, fixed))
}
