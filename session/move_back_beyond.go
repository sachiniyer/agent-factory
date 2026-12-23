package session

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/sachiniyer/agent-factory/internal/printsafety"
	"github.com/sachiniyer/agent-factory/move"
)

// MoveBackBeyond is what a sandbox's repository holds outside the session's
// checkout, which a move back does not bring and the sandbox's deletion would
// destroy (#8656). It refuses by layout rather than working out what each
// layout would lose:
//
//   - another worktree's presence refuses: git's own `worktree remove`
//     protects what is in it;
//   - a remote that is not outside the sandbox refuses by its presence, origin
//     included;
//   - the clone's own directory, which always exists, is measured: changed and
//     untracked files and, present on disk, entries git is told to hide changes
//     to. Its ignored files join the checkout's on the one confirmed discard
//     list (WorkspaceFacts.Ignored), by full path;
//   - a commit counts as pushed only on a remote-tracking ref of a network
//     remote, the last state af knows of — no network call checks it; a
//     tracking ref of any other remote, or of one that is gone, is work;
//   - a tag holding such commits is reported with its object, and the side
//     moving it back drops each tag its own repository has at that object (a
//     release tag fetched from origin), so only the sandbox's own refuse.
//
// It is measured with a move back's ignored list (IncludeIgnored), and its
// presence on WorkspaceFacts is the marker that it was: an agent-server that
// predates it leaves it out, which refuses the move rather than reading as
// "nothing there".
type MoveBackBeyond struct {
	// Worktrees are the registered worktrees other than the session's checkout
	// and the clone's own directory.
	Worktrees []BeyondWorktree `json:"worktrees,omitempty"`
	// LocalRemotes are the remotes with a fetch or push URL that is not a
	// network one: a path, file://, a loopback or this host's own name, or a
	// <helper>:: transport. Each refuses by its presence.
	LocalRemotes []BeyondRemote `json:"local_remotes,omitempty"`
	// Clone is what the clone's own directory holds besides ignored files;
	// empty when the session's checkout is that directory.
	Clone BeyondClone `json:"clone"`
	// Commits counts the distinct commits reachable from any ref or HEAD of the
	// session's checkout or the clone — except tags (Tags), the stash and af's
	// move refs — that neither the session's HEAD nor a network remote's
	// tracking refs hold.
	Commits int `json:"commits,omitempty"`
	// Refs are the refs other than the session's branch that hold such
	// commits: a branch by its short name, any other ref in full.
	Refs []string `json:"refs,omitempty"`
	// Tags are the tags that hold commits no network remote holds, each with
	// the object it points at, so the receiving side can tell a tag it has.
	Tags []BeyondRef `json:"tags,omitempty"`
	// NonCommits are the refs, tags included, that point at something other
	// than a commit (a tree or a blob, as `git tag wip $(git write-tree)`
	// saves work), in full with the object: no rev-list weighs them, so each
	// refuses unless the receiving side has it at the same object.
	NonCommits []BeyondRef `json:"non_commits,omitempty"`
	// Submodules are submodules with a non-network remote, or with commits on
	// any ref (stash and branches included) that no network remote holds.
	Submodules []string `json:"submodules,omitempty"`
	// Unreadable names each thing af could not read, so cannot vouch for.
	Unreadable []string `json:"unreadable,omitempty"`
}

// BeyondWorktree is another registered worktree of the sandbox's repository.
type BeyondWorktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	Gone   bool   `json:"gone,omitempty"`
	Locked bool   `json:"locked,omitempty"`
}

// BeyondRemote is a remote inside the sandbox, with the URL that makes it so,
// its user and password removed; empty when that URL could not be parsed.
type BeyondRemote struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// BeyondRef is a ref (a tag by its short name) and the object it points at.
type BeyondRef struct {
	Name   string `json:"name"`
	Object string `json:"object"`
}

// BeyondClone is what the clone's own directory holds that a move back loses
// and no discard covers.
type BeyondClone struct {
	Path string `json:"path,omitempty"`
	// Changed lists its tracked changes and untracked files.
	Changed []string `json:"changed,omitempty"`
	// Hidden lists entries flagged assume-unchanged or skip-worktree whose
	// file is on disk; an absent skip-worktree entry is a sparse exclusion.
	Hidden []string `json:"hidden,omitempty"`
}

