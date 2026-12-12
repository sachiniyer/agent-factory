// Package remoteenv resolves the operator-chosen environment variables af
// injects into off-box sessions (#8236): the `[remote_env]` global config
// table and the additive `remote_env` leaf of a `[hosts.<name>]` entry.
//
// The contract this package exists to hold, stated once:
//
//   - NAMES come from configuration. They are exact POSIX environment names,
//     never globs, and they are everything any durable or rendered surface may
//     carry: the instance row, `af sessions get`, `af doctor`, logs and
//     errors.
//   - VALUES come from exactly two sources, resolved by exact name at
//     provisioning time: the daemon's own process environment, or the operator
//     env file — a regular file owned by the daemon's user that no other user
//     can read (a symlink or a group/world-readable file is refused outright).
//   - A value never appears on any command line, log line, error string, `af
//     debug` output, bug report, or API/JSON response. Delivery happens over
//     ssh stdin into a 0600 file in the session's remote directory, through
//     the docker client's environment for a bare `-e NAME`, or in the hook
//     launch_cmd's environment — never in argv.
//
// Because the display form and the value form must never be confused, the
// package keeps them in different types: Entry carries name+source (the only
// thing a row may report), and Var adds the Value — tagged `json:"-"` so even
// an accidental serialization cannot publish it.
package remoteenv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// Source records which operator-owned supply resolved an injected variable's
// value. It is part of the display contract (property: surfaces report the
// name AND its source), so its spellings are load-bearing.
type Source string

const (
	// SourceEnvironment means the value came from the daemon's own process
	// environment, looked up by exact name.
	SourceEnvironment Source = "environment"
	// SourceFile means the value came from a `KEY=value` line of the operator
	// env file named by remote_env.file.
	SourceFile Source = "file"
)

// Entry is the display record for one injected variable: its name and which
// source supplied the value. It carries no value by construction — this is
// the only form of a resolved variable that may reach a session row, a log
// line, an error, or an API/JSON response.
type Entry struct {
	Name   string `json:"name"`
	Source Source `json:"source"`
}

// Var is one resolved injected variable: the value plus the Entry every
// durable or rendered surface is allowed to see. Value carries `json:"-"`
// so a Var can never be serialized into a response; consumers that need the
// display form copy Entry out via Entries.
type Var struct {
	Entry
	Value string `json:"-"`
}

// MergeNames validates and unions the global remote_env.names list with a
// per-host additive list, returning the sorted effective set. Exact POSIX
// names only — the same admission rule session_env_passthrough has always
// enforced (NormalizeExtraNames deliberately never echoes a rejected element,
// which could be a mistakenly pasted NAME=value).
func MergeNames(global, perHost []string) ([]string, error) {
	return sessionenv.NormalizeExtraNames(append(
		append([]string(nil), global...), perHost...))
}

// DeniedName reports whether name is one af reserves for its own machinery —
// the pane-boundary session markers (TMUX, TMUX_PANE, and every AF_* /
// AGENT_FACTORY_* name af or tmux stamps into a session environment:
// AF_SESSION, AF_HOME, AF_TOKEN_REF, AF_DAEMON_URL, …) and af's
// in-container shell scratch space (_af*/__af* — the docker provisioning
// wall's fd-frame loader owns _af_n/_af_l/_af_v/_af_p, the XDG redirect
// mints __af_g, and _af is its argv0). An injected collision would either
// falsify session identity or be exported then overwritten mid-parse by
// the loader's own reads, so the create refuses it by name rather than
// deliver a lie.
func DeniedName(name string) bool {
	if name == "TMUX" || name == "TMUX_PANE" {
		return true
	}
	if strings.HasPrefix(name, "_af") || strings.HasPrefix(name, "__af") {
		return true
	}
	return strings.HasPrefix(name, "AF_") || strings.HasPrefix(name, "AGENT_FACTORY_")
}

