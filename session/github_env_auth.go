package session

import (
	"net/url"
	"os"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// githubCredentialContext parses an HTTPS GitHub clone URL into the credential
// context key git scopes helpers by — `credential.<scheme>://<host>.helper` —
// and whether the host's token comes from the enterprise variables. ok is false
// for a non-https URL or a non-GitHub host. One predicate for "is this GitHub,
// and which token names does it use", shared with the push credential (#5571
// W7.8), so the clone helpers and the push route can never disagree about which
// origins are GitHub.
func githubCredentialContext(cloneURL string) (key string, enterprise, ok bool) {
	u, err := url.Parse(strings.TrimSpace(cloneURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", false, false
	}
	github, enterprise := pushcred.GitHubHost(u.Hostname(), os.Getenv("GH_HOST"))
	if !github {
		return "", false, false
	}
	// Keep a non-default port in the credential scope. Hostname() would broaden
	// https://git.example:8443 to every HTTPS service on git.example.
	return "credential." + u.Scheme + "://" + u.Host + ".helper", enterprise, true
}

// envTokenHelper is the value-free credential helper reading tokenExpression
// when Git asks for a credential: the helper string contains variable NAMES
// only; the shell reads the value at ask time, so neither a docker/ssh argv
// nor .git/config stores it. An empty expansion emits no credential, so Git
// falls through to the next helper exactly as if this one were absent.
func envTokenHelper(tokenExpression string) string {
	return `!f() { token="` + tokenExpression + `"; ` +
		`if [ "$1" = get ] && [ -n "$token" ]; then ` +
		`printf '%s\n' 'username=x-access-token' "password=$token"; fi; }; f`
}

// githubEnvironmentCredential returns a Git config key/value that teaches Git
// to use an allowlisted GitHub token for one exact HTTPS origin.
func githubEnvironmentCredential(cloneURL string) (key, helper string, ok bool) {
	key, enterprise, ok := githubCredentialContext(cloneURL)
	if !ok {
		return "", "", false
	}
	tokenExpression := `${GH_TOKEN:-${GITHUB_TOKEN:-}}`
	if enterprise {
		tokenExpression = `${GH_ENTERPRISE_TOKEN:-${GITHUB_ENTERPRISE_TOKEN:-}}`
	}
	return key, envTokenHelper(tokenExpression), true
}

// hookCloneCredentialVar is the environment variable a provision_cmd clone's
// git credential helper reads (#5571): filled from that step's own stdin into
// the remote command's environment, never from the host's config, argv or a
// file. An af-specific name keeps it out of the GH_TOKEN collision class.
const hookCloneCredentialVar = "AF_CLONE_PUSH_CREDENTIAL"

// hookCloneCredentialPair is the `key=helper` pair a credentialed hook
// provision passes to the clone's git through -c: the same value-free shape as
// the environment helper, reading the provision-time credential af fills from
// the step's stdin. ok is false when the origin is not an HTTPS GitHub one —
// the clone then runs exactly as unlicensed clones do.
func hookCloneCredentialPair(cloneURL string) (string, bool) {
	key, _, ok := githubCredentialContext(cloneURL)
	if !ok {
		return "", false
	}
	return key + "=" + envTokenHelper("$"+hookCloneCredentialVar), true
}

func configuredGitHubHostname(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func gitCloneCommand(cloneURL, destination string, suppressTemplate bool) string {
	command := "git "
	if key, helper, ok := githubEnvironmentCredential(cloneURL); ok {
		command += "-c " + shellQuote(key+"="+helper) + " "
	}
	// --template= copies NO template into the clone's .git: an image's
	// GIT_TEMPLATE_DIR, an init.templateDir config entry, or the image's
	// compiled default template could otherwise write http.sslVerify=false
	// (or hooks) into the clone's own config, where every later fetch and
	// push would inherit it (measured on git 2.43 — the flag wins over the
	// env, #7891 R2). It is emitted ONLY where the clone's environment is
	// untrusted and the operator forwarded no template claim — a
	// credential-carrying docker session without a forwarded
	// GIT_TEMPLATE_DIR. Every other clone keeps master's argv: plain
	// docker sessions trust their image the way master's clone did, the
	// SSH clone reads the operator's own host config, and a forwarded
	// GIT_TEMPLATE_DIR is the operator's claim the flag would silently
	// override (Codex on #7891).
	clone := "clone "
	if suppressTemplate {
		clone = "clone --template= "
	}
	return command + clone + shellQuote(cloneURL) + " " + shellQuote(destination)
}

func gitPersistCredentialCommand(cloneURL, repoPath string) string {
	key, helper, ok := githubEnvironmentCredential(cloneURL)
	if !ok {
		return ""
	}
	return "git -C " + shellQuote(repoPath) + " config --local " + shellQuote(key) + " " + shellQuote(helper)
}