// measureMoveBackBeyond measures, from the session's linked checkout, what the
// rest of its repository holds, and returns the clone directory's ignored
// files by full path for the confirmed discard list.
func measureMoveBackBeyond(checkout string) (*MoveBackBeyond, []string) {
	b := &MoveBackBeyond{}
	unreadable := func(what string) { b.Unreadable = append(b.Unreadable, what) }
	if st, err := os.Stat(checkout); checkout == "" || err != nil || !st.IsDir() {
		unreadable("the session's checkout " + checkout)
		return b, nil
	}
	head, err := runWorkspaceGit(checkout, "rev-parse", "--verify", "HEAD")
	if err != nil {
		unreadable("the session's HEAD")
		return b, nil
	}
	sessionHead := strings.TrimSpace(string(head))
	trees, ok := (&repoMeasure{dir: checkout, facts: &WorkspaceFacts{}}).worktrees()
	if !ok {
		unreadable("the repository's worktree list")
		return b, nil
	}
	self := resolvedPath(checkout)
	sessionBranch, main := "", ""
	registered := make([]string, 0, len(trees))
	for i, t := range trees {
		p := resolvedPath(t.path)
		registered = append(registered, p)
		switch {
		case p == self:
			sessionBranch = t.branch
		case i == 0:
			main = t.path // git lists the main worktree, the clone's own directory, first
		default:
			b.Worktrees = append(b.Worktrees, BeyondWorktree{Path: t.path, Branch: t.branch, Gone: t.gone, Locked: t.locked})
		}
	}
	network, local, err := splitRemotes(checkout)
	if err != nil {
		unreadable("the repository's remotes")
		return b, nil
	}
	b.LocalRemotes = local
	var ignored []string
	readFrom := []string{checkout}
	if main != "" {
		b.Clone, ignored = measureClone(main, registered, &b.Unreadable)
		readFrom = append(readFrom, main)
	}
	commits := map[string]bool{}
	for _, dir := range readFrom {
		b.measureRefs(dir, sessionHead, sessionBranch, network, commits)
		b.measureSubmodules(dir)
	}
	b.Commits = len(commits)
	return b, ignored
}

// isNetworkURL reports whether an effective remote URL names a place outside
// the sandbox. A <helper>:: transport, file://, a path (git's rule: a colon
// after the first slash, or none) and a loopback or this host's own name are
// inside it.
func isNetworkURL(u string) bool {
	if _, ok := remoteHelper(u); ok {
		return false
	}
	var host string
	if scheme, _, found := strings.Cut(u, "://"); found {
		switch strings.ToLower(scheme) {
		case "http", "https", "ssh", "git", "git+ssh", "ssh+git", "ftp", "ftps":
		default:
			return false // file://, and any remote helper's own scheme
		}
		parsed, err := url.Parse(u)
		if err != nil {
			return false
		}
		host = parsed.Hostname()
	} else {
		host = scpHost(u)
	}
	return host != "" && !isLocalHost(host)
}

// remoteHelper is the helper of a <helper>::<address> URL, by git's rule:
// URL-scheme characters before the first ::.
func remoteHelper(u string) (string, bool) {
	helper, _, found := strings.Cut(u, "::")
	if !found || helper == "" || strings.IndexFunc(helper, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.')
	}) >= 0 {
		return "", false
	}
	return helper, true
}

// scpHost is the host of git's scp form [user@]host:path, or [user@][host]:path
// for an IPv6 address, or "" when u is a path by git's rule: no colon before
// the first slash.
func scpHost(u string) string {
	rest := u
	if at := strings.Index(rest, "@"); at >= 0 && !strings.ContainsAny(rest[:at], "/:") {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 || !strings.HasPrefix(rest[end+1:], ":") {
			return ""
		}
		return rest[1:end]
	}
	colon, slash := strings.Index(rest, ":"), strings.Index(rest, "/")
	if colon <= 0 || (slash >= 0 && slash < colon) {
		return ""
	}
	return rest[:colon]
}

// isLocalHost reports whether host is this machine: a loopback name or
// address, the unspecified address, or the host's own name.
func isLocalHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	if own, err := os.Hostname(); err == nil {
		own = strings.ToLower(own)
		if h == own || strings.SplitN(own, ".", 2)[0] == h {
			return true
		}
	}
	return false
}