// dockerClientSelectorNames are the variables the DOCKER CLIENT itself reads
// for engine, context, API-version, platform and config selection — the
// documented docker CLI environment. They are denied on backend=docker for
// one structural reason: the `docker run` env block is both the CLI's own
// selection env AND the lookup the bare `-e NAME` args resolve through, so
// an injected value cannot reach the container without first steering which
// engine creates it — and provision validates and pins one engine. On every
// other backend the same names are ordinary remote-side values.
var dockerClientSelectorNames = map[string]bool{
	"DOCKER_HOST":             true, // engine endpoint
	"DOCKER_CONTEXT":          true, // overrides DOCKER_HOST and the default context
	"DOCKER_TLS":              true, // enables TLS for the client connection
	"DOCKER_TLS_VERIFY":       true, // TLS on/off for the client connection
	"DOCKER_CERT_PATH":        true, // TLS material directory
	"DOCKER_API_VERSION":      true, // pins the negotiated API version
	"DOCKER_CONFIG":           true, // the client config directory itself
	"DOCKER_DEFAULT_PLATFORM": true, // platform the CLI requests for run/pull
}

// dockerClientSteerNames are the non-DOCKER_* variables the docker client
// PROCESS still reads: HOME locates ~/.docker/config.json, PATH finds its
// docker-credential-* helpers and cli plugins, SSH_AUTH_SOCK/SSH_AGENT_PID
// authenticate an ssh:// engine transport, the *_PROXY family routes tcp
// engine traffic, SSL_CERT_FILE/SSL_CERT_DIR verify its TLS, TMPDIR places
// its temp files, and the LD_* family injects code into the client itself.
// They carry the same structural risk the selector list denies — the `docker
// run` env block is the client env before it is the -e lookup, so an injected
// value cannot reach the container without first steering the client that
// creates it (#8236 credential review). On every other backend the same
// names are ordinary remote-side values.
var dockerClientSteerNames = map[string]bool{
	"HOME":            true, // ~/.docker/config.json — registry auth and context store
	"PATH":            true, // docker-credential-* helpers, docker-cli-plugin-* discovery
	"TMPDIR":          true, // client temp files (context tars, credential helper exec)
	"SSH_AUTH_SOCK":   true, // ssh:// engine transport auth
	"SSH_AGENT_PID":   true, // ssh:// engine transport auth
	"HTTP_PROXY":      true, // tcp engine API traffic
	"HTTPS_PROXY":     true, // tcp engine API traffic
	"ALL_PROXY":       true, // tcp engine API traffic
	"NO_PROXY":        true, // proxy bypass list for engine traffic
	"FTP_PROXY":       true, // tcp engine API traffic
	"http_proxy":      true, // Go's transport reads the lowercase forms too
	"https_proxy":     true,
	"all_proxy":       true,
	"no_proxy":        true,
	"ftp_proxy":       true,
	"SSL_CERT_FILE":   true, // TLS verification of a tcp engine endpoint
	"SSL_CERT_DIR":    true,
	"LD_PRELOAD":      true, // code injection into the client process
	"LD_LIBRARY_PATH": true,
	"LD_AUDIT":        true,
}

// DockerSelectorDenial explains why name may not be injected on
// backend=docker — "" when it may.
func DockerSelectorDenial(name string) string {
	if dockerClientSelectorNames[name] {
		return "af's own docker client reads it for engine/context selection — injected into the `docker run` env it steers which engine creates the container, not just what the container sees; rename it"
	}
	if dockerClientSteerNames[name] {
		return "af's own docker client reads it for host-side operation — injected into the `docker run` env it steers the client that creates the container (credential helpers, ssh transport, proxying, TLS, or the process itself), not just what the container sees; set it in the image or docker.run_args instead"
	}
	return ""
}

