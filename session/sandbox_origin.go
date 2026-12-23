package session

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// originBranchContinuedMarker is what the continue step prints when it made the
// session branch from origin's.
const originBranchContinuedMarker = "af-continued-origin-branch"

// continueOriginBranch is the off-box half of #5571 W8.7. A fresh clone holds
// a session branch that already exists on origin only as origin/<branch>; when
// that ref carries work origin's default branch does not contain, make the
// local branch from it, so the agent-server's `git worktree add` continues the
// work instead of starting a same-named branch from origin HEAD. A merged
// leftover (already in origin/HEAD, or squash-merged so merging it would not
// change origin/HEAD's tree) is left alone, and the session starts from the
// default branch as before. A fresh clone's tracking refs are current, so no
// ls-remote is needed here. This is the same rule as the local
// git.GitWorktree.originBranchToContinue; it runs here, in a step the daemon
// drives, so the daemon knows the outcome and the create can report it.
//
// Best-effort: on any failure the in-sandbox Setup applies the same rule
// itself, so only the create's notice is lost.
func (w *sandboxWorkspace) continueOriginBranch(timeout time.Duration) {
	branch := strings.TrimSpace(w.spec.Branch)
	if branch == "" {
		return
	}
	// Nothing to continue exits 0; a git branch that fails exits non-zero and
	// is logged below.
	script := fmt.Sprintf("tip=$( %s ) || exit 1; if [ -n \"$tip\" ]; then git -C %s branch -- %s \"$tip\" && echo %s; fi",
		originBranchToContinueScript("git -C "+shellQuote(w.WorkspacePath()), branch),
		shellQuote(w.WorkspacePath()), shellQuote(branch), originBranchContinuedMarker)
	out, err := w.shell.Run(timeout, script, nil, true)
	if err != nil {
		log.WarningLog.Printf("sandbox provision: checking origin/%s to continue failed (the agent-server checks again): %s: %v",
			branch, strings.TrimSpace(string(out)), err)
		return
	}
	w.continuedOriginBranch = strings.Contains(string(out), originBranchContinuedMarker)
}

// originBranchToContinueScript is the W8.7 rule as one shell command, shared
// by the clone path above and the workspace_seed adopt (sandbox_seed.go): it
// prints the commit of origin/<branch> when that branch holds work
// origin/HEAD does not contain, and nothing for an absent branch or a merged
// leftover (already in origin/HEAD, or squash-merged so merging it would not
// change origin/HEAD's tree). It runs in a subshell, so its exits never end
// the caller's script, and it is safe under the adopt script's set -e. git is the invocation to use, e.g. "git -C <dir>".
func originBranchToContinueScript(git, branch string) string {
	return fmt.Sprintf("("+
		"tip=$(%[1]s rev-parse -q --verify %[2]s) || exit 0; "+
		"rc=0; %[1]s merge-base --is-ancestor \"$tip\" refs/remotes/origin/HEAD || rc=$?; "+
		"[ \"$rc\" -eq 1 ] || exit 0; "+
		"mt=$(%[1]s merge-tree --write-tree refs/remotes/origin/HEAD \"$tip\" 2>/dev/null) && "+
		"[ \"${mt%%%%[!0-9a-f]*}\" = \"$(%[1]s rev-parse 'refs/remotes/origin/HEAD^{tree}')\" ] && exit 0; "+
		"echo \"$tip\")",
		git, shellQuote("refs/remotes/origin/"+branch+"^{commit}"))
}

// unreachableOriginHint names what a remote host cannot reach in the daemon
// checkout's origin, for a clone that already failed (#5571 W2.12, LG-20). It
// is added only after a real failure, so a path that also exists on the host
// (a shared mount) or an alias the host also defines keeps working. "" when the
// URL shows nothing the host is likely unable to resolve.
func unreachableOriginHint(cloneURL string) string {
	u := strings.TrimSpace(cloneURL)
	pathHint := fmt.Sprintf("origin %q is a path on the daemon's machine, which the remote host cannot read; "+
		"point origin at a URL the host can reach (https or ssh)", u)
	host := ""
	switch {
	case strings.HasPrefix(u, "file://"), strings.HasPrefix(u, "/"), strings.HasPrefix(u, "."), strings.HasPrefix(u, "~"):
		return pathHint
	case strings.Contains(u, "://"):
		rest := u[strings.Index(u, "://")+3:]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			rest = rest[:i]
		}
		host = rest
	default:
		// git's scp form, [user@]host:path, has a colon before any slash;
		// anything else is a local path.
		colon, slash := strings.IndexByte(u, ':'), strings.IndexByte(u, '/')
		if colon < 0 || (slash >= 0 && slash < colon) {
			return pathHint
		}
		host = u[:colon]
	}
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	if end := strings.IndexByte(host, ']'); strings.HasPrefix(host, "[") && end > 0 {
		host = host[1:end] // [IPv6]:port
	} else if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i] // host:port
	}
	switch {
	case host == "localhost" || strings.HasPrefix(host, "127.") || host == "::1":
		return fmt.Sprintf("origin's host %q is a loopback name: on the remote host it names that host, not the daemon's machine", host)
	case host != "" && !strings.Contains(host, ".") && !strings.Contains(host, ":"):
		return fmt.Sprintf("origin's host %q has no domain, so it may be an ssh_config alias on the daemon's machine; "+
			"the remote host resolves it with its own ssh config — use the real host name in origin, or define the alias on the host", host)
	}
	return ""
}