// splitRemotes sorts the repository's remotes, by their effective URLs
// (insteadOf and pushInsteadOf applied): network ones, every fetch and push
// URL outside the sandbox, and the rest.
func splitRemotes(dir string) (network []string, local []BeyondRemote, err error) {
	out, err := runWorkspaceGit(dir, "remote")
	if err != nil {
		return nil, nil, err
	}
	for _, name := range strings.Fields(string(out)) {
		var urls []string
		for _, args := range [][]string{{"remote", "get-url", "--all", name}, {"remote", "get-url", "--push", "--all", name}} {
			got, err := runWorkspaceGit(dir, args...)
			if err != nil {
				return nil, nil, err
			}
			urls = append(urls, strings.Split(strings.TrimSpace(string(got)), "\n")...) // one per line; a URL may hold a space
		}
		if i := slices.IndexFunc(urls, func(u string) bool { return !isNetworkURL(u) }); i >= 0 {
			local = append(local, BeyondRemote{Name: name, URL: withoutUserinfo(urls[i])})
		} else {
			network = append(network, name)
		}
	}
	return network, local, nil
}

// withoutUserinfo is a remote URL with nothing in it that could be a secret,
// so a token never leaves the sandbox: a <helper>:: URL is its helper alone,
// since what follows is the helper's to read (a URL, or ext::'s whole command
// line); a parsed URL loses its user, password, query and fragment; and ""
// when a URL form cannot be parsed.
func withoutUserinfo(u string) string {
	if helper, ok := remoteHelper(u); ok {
		return helper + "::"
	}
	if strings.Contains(u, "://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return ""
		}
		parsed.User = nil
		parsed.RawQuery, parsed.ForceQuery = "", false
		parsed.Fragment, parsed.RawFragment = "", ""
		return parsed.String()
	}
	// A path or the scp form: drop anything up to an @ that comes before the
	// first slash.
	head, _, _ := strings.Cut(u, "/")
	if at := strings.LastIndex(head, "@"); at >= 0 {
		return u[at+1:]
	}
	return u
}

// notPushed is the rev-list tail excluding what the session's HEAD (when
// given) and the network remotes' tracking refs hold.
func notPushed(sessionHead string, network []string) []string {
	args := []string{"--not"}
	if sessionHead != "" {
		args = append(args, sessionHead)
	}
	for _, r := range network {
		// git maintenance's prefetch keeps the same remote's state apart.
		args = append(args, "--remotes="+r+"/*", "--glob=refs/prefetch/remotes/"+r+"/*")
	}
	return args
}

// moveBackRefExcludes are the refs a move back weighs apart from the rest, by
// exact prefix: tags (Tags; first, so [1:] is the rest), the stash (refused
// on its own) and af's own move refs. Remote-tracking refs are not among them: a network remote's own cancel
// out in notPushed, and any other's — a remote that is gone included — is work.
var moveBackRefExcludes = []string{"refs/tags/", "refs/stash", "refs/af-move/"}