// DangerousInjectedNames are names that stay DELIVERABLE — the operator
// decides — but whose injection hands repository code a lever worth a
// doctor warning (#8236 credential review): credentials the container
// inherits wholesale, or names that steer where code and config load from.
// Doctor warns; a create does not refuse, because each is also a
// legitimate remote-side value on a trusted host. A name docker denies
// outright (the steer list above) stays dangerous here too — the docker
// refusal fires first on that backend.
var DangerousInjectedNames = map[string]string{
	"GH_TOKEN":      "GitHub credential — the container's git/gh inherit it wholesale",
	"HOME":          "redirects credential and config lookup for everything in the session",
	"PATH":          "chooses which binaries resolve — repository code can shadow af's and the agent's commands",
	"LD_PRELOAD":    "loads code into every process in the session",
	"SSH_AUTH_SOCK": "points ssh at an agent socket — a repo-reachable path lets repository code sign with the operator's keys",
	"TMUX_TMPDIR":   "relocates the tmux socket directory — a repo-reachable path can offer a forged server",
}

// Resolve turns an effective name list into valued variables: each name is
// satisfied from the process environment first (SourceEnvironment), then
// from envFilePath when one is configured (SourceFile). A name found in
// neither source is a create-time error naming every missing name — never
// any value, and never the file's contents. The file is checked and read
// only when it is configured; a name list alone never touches the disk.
func Resolve(names []string, envFilePath string, environ []string) ([]Var, error) {
	if len(names) == 0 {
		return nil, nil
	}
	var fileValues map[string]string
	if path := strings.TrimSpace(envFilePath); path != "" {
		values, err := ReadEnvFile(path)
		if err != nil {
			return nil, err
		}
		fileValues = values
	}
	envValues := make(map[string]string, len(environ))
	for _, entry := range environ {
		if name, value, ok := strings.Cut(entry, "="); ok {
			envValues[name] = value
		}
	}
	vars := make([]Var, 0, len(names))
	var missing []string
	for _, name := range names {
		v := Var{Entry: Entry{Name: name}}
		if value, ok := envValues[name]; ok {
			v.Value, v.Source = value, SourceEnvironment
		} else if value, ok := fileValues[name]; ok {
			v.Value, v.Source = value, SourceFile
		} else {
			missing = append(missing, name)
			continue
		}
		if strings.IndexByte(v.Value, 0) >= 0 {
			return nil, fmt.Errorf("operator environment variable %q cannot be injected: its value contains a NUL byte", name)
		}
		vars = append(vars, v)
	}
	if len(missing) > 0 {
		where := "the daemon environment"
		if envFilePath != "" {
			where += " or the operator env file " + envFilePath
		}
		return nil, fmt.Errorf(
			"operator remote_env variable(s) %s are not set in %s; export them to the daemon or add KEY=value lines to the env file, then retry",
			strings.Join(missing, ", "), where)
	}
	return vars, nil
}

// Entries strips every resolved Var to its display record — name and source,
// no value — for the session row and every surface that renders it.
func Entries(vars []Var) []Entry {
	if len(vars) == 0 {
		return nil
	}
	out := make([]Entry, len(vars))
	for i, v := range vars {
		out[i] = v.Entry
	}
	return out
}

// Names returns just the variable names of a resolved set, for name-carrying
// plumbing (`--session-env`, `docker -e`, `--session-env` hook flags).
func Names(vars []Var) []string {
	if len(vars) == 0 {
		return nil
	}
	out := make([]string, len(vars))
	for i, v := range vars {
		out[i] = v.Name
	}
	return out
}

// Pairs renders the resolved set as NAME=value entries. This is the
// environment-entry form: it may reach a process environment block or a 0600
// session file, never argv.
func Pairs(vars []Var) []string {
	if len(vars) == 0 {
		return nil
	}
	out := make([]string, len(vars))
	for i, v := range vars {
		out[i] = v.Name + "=" + v.Value
	}
	return out
}

