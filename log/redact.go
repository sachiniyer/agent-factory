package log

import (
	"io"
	"regexp"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/credscrub"
)

// credentialRedactingWriter is a last-line defense for agent-factory.log and its
// stderr fallback. URL-producing call sites still redact structurally so
// returned errors and non-log surfaces are safe too.
//
// Two passes, because they cover different things and neither subsumes the
// other. RedactAccessTokenText is key-aware: it knows `access_token` is a
// credential whatever the value looks like. credscrub.Scrub is shape-aware: it
// recognizes a GitHub PAT or a PEM block with no key in sight, which is how a
// credential arrives here in practice — folded into a git stderr, an operator's
// docker run_args, or an echoed Authorization header.
//
// Shape pass FIRST, so the key-aware pass has the last word on its own key.
// The other order rewrote `access_token=REDACTED` into
// `access_token=[redacted-secret]`, because the shape pass sees a credential
// key with a value and cannot know REDACTED is another redactor's marker.
// Either order removes the secret; only this one keeps the documented output.
//
// Until #2884 only the first pass ran, so the bug-report bundle scrubbed eight
// credential shapes this file wrote to disk in cleartext. Sharing the patterns
// with bugreport is what keeps the two from drifting again.
type credentialRedactingWriter struct{ writer io.Writer }

func (w credentialRedactingWriter) Write(p []byte) (int, error) {
	redacted := []byte(RedactCredentials(string(p)))
	n, err := w.writer.Write(redacted)
	if err != nil {
		return 0, err
	}
	if n != len(redacted) {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

// RedactCredentials applies the same credential policy used by every AF log
// sink. Callers use it before applying a transport encoding that would hide the
// value's original structure from the sink. For example, post-worktree hook
// commands pass through this function before %q escapes their shell quotes.
func RedactCredentials(s string) string {
	return redactURLUserinfo(agentproto.RedactAccessTokenText(credscrub.Scrub(s)))
}

// urlUserinfoPassword matches the password half of a URL's userinfo
// (scheme://user:password@host). The shape passes above catch a password that
// looks like a known token; this catches every other one, such as an origin
// URL carrying a plain password that git echoes in a clone failure (#5571).
var urlUserinfoPassword = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^\s/@:'"]*):([^\s/@'"]+)@`)

// redactURLUserinfo replaces a URL's userinfo password with the secret marker
// and keeps the user name, which is not a credential.
func redactURLUserinfo(s string) string {
	return urlUserinfoPassword.ReplaceAllString(s, "${1}:"+credscrub.SecretMarker+"@")
}

func redactedLogSink(writer io.Writer) io.Writer {
	return credentialRedactingWriter{writer: writer}
}

// RedactLines returns a copy of lines with each one passed through
// RedactCredentials; nil stays nil.
func RedactLines(lines []string) []string {
	if lines == nil {
		return nil
	}
	out := make([]string, len(lines))
	for n, line := range lines {
		out[n] = RedactCredentials(line)
	}
	return out
}