// measureRefs adds, as read from the worktree at dir, the commits every ref
// and HEAD holds that neither the session's HEAD nor a network remote holds,
// and names each ref and tag that holds one, and each that points at no
// commit (NonCommits). Its cost does not grow with the
// number of refs: two rev-lists and one for-each-ref, whose peeled tips are
// looked up in the set of unpushed commits — a tip a pushed commit reaches
// has every ancestor reached too. Per-worktree refs (refs/worktree/*, HEAD)
// are why it runs from each directory; the shared ones dedupe by name.
func (b *MoveBackBeyond) measureRefs(dir, sessionHead, sessionBranch string, network []string, commits map[string]bool) {
	fail := func() { b.Unreadable = append(b.Unreadable, "the refs seen from "+dir) }
	revList := func(excludes []string) (map[string]bool, bool) {
		args := []string{"rev-list"}
		for _, ex := range excludes {
			args = append(args, "--exclude="+ex+"*")
		}
		out, err := runWorkspaceGit(dir, append(append(args, "--all"), notPushed(sessionHead, network)...)...)
		if err != nil {
			return nil, false
		}
		set := map[string]bool{}
		for _, c := range strings.Fields(string(out)) {
			set[c] = true
		}
		return set, true
	}
	// Every unpushed commit any weighed ref reaches, tags included, for the
	// lookups; and the count, which leaves tags to Tags.
	held, ok := revList(moveBackRefExcludes[1:])
	if !ok {
		fail()
		return
	}
	counted, ok := revList(moveBackRefExcludes)
	if !ok {
		fail()
		return
	}
	for c := range counted {
		commits[c] = true
	}
	// Tab-separated: a ref name cannot hold one. The peeled fields are empty
	// unless the ref is an annotated tag, so only newlines are trimmed.
	refs, err := runWorkspaceGit(dir, "for-each-ref", "--format=%(refname)%09%(objectname)%09%(objecttype)%09%(*objectname)%09%(*objecttype)")
	if err != nil {
		fail()
		return
	}
	for _, line := range strings.Split(strings.TrimRight(string(refs), "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			continue
		}
		ref, object, tip, kind := f[0], f[1], f[1], f[2]
		if f[3] != "" {
			tip, kind = f[3], f[4] // an annotated tag, peeled once
		}
		if slices.ContainsFunc(moveBackRefExcludes[1:], func(ex string) bool { return strings.HasPrefix(ref, ex) }) {
			continue
		}
		if kind != "commit" {
			// A tree or a blob (or a tag of a tag): no rev-list lists it, so
			// nothing says a remote has it.
			if !slices.ContainsFunc(b.NonCommits, func(r BeyondRef) bool { return r.Name == ref }) {
				b.NonCommits = append(b.NonCommits, BeyondRef{Name: ref, Object: object})
			}
			continue
		}
		if !held[tip] || ref == "refs/heads/"+sessionBranch {
			continue
		}
		if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
			if !slices.ContainsFunc(b.Tags, func(t BeyondRef) bool { return t.Name == tag }) {
				b.Tags = append(b.Tags, BeyondRef{Name: tag, Object: object})
			}
			continue
		}
		if name := strings.TrimPrefix(ref, "refs/heads/"); !slices.Contains(b.Refs, name) {
			b.Refs = append(b.Refs, name)
		}
	}
}

// DropKnownRefs removes from f's sandbox tags and non-commit refs each one the
// repository at repo has under the same name at the same object: a tag
// fetched from the same place on both sides, a release tag on no remote
// branch, loses nothing with the sandbox. One that repo lacks, or has
// elsewhere, stays and refuses; so does every one when repo's refs cannot be
// read. One git process, however many refs.
func DropKnownRefs(f *WorkspaceFacts, repo string) {
	if f.Beyond == nil || len(f.Beyond.Tags)+len(f.Beyond.NonCommits) == 0 {
		return
	}
	out, err := runWorkspaceGit(repo, "for-each-ref", "--format=%(refname)%09%(objectname)")
	if err != nil {
		return
	}
	here := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if ref, object, ok := strings.Cut(line, "\t"); ok {
			here[ref] = object
		}
	}
	known := func(ref string) func(BeyondRef) bool {
		return func(r BeyondRef) bool { return here[ref+r.Name] == r.Object }
	}
	f.Beyond.Tags = slices.DeleteFunc(slices.Clone(f.Beyond.Tags), known("refs/tags/"))
	f.Beyond.NonCommits = slices.DeleteFunc(slices.Clone(f.Beyond.NonCommits), known(""))
}