// Overlay returns environ with the injected pairs applied last-wins: any base
// entry sharing an injected name is dropped and the injected NAME=value is
// appended. Used where delivery is an environment block — the docker client
// env (whose bare `-e NAME` then resolves to the injected value) and the hook
// launch_cmd's filtered environment.
func Overlay(environ []string, vars []Var) []string {
	if len(vars) == 0 {
		return environ
	}
	injected := make(map[string]struct{}, len(vars))
	for _, v := range vars {
		injected[v.Name] = struct{}{}
	}
	out := make([]string, 0, len(environ)+len(vars))
	for _, entry := range environ {
		name, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, drop := injected[name]; drop {
				continue
			}
		}
		out = append(out, entry)
	}
	return append(out, Pairs(vars)...)
}

// PostureError reports that the operator env file's filesystem posture is
// unsafe to hold operator secrets — a symlink, a non-regular file, a foreign
// owner, or a group/world-readable (or unreadable) mode. ReadEnvFile and
// CheckEnvFile return it distinctly from a parse failure so surfaces (doctor)
// can give the right remediation: a posture failure means the file af was
// pointed at is not safe to hold the injected credentials, while a parse
// failure means an accepted file's contents are malformed. Either way the
// error names the file and its posture, never a value the file held.
type PostureError struct {
	msg string
}

func (e *PostureError) Error() string { return e.msg }

// checkEnvFileInfo applies the env file's ownership and permission policy to
// an os.FileInfo produced by a descriptor-relative stat — the fstat of the
// inode that was actually opened (or, for CheckEnvFile, the Lstat of the
// path, after the symlink is already refused). The leaf-symlink refusal is
// the guarded open's job (O_NOFOLLOW) in the read path; checkEnvFileInfo
// carries only the owner and mode policy the two callers share, so the same
// "owned by the daemon's user, readable by nobody else" rule can never drift
// between the path-level check and the descriptor-level read.
func checkEnvFileInfo(path string, info os.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Geteuid() {
		return &PostureError{msg: fmt.Sprintf("operator env file %q is owned by uid %d, not the daemon's user (uid %d)", path, stat.Uid, os.Geteuid())}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return &PostureError{msg: fmt.Sprintf("operator env file %q is group- or world-accessible (mode %04o); it must be mode 0600 or stricter — run `chmod 600 %s`", path, info.Mode().Perm(), path)}
	}
	return nil
}

// classifyOpenError turns a guarded-open failure into the env file's posture
// vocabulary: a leaf symlink (refused at open by O_NOFOLLOW with ELOOP), a
// non-regular file swapped in for a regular one after a listing
// (*fsprobe.NonRegularError), and a permission denial (EACCES — a
// foreign-owned 0600 file the daemon cannot read) are all PostureErrors,
// since the open itself enforces who may hold the secret. Any other open
// error is the file-cannot-be-read refusal. classifyOpenError never inspects
// the file's contents.
func classifyOpenError(path string, err error) error {
	switch {
	case errors.Is(err, syscall.ELOOP):
		return &PostureError{msg: fmt.Sprintf("operator env file %q is a symlink; it must be a regular file owned by the daemon's user", path)}
	case errors.Is(err, syscall.EACCES):
		return &PostureError{msg: fmt.Sprintf("operator env file %q cannot be opened (permission denied); it must be a regular file owned by the daemon's user and mode 0600 or stricter", path)}
	}
	var nre *fsprobe.NonRegularError
	if errors.As(err, &nre) {
		return &PostureError{msg: fmt.Sprintf("operator env file %q is not a regular file", path)}
	}
	return fmt.Errorf("operator env file %q cannot be read: %w", path, err)
}

