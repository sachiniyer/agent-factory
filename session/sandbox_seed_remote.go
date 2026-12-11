package session

// Remote-URL identity for workspace_seed adoption: the verdict that a seed's
// origin names the same repository af would have cloned. Scheme, user-info
// and transport spelling are not the identity — host and path are — and how
// much of the path folds depends on whether it is a hosted repository
// identifier or a literal filesystem path. Split out of sandbox_seed.go
// (#1145 file-length limit); the adopt/check scripts and their verdicts stay
// there.

import (
	"net/url"
	"path/filepath"
	"strings"
)

// sameGitRemoteURL reports whether two remote URLs name the same repository
// after normalization — scheme and user-info dropped (the ssh and https
// spellings of one GitHub repo are the same repo), scp-style (host:path) and
// bare local paths covered. For HOSTED spellings the host always folds
// (DNS is case-insensitive); the PATH folds case and the ".git" suffix only
// on services known to name repositories case-insensitively — on a generic
// HTTP or SSH remote the path is a literal filesystem path where
// "/ORIGIN.git" and "/origin.git" are different repositories, and folding
// them would authorize adopting the wrong checkout (Codex #8262). A generic
// SSH remote also keeps home-relative and absolute paths distinct:
// "git@host:repo.git" invokes upload-pack 'repo.git' (the user's home)
// while "ssh://git@host/repo.git" invokes '/repo.git' — same normalized
// host+path, different repositories. For a filesystem path nothing folds
// either — /srv/repo and /srv/repo.git can be two repositories. Two URLs
// that normalize to nothing never match: an unclassifiable answer cannot
// authorize adopting a checkout.
func sameGitRemoteURL(a, b string) bool {
	na, nb := normalizeGitRemoteURL(a), normalizeGitRemoteURL(b)
	return na != "" && na == nb
}

// normalizeGitRemoteURL reduces a git remote URL to a comparable "host/path"
// identity, or "" for an input it cannot classify.
func normalizeGitRemoteURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	if strings.Contains(u, "://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return ""
		}
		if parsed.Scheme == "file" {
			// file:///path/to/repo.git — the path IS the identity, ".git"
			// included: it distinguishes one checkout from its neighbour.
			return fileRemoteIdentity(parsed.Path)
		}
		if parsed.Host == "" {
			return ""
		}
		return hostRepoIdentity(parsed.Host, parsed.User.Username(), parsed.Path, sshHomeRelativePath(parsed.Scheme, parsed.Path))
	}
	// scp form [user@]host:path — no "/" may precede the ":", or it is a bare
	// path like /repo.git or ./x:y that a colon test would misread as a host.
	if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") {
		host, user := u[:i], ""
		if at := strings.LastIndex(host, "@"); at >= 0 {
			user, host = host[:at], host[at+1:]
		}
		// scp paths without a leading "/" are relative to the remote user's
		// home — a different repository than the same path spelled absolute.
		return hostRepoIdentity(host, user, u[i+1:], !strings.HasPrefix(u[i+1:], "/"))
	}
	// A bare local path is the same identity class as file://.
	return fileRemoteIdentity(u)
}

// sshHomeRelativePath reports whether an ssh-family URL's path lands in a
// remote home directory — the "~/x" and "~user/x" spellings — rather than
// naming an absolute server path. Only the ssh family has home-relative
// spellings; https:// and git:// serve literal URL paths.
func sshHomeRelativePath(scheme, path string) bool {
	switch scheme {
	case "ssh", "git+ssh", "ssh+git":
	default:
		return false
	}
	return strings.HasPrefix(strings.TrimPrefix(path, "/"), "~")
}

// caseInsensitiveRepoHosts are the hosted services whose repository
// identifiers are case-insensitive and where "repo" names "repo.git" — the
// path is an identifier there, not a filesystem path. Every other remote's
// path is literal: only its trailing slashes fold.
var caseInsensitiveRepoHosts = []string{
	"github.com", "www.github.com",
	"gitlab.com", "www.gitlab.com",
	"bitbucket.org", "www.bitbucket.org",
}

// hostRepoIdentity reduces a hosted remote to "host/path". Host case always
// folds — DNS is case-insensitive. The path is folded case-insensitively and
// stripped of its ".git" suffix only on caseInsensitiveRepoHosts; a generic
// HTTP or SSH remote serves literal filesystem paths, where case and ".git"
// distinguish different repositories and folding them would authorize
// adopting the wrong checkout. On a generic remote, `relative` splits
// home-relative spellings (scp "host:repo", ssh "//host/~/repo") from
// absolute paths — "host//repo" — so the two spellings can never compare
// equal where they name different server directories. Home-relative
// identity keeps the effective home OWNER — "host/~user/repo" — because
// "alice@h:repo" and "bob@h:repo" are different repositories under
// different homes; the distinction does not exist on a hosted service
// (the path is a slug there, not a filesystem path) and is ignored.
func hostRepoIdentity(host, user, path string, relative bool) string {
	h := strings.ToLower(host)
	if h == "" {
		return ""
	}
	p := strings.TrimLeft(path, "/")
	for _, known := range caseInsensitiveRepoHosts {
		if h == known {
			return h + "/" + strings.ToLower(trimRemoteSuffixes(p))
		}
	}
	if relative {
		// The spellings of the caller's OWN home fold: "~/x" and "./x"
		// resolve to the same directory the bare scp path lands in — the
		// login user's home, so `user` stays the owner. "~u/x" names u's
		// home whoever connects: u overrides `user` as the owner.
		owner := user
		p = strings.TrimPrefix(p, "./")
		if strings.HasPrefix(p, "~/") {
			p = p[2:]
		} else if strings.HasPrefix(p, "~") {
			owner, p, _ = strings.Cut(p[1:], "/")
		}
		return h + "/~" + owner + "/" + strings.TrimRight(p, "/")
	}
	return h + "//" + strings.TrimRight(p, "/")
}

// fileRemoteIdentity is the normalized identity of a filesystem remote path:
// trailing slashes fold, but ".git" stays — on a filesystem it is part of
// which repository the path names, not a cosmetic suffix. A path that
// resolves through symlinks takes its target's identity — /var and
// /private/var spell the same directory, and a clone URL written through a
// linked component names the same repository the seed recorded. Best effort:
// a path that cannot be resolved keeps its raw identity, so a missing path
// never matches a sibling it merely spells similarly.
func fileRemoteIdentity(path string) string {
	p := strings.TrimRight(path, "/")
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return "file:" + p
}

// trimRemoteSuffixes drops the spellings that do not change which repository
// a HOSTED URL names: trailing slashes and a terminal ".git". Filesystem
// paths go through fileRemoteIdentity instead — there the suffix means a
// different directory.
func trimRemoteSuffixes(path string) string {
	for {
		t := strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
		if t == path {
			return path
		}
		path = t
	}
}