// measureClone reads what the clone's own directory at dir holds, and its
// ignored files by full path. An entry that is a registered worktree is that
// worktree's and skipped; an ignored directory --directory folded around one
// is listed file by file instead.
func measureClone(dir string, registered []string, unreadable *[]string) (BeyondClone, []string) {
	c := BeyondClone{Path: dir}
	root := resolvedPath(dir)
	abs := func(rel string) string { return filepath.Join(root, strings.TrimSuffix(rel, "/")) }
	isWorktree := func(rel string) bool { return slices.Contains(registered, abs(rel)) && abs(rel) != root }
	holdsWorktree := func(rel string) bool {
		a := abs(rel) + string(filepath.Separator)
		return slices.ContainsFunc(registered, func(r string) bool { return strings.HasPrefix(r, a) })
	}
	fail := func() { *unreadable = append(*unreadable, "the clone's directory "+dir) }
	if out, err := runWorkspaceGit(dir, "status", "--porcelain", "-z", "--untracked-files=all"); err != nil {
		fail()
	} else {
		c.Changed = porcelainPaths(string(out), isWorktree)
	}
	listed, err := move.IgnoredPaths(context.Background(), dir)
	if err != nil {
		fail()
	}
	var ignored []string
	for _, p := range listed {
		switch {
		case isWorktree(p):
		case holdsWorktree(p):
			out, err := runWorkspaceGit(dir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--", p)
			if err != nil {
				fail()
				continue
			}
			for _, q := range strings.Split(string(out), "\x00") {
				if q != "" && !isWorktree(q) {
					ignored = append(ignored, filepath.Join(dir, q))
				}
			}
		default:
			full := filepath.Join(dir, p)
			if strings.HasSuffix(p, "/") {
				full += "/" // a wholly ignored directory, as the checkout's list shows one
			}
			ignored = append(ignored, full)
		}
	}
	if out, err := runWorkspaceGit(dir, "ls-files", "-v", "-z"); err != nil {
		fail()
	} else {
		for _, rec := range strings.Split(string(out), "\x00") {
			if len(rec) < 3 || !(rec[0] >= 'a' && rec[0] <= 'z' || rec[0] == 'S') {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, rec[2:])); err == nil {
				c.Hidden = append(c.Hidden, rec[2:])
			}
		}
	}
	return c, ignored
}