// openEnvFile opens the operator env file with a single guarded open and
// validates its posture on the opened descriptor — the open-then-fstat pattern
// internal/fsprobe ships for every sensitive read (#8236 security review):
// O_NOFOLLOW refuses a symlink planted at the leaf at open time rather than
// following it into another file's contents, O_NONBLOCK keeps a FIFO planted
// there from wedging the open, a non-regular file swapped in after a listing
// is refused with *fsprobe.NonRegularError on the descriptor's own fstat, and
// the owner/mode policy then runs on that same fstat. The inode validated is
// therefore the inode read, closing the stat-then-open TOCTOU an
// Lstat-then-ReadFile pair leaves open to a concurrent symlink swap by another
// local user with write access to the file's directory. The returned file is
// ready to read; the caller closes it.
func openEnvFile(path string) (*os.File, error) {
	file, info, err := fsprobe.OpenRegular(path, fsprobe.RegularStat())
	if err != nil {
		return nil, classifyOpenError(path, err)
	}
	if err := checkEnvFileInfo(path, info); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// CheckEnvFile refuses an operator env file that cannot hold secrets safely:
// it must be a regular file (a symlink is refused outright — Lstat, not Stat,
// so the check does not require read access to diagnose posture), owned by the
// daemon's own user, and readable by nobody else (mode 0600 or stricter). An
// ambiguous file fails closed because a permissive one silently widens who can
// read — or plant — the injected credentials.
//
// CheckEnvFile is a path-level posture hint: it does not open the file, and it
// does NOT guard against a concurrent swap of the path between this check and
// a later read. A caller that needs the file's contents MUST use ReadEnvFile,
// which opens once and validates the opened descriptor — never a separate
// os.ReadFile paired with this check, which would reintroduce the
// stat-then-open race the read path was hardened to close.
func CheckEnvFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("operator env file %q cannot be read: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return &PostureError{msg: fmt.Sprintf("operator env file %q is a symlink; it must be a regular file owned by the daemon's user", path)}
	}
	if !info.Mode().IsRegular() {
		return &PostureError{msg: fmt.Sprintf("operator env file %q is not a regular file", path)}
	}
	return checkEnvFileInfo(path, info)
}

// ReadEnvFile opens the operator env file with a single guarded open, validates
// its safety posture on the opened descriptor, and returns its parsed
// KEY=value pairs. The open carries O_NOFOLLOW (a symlink at the leaf is
// refused at open time rather than followed into another file's contents) and
// the owner/mode policy runs on the descriptor's own fstat — the inode
// validated is the inode read, closing the stat-then-open TOCTOU an
// Lstat-then-ReadFile pair left open to a concurrent symlink swap by another
// local user with write access to the file's directory (#8236 security review,
// matching internal/fsprobe.OpenRegular's use for transcript reads).
func ReadEnvFile(path string) (map[string]string, error) {
	file, err := openEnvFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("operator env file %q cannot be read: %w", path, err)
	}
	values, err := ParseEnvFile(data)
	if err != nil {
		return nil, fmt.Errorf("operator env file %q: %w", path, err)
	}
	return values, nil
}

// ParseEnvFile parses an operator env file's KEY=value lines. The rules are
// deliberately small and total — anything ambiguous is an error naming its
// line number, never the line's content (a malformed line may itself be the
// secret):
//
//   - blank and whitespace-only lines are ignored;
//   - a line whose first non-blank character is '#' is a comment (there are
//     no inline comments: a '#' inside a bare value is part of the value);
//   - every other line must be `NAME=value` — NAME an exact POSIX name,
//     optionally followed by whitespace before the '=';
//   - the value is verbatim: surrounding whitespace is trimmed for a bare
//     value; single- or double-quoted values keep their interior exactly and
//     must close with the same quote (no escape processing — what you see is
//     what the agent gets);
//   - `export NAME=value`, a line with no '=', a name that is not a POSIX
//     name, an unterminated quote, and a repeated NAME are all errors.
func ParseEnvFile(data []byte) (map[string]string, error) {
	values := make(map[string]string)
	for idx, raw := range strings.Split(string(data), "\n") {
		lineNo := idx + 1
		line := strings.TrimRight(strings.TrimSpace(raw), " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "export ") || strings.HasPrefix(trimmed, "export\t") {
			return nil, fmt.Errorf("line %d: 'export ' prefixes are not supported — write NAME=value", lineNo)
		}
		name, rest, found := strings.Cut(trimmed, "=")
		if !found {
			return nil, fmt.Errorf("line %d: not a NAME=value assignment", lineNo)
		}
		name = strings.TrimSpace(name)
		if !validEnvName(name) {
			return nil, fmt.Errorf("line %d: the name before '=' is not a POSIX environment name (letters, digits and '_', not starting with a digit)", lineNo)
		}
		value := strings.TrimSpace(rest)
		if len(value) > 0 && (value[0] == '\'' || value[0] == '"') {
			if len(value) < 2 || value[len(value)-1] != value[0] {
				return nil, fmt.Errorf("line %d: quoted value does not close with its opening quote", lineNo)
			}
			value = value[1 : len(value)-1]
		}
		if _, dup := values[name]; dup {
			return nil, fmt.Errorf("line %d: %s is assigned a second time", lineNo, name)
		}
		values[name] = value
	}
	return values, nil
}