// porcelainPaths reads `git status --porcelain -z`: "XY path", and for a rename
// or copy the original path as the next field, which is not listed again.
func porcelainPaths(out string, skip func(string) bool) []string {
	var paths []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		if f[0] == 'R' || f[0] == 'C' {
			i++ // the original path
		}
		if p := f[3:]; !skip(p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// measureSubmodules notes each initialized submodule of the worktree at dir
// that has a non-network remote, or commits on any of its refs (branches and
// stash included, all deleted with the sandbox) no network remote holds. A
// submodule af cannot read reads as unreadable, never as pushed.
func (b *MoveBackBeyond) measureSubmodules(dir string) {
	out, err := runWorkspaceGit(dir, "submodule", "foreach", "--quiet", "--recursive", `printf '%s\t%s\n' "$toplevel/$sm_path" "$displaypath"`)
	if err != nil {
		b.Unreadable = append(b.Unreadable, "the submodules of "+dir)
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, display, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		name := dir + ": " + display
		network, local, err := splitRemotes(path)
		if err != nil {
			b.Unreadable = append(b.Unreadable, "the submodule "+name)
			continue
		}
		if len(local) > 0 {
			b.Submodules = append(b.Submodules, fmt.Sprintf("%s (its remote %s is inside the sandbox)", name, local[0].Name))
			continue
		}
		// Every ref: a network remote's tracking refs cancel out in notPushed,
		// and any other's is work. Tags count too: see the limit in the docs.
		held, err := runWorkspaceGit(path, append([]string{"rev-list", "-n1", "--all"}, notPushed("", network)...)...)
		if err != nil {
			b.Unreadable = append(b.Unreadable, "the submodule "+name)
			continue
		}
		if strings.TrimSpace(string(held)) != "" {
			b.Submodules = append(b.Submodules, name)
			continue
		}
		// A ref at a tree or a blob, which no rev-list weighs. Like a tag, it
		// is not compared with this side here: see the limit in the docs.
		refs, err := runWorkspaceGit(path, "for-each-ref", "--format=%(refname)%09%(objecttype)%09%(*objecttype)")
		if err != nil {
			b.Unreadable = append(b.Unreadable, "the submodule "+name)
			continue
		}
		for _, line := range strings.Split(strings.TrimRight(string(refs), "\n"), "\n") {
			f := strings.Split(line, "\t")
			if len(f) == 3 && f[1] != "commit" && f[2] != "commit" {
				b.Submodules = append(b.Submodules, fmt.Sprintf("%s (its ref %s points at a tree or a blob, not a commit)", name, f[0]))
				break
			}
		}
	}
}

// resolvedPath is path with its symlinks resolved, or cleaned when it cannot be.
func resolvedPath(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// moveSafeName renders a sandbox-chosen name for a terminal, a log or a reply:
// as it is when every rune prints, else quoted with the rest escaped, so a
// name with a newline or a control character reads as what it is rather than
// as another name.
func moveSafeName(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		s = strconv.QuoteToASCII(s)
	}
	if r := []rune(s); len(r) > printsafety.FieldCap {
		return string(r[:printsafety.FieldCap]) + "…"
	}
	return s
}

// moveBackBeyondRefusals is why what b names refuses a move back.
func moveBackBeyondRefusals(b *MoveBackBeyond) []string {
	if b == nil {
		return []string{"the sandbox's af cannot say what it holds outside the session's checkout, which the move would delete; upgrade the sandbox's af and move again"}
	}
	var why []string
	if len(b.Unreadable) > 0 {
		why = append(why, fmt.Sprintf("af could not read %s in the sandbox, so it cannot say what the move would delete there", MoveSafeList(b.Unreadable)))
	}
	for _, w := range b.Worktrees {
		at := moveSafeName(w.Path)
		if w.Branch != "" {
			at += " (on " + moveSafeName(w.Branch) + ")"
		} else {
			at += " (detached)"
		}
		switch {
		case w.Gone:
			why = append(why, fmt.Sprintf("the sandbox has a worktree registered at %s whose directory is gone; run git worktree prune there", at))
		case w.Locked:
			why = append(why, fmt.Sprintf("the sandbox has another worktree at %s, locked; commit and push what you need from it, then git worktree unlock and git worktree remove it", at))
		default:
			why = append(why, fmt.Sprintf("the sandbox has another worktree at %s; commit and push what you need from it, then remove it with git worktree remove", at))
		}
	}
	for _, r := range b.LocalRemotes {
		at := ""
		if r.URL != "" {
			at = " (" + moveSafeName(r.URL) + ")"
		}
		why = append(why, fmt.Sprintf("the sandbox's remote %s%s is not outside the sandbox, so what is pushed there is deleted with it; remove the remote, or push its branches somewhere outside the sandbox", moveSafeName(r.Name), at))
	}
	var held []string
	if len(b.Clone.Changed) > 0 {
		held = append(held, "changed or untracked files: "+MoveSafeList(b.Clone.Changed))
	}
	if len(b.Clone.Hidden) > 0 {
		held = append(held, "files flagged assume-unchanged or skip-worktree: "+MoveSafeList(b.Clone.Hidden))
	}
	if len(held) > 0 {
		why = append(why, fmt.Sprintf("the clone's own directory %s holds %s, which do not move and would be deleted; deal with them there first",
			moveSafeName(b.Clone.Path), strings.Join(held, "; ")))
	}
	if b.Commits > 0 || len(b.Refs) > 0 {
		where := ""
		if len(b.Refs) > 0 {
			where = ", on " + MoveSafeList(b.Refs)
		}
		why = append(why, fmt.Sprintf("the sandbox holds %d commit(s) neither on the session's branch nor pushed to a remote outside the sandbox%s; push them first", b.Commits, where))
	}
	if len(b.Tags) > 0 {
		names := make([]string, 0, len(b.Tags))
		for _, t := range b.Tags {
			names = append(names, t.Name)
		}
		why = append(why, fmt.Sprintf("the sandbox's tag(s) %s hold commits no remote outside the sandbox has, and this repository has no such tag at the same object; run git fetch --tags here if it is a published tag, otherwise push it or delete it in the sandbox", MoveSafeList(names)))
	}
	if len(b.NonCommits) > 0 {
		names := make([]string, 0, len(b.NonCommits))
		for _, r := range b.NonCommits {
			names = append(names, r.Name)
		}
		why = append(why, fmt.Sprintf("the sandbox's ref(s) %s point at a tree or a blob, not a commit, so af cannot tell whether a remote outside the sandbox has it, and this repository has no such ref at the same object; turn it into a commit and push it, or delete the ref in the sandbox", MoveSafeList(names)))
	}
	if len(b.Submodules) > 0 {
		why = append(why, fmt.Sprintf("submodule(s) %s hold commits no remote outside the sandbox has, which do not move; push them first, or, if a commit is only on a tag, delete the tag in the sandbox's submodule", MoveSafeList(b.Submodules)))
	}
	return why
}