// validEnvName mirrors sessionenv's POSIX-name rule; it is duplicated rather
// than exported because the file parser needs the per-name predicate, not the
// list normalizer (which deliberately reports positions rather than names).
func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if r != '_' && !asciiLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !asciiLetter(r) && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func asciiLetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// ScrubMarker is the text ScrubInjectedValues substitutes for an injected
// value wherever one appears in captured subprocess output (#8236).
const ScrubMarker = "[REDACTED]"

// scrubMinValueLen is the smallest injected value ScrubInjectedValues
// replaces: values shorter than this are skipped. A token of one to three
// bytes cannot be told apart from ordinary text — scrubbing an injected
// "x" or "on" would mangle every diagnostic that mentions it — and no
// credential is three bytes long.
const scrubMinValueLen = 4

// ScrubInjectedValues replaces every injected value that appears in stream
// with ScrubMarker — the single scrubber each backend's error, log and API
// boundary applies so a subprocess diagnostic can never echo one of the
// operator's injected secrets (the values af resolved itself, so an exact
// closed set). Replacement is byte-for-byte, longest value first so a value
// that is a suffix of another cannot leave its tail visible.
func ScrubInjectedValues(stream []byte, injected []Var) []byte {
	return scrubInjectedSpellings(stream, injected, nil)
}

// ScrubInjectedValuesAndSpellings is ScrubInjectedValues for text that a
// serializer produced: alongside each injected value's raw bytes it also
// scrubs spell(value) — the exact bytes that serializer emits for the value
// (for JSON, its escaped spelling without the surrounding quotes). A
// serializer always escapes some bytes (JSON: `"`, `\`, control characters,
// U+2028/U+2029), so a value holding one of them appears in the serialized
// text only in its escaped spelling, which the raw match cannot see (#8388).
//
// The minimum-length rule is decided on the RAW value: a value too short to
// scrub stays unscrubbed however long its spelling is, exactly as it would
// in a raw stream. All spellings join one longest-first pass, so a spelling
// that contains another value cannot leave that value's tail visible.
// Raw-stream callers keep using ScrubInjectedValues; this is opt-in for
// callers that scrub text they serialized themselves.
func ScrubInjectedValuesAndSpellings(stream []byte, injected []Var, spell func(string) []byte) []byte {
	return scrubInjectedSpellings(stream, injected, spell)
}

func scrubInjectedSpellings(stream []byte, injected []Var, spell func(string) []byte) []byte {
	if len(stream) == 0 || len(injected) == 0 {
		return stream
	}
	values := make([][]byte, 0, len(injected))
	for _, v := range injected {
		b := []byte(v.Value)
		if len(b) < scrubMinValueLen {
			continue
		}
		values = append(values, b)
		if spell == nil {
			continue
		}
		if spelled := spell(v.Value); len(spelled) > 0 && !bytes.Equal(spelled, b) {
			values = append(values, spelled)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		stream = bytes.ReplaceAll(stream, value, []byte(ScrubMarker))
	}
	return stream
}
