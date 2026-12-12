package remoteenv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// The grammar rules the doc comment on ParseEnvFile states are the contract —
// every accepted shape and every refusal is pinned here. Errors name the line
// NUMBER, never the line's content, so a malformed secret cannot leak through
// the diagnostic.
func TestParseEnvFile(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    map[string]string
		wantErr string
	}{
		{
			name:  "comments and blanks",
			input: "# a comment\n\n   \nKEY=one\n# another\n  # indented comment\n",
			want:  map[string]string{"KEY": "one"},
		},
		{
			name:  "bare values trim whitespace",
			input: "KEY =  spaced value  \nTWO=x\n",
			want:  map[string]string{"KEY": "spaced value", "TWO": "x"},
		},
		{
			name:  "single-quoted keeps interior",
			input: "KEY=' spaced # not-a-comment '\n",
			want:  map[string]string{"KEY": " spaced # not-a-comment "},
		},
		{
			name:  "double-quoted keeps interior",
			input: "KEY=\" v a l \"\n",
			want:  map[string]string{"KEY": " v a l "},
		},
		{
			name:  "hash inside bare value is data",
			input: "KEY=abc#def\n",
			want:  map[string]string{"KEY": "abc#def"},
		},
		{
			name:  "empty value",
			input: "KEY=\n",
			want:  map[string]string{"KEY": ""},
		},
		{
			name:    "export refused",
			input:   "export KEY=v\n",
			wantErr: "line 1",
		},
		{
			name:    "no equals refused",
			input:   "JUSTANAME\n",
			wantErr: "line 1",
		},
		{
			name:    "bad name refused",
			input:   "9KEY=v\n",
			wantErr: "line 1",
		},
		{
			name:    "unterminated quote refused",
			input:   "KEY='unterminated\n",
			wantErr: "line 1",
		},
		{
			name:    "mismatched quote refused",
			input:   "KEY='a\"\n",
			wantErr: "line 1",
		},
		{
			name:    "duplicate name refused",
			input:   "KEY=one\nOTHER=x\nKEY=two\n",
			wantErr: "line 3: KEY",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseEnvFile([]byte(test.input))
			if test.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", test.wantErr)
				}
				if !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error %q does not contain %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
			for k, v := range test.want {
				if got[k] != v {
					t.Fatalf("key %q = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

// A malformed line may itself be the secret, so no error may echo it.
func TestParseEnvFileNeverEchoesContent(t *testing.T) {
	secret := "sk-ant-secret-DO-NOT-LEAK-0xDEADBEEF"
	for _, input := range []string{
		"export KEY=" + secret + "\n",
		secret + "\n",
		"BAD NAME=" + secret + "\n",
		"KEY='" + secret + "\n",
	} {
		_, err := ParseEnvFile([]byte(input))
		if err == nil {
			t.Fatalf("input %q should have failed", input)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error %q leaked the secret value", err)
		}
	}
}

func writeEnvFile(t *testing.T, mode os.FileMode, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "operator.env")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckEnvFile(t *testing.T) {
	if path := writeEnvFile(t, 0o600, "A=1\n"); true {
		if err := CheckEnvFile(path); err != nil {
			t.Fatalf("0600 regular file refused: %v", err)
		}
	}
	if path := writeEnvFile(t, 0o400, "A=1\n"); true {
		if err := CheckEnvFile(path); err != nil {
			t.Fatalf("0400 regular file refused: %v", err)
		}
	}
	groupReadable := writeEnvFile(t, 0o640, "A=1\n")
	if err := CheckEnvFile(groupReadable); err == nil {
		t.Fatal("0640 file accepted")
	} else if strings.Contains(err.Error(), "A=1") {
		t.Fatal("error echoed file contents")
	}
	worldReadable := writeEnvFile(t, 0o604, "A=1\n")
	if err := CheckEnvFile(worldReadable); err == nil {
		t.Fatal("0604 file accepted")
	}
	// A symlink is refused outright even when its target is a safe file.
	target := writeEnvFile(t, 0o600, "A=1\n")
	link := filepath.Join(t.TempDir(), "linked.env")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckEnvFile(link); err == nil {
		t.Fatal("symlink accepted")
	}
	// A directory is not a regular file.
	if err := CheckEnvFile(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
	// A missing file reports so.
	if err := CheckEnvFile(filepath.Join(t.TempDir(), "absent.env")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestResolve(t *testing.T) {
	environ := []string{"FROM_ENV=envval", "SHARED=fromenv"}
	file := writeEnvFile(t, 0o600, "FROM_FILE=fileval\nSHARED=fromfile\nEMPTY=\n")

	vars, err := Resolve([]string{"FROM_ENV", "FROM_FILE", "SHARED", "EMPTY"}, file, environ)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := make(map[string]Var, len(vars))
	for _, v := range vars {
		got[v.Name] = v
	}
	// Environment wins the same name over the file.
	if got["SHARED"].Value != "fromenv" || got["SHARED"].Source != SourceEnvironment {
		t.Fatalf("SHARED = %+v, want env value", got["SHARED"])
	}
	if got["FROM_FILE"].Value != "fileval" || got["FROM_FILE"].Source != SourceFile {
		t.Fatalf("FROM_FILE = %+v, want file value", got["FROM_FILE"])
	}
	if got["FROM_ENV"].Value != "envval" || got["FROM_ENV"].Source != SourceEnvironment {
		t.Fatalf("FROM_ENV = %+v", got["FROM_ENV"])
	}
	// An explicitly empty value resolves (it is set, to nothing).
	if v, ok := got["EMPTY"]; !ok || v.Source != SourceFile || v.Value != "" {
		t.Fatalf("EMPTY = %+v ok=%v", v, ok)
	}
}

func TestResolveMissingNamesErrorNamesThem(t *testing.T) {
	file := writeEnvFile(t, 0o600, "PRESENT=x\n")
	_, err := Resolve([]string{"PRESENT", "ABSENT_ONE", "ABSENT_TWO"}, file, nil)
	if err == nil {
		t.Fatal("missing names accepted")
	}
	for _, name := range []string{"ABSENT_ONE", "ABSENT_TWO"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}
}

func TestResolveMissingErrorNeverEchoesValue(t *testing.T) {
	secret := "sk-secret-never-in-errors-12345"
	file := writeEnvFile(t, 0o600, "PRESENT="+secret+"\n")
	_, err := Resolve([]string{"PRESENT", "MISSING"}, file, nil)
	if err == nil {
		t.Fatal("missing name accepted")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error %q leaked a resolved value", err)
	}
}

func TestResolveNULByteRefused(t *testing.T) {
	environ := []string{"BAD=a\x00b"}
	_, err := Resolve([]string{"BAD"}, "", environ)
	if err == nil {
		t.Fatal("NUL value accepted")
	}
	if strings.Contains(err.Error(), "a\x00b") {
		t.Fatal("error echoed the NUL value")
	}
}

func TestResolveFileConsultedOnlyWhenConfigured(t *testing.T) {
	// No file configured: names resolve from the environment alone.
	vars, err := Resolve([]string{"ONLY_ENV"}, "", []string{"ONLY_ENV=v"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(vars) != 1 || vars[0].Source != SourceEnvironment {
		t.Fatalf("vars = %+v", vars)
	}
	// A configured file that fails the posture check fails the whole resolve,
	// even when every name is already satisfied from the environment — the
	// operator pointed af at the file, so its contents must be trustworthy.
	bad := writeEnvFile(t, 0o644, "X=1\n")
	if _, err := Resolve([]string{"ONLY_ENV"}, bad, []string{"ONLY_ENV=v"}); err == nil {
		t.Fatal("group-readable configured file accepted")
	}
}

func TestEntriesCarryNoValue(t *testing.T) {
	vars := []Var{
		{Entry: Entry{Name: "A", Source: SourceEnvironment}, Value: "SECRET-A"},
		{Entry: Entry{Name: "B", Source: SourceFile}, Value: "SECRET-B"},
	}
	entries := Entries(vars)
	want := []Entry{
		{Name: "A", Source: SourceEnvironment},
		{Name: "B", Source: SourceFile},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v", entries)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Fatalf("entries[%d] = %+v, want %+v", i, entries[i], want[i])
		}
	}
	// The display form cannot smuggle a value out: serializing an Entry (or a
	// whole Var — whose Value is json:"-") emits name+source and nothing else.
	for _, doc := range []any{entries[0], vars[0]} {
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "SECRET-A") {
			t.Fatalf("serialized %s leaked a value", data)
		}
	}
}

func TestOverlay(t *testing.T) {
	base := []string{"KEEP=1", "INJECTED=ambient", "OTHER=2"}
	vars := []Var{
		{Entry: Entry{Name: "INJECTED"}, Value: "chosen"},
		{Entry: Entry{Name: "NEW"}, Value: "newval"},
	}
	got := Overlay(base, vars)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "KEEP=1") || !strings.Contains(joined, "OTHER=2") {
		t.Fatalf("kept entries dropped: %v", got)
	}
	if !strings.Contains(joined, "INJECTED=chosen") || strings.Contains(joined, "INJECTED=ambient") {
		t.Fatalf("injected pair did not win: %v", got)
	}
	if !strings.Contains(joined, "NEW=newval") {
		t.Fatalf("new pair missing: %v", got)
	}
	// Injected names appear exactly once.
	if strings.Count(joined, "INJECTED=") != 1 {
		t.Fatalf("duplicate injected entries: %v", got)
	}
	// Nil vars is a no-op returning the base untouched.
	if out := Overlay(base, nil); len(out) != len(base) {
		t.Fatalf("nil overlay mutated env: %v", out)
	}
}

func TestMergeNames(t *testing.T) {
	got, err := MergeNames([]string{"B", "A"}, []string{"C", "A"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Join(got, ",") != "A,B,C" {
		t.Fatalf("got %v", got)
	}
	if _, err := MergeNames([]string{"A"}, []string{"NOT A NAME"}); err == nil {
		t.Fatal("bad per-host name accepted")
	}
}

func TestDeniedName(t *testing.T) {
	for _, denied := range []string{
		"AF_SESSION", "AF_HOME", "AF_DAEMON_TOKEN", "AF_TOKEN_REF", "AGENT_FACTORY_HOME", "TMUX", "TMUX_PANE",
		// _af*/__af* are the docker provisioning wall's loader scratch space:
		// admitting one would let an injected binding share storage with the
		// frame parser and be overwritten mid-read (#8236 review).
		"_af", "_af_v", "_af_p", "__af_g", "__af_prov",
	} {
		if !DeniedName(denied) {
			t.Fatalf("%s should be denied", denied)
		}
	}
	for _, ok := range []string{"ANTHROPIC_API_KEY", "MY_TOKEN", "AFK_VAR", "TMUX_TMPDIR", "HOME", "AFTER_MORE", "DOCKER_HOST"} {
		if DeniedName(ok) {
			t.Fatalf("%s should be allowed", ok)
		}
	}
}

// DockerSelectorDenial is the backend-scoped half of the deny rule: the names
// af's own docker client reads for engine/context selection cannot be
// injected on backend=docker, because the `docker run` env block steers which
// engine creates the container before the value could ever reach it (#8236
// review). It is deliberately NOT part of DeniedName — the same names are
// ordinary remote-side values on ssh/sandbox/hook.
func TestDockerSelectorDenial(t *testing.T) {
	for _, denied := range []string{
		"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS", "DOCKER_TLS_VERIFY",
		"DOCKER_CERT_PATH", "DOCKER_API_VERSION", "DOCKER_CONFIG",
		"DOCKER_DEFAULT_PLATFORM",
		// The client PROCESS reads these too — the `docker run` env is the
		// client env before it is the -e lookup, so injected they steer the
		// host-side client, not the container (#8236 credential review).
		"HOME", "PATH", "TMPDIR", "SSH_AUTH_SOCK", "SSH_AGENT_PID",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT",
	} {
		if DockerSelectorDenial(denied) == "" {
			t.Fatalf("%s should carry a docker denial reason", denied)
		}
		if DeniedName(denied) {
			t.Fatalf("%s must stay injectable on non-docker backends — the denial is docker-scoped", denied)
		}
	}
	for _, ok := range []string{"DOCKER_CLI_HINTS", "DOCKER_BUILDKIT", "MY_TOKEN", "GH_TOKEN"} {
		if DockerSelectorDenial(ok) != "" {
			t.Fatalf("%s should be allowed on docker", ok)
		}
	}
}

// ScrubInjectedValues is the single scrubber every backend's error/log/API
// boundary applies (#8236, Codex): pinned here over the value shapes the
// transports actually see.
func TestScrubInjectedValues(t *testing.T) {
	injected := []Var{
		{Entry: Entry{Name: "PROVIDER_TOKEN", Source: SourceFile}, Value: "prov-live-secret-9f4c2e"},
		{Entry: Entry{Name: "GIT_SSH", Source: SourceFile}, Value: "/opt/secret-ssh-wrapper"},
		{Entry: Entry{Name: "TINY", Source: SourceFile}, Value: "abc"},
		{Entry: Entry{Name: "EMPTY", Source: SourceFile}, Value: ""},
	}
	out := ScrubInjectedValues(
		[]byte("fatal: cannot exec '/opt/secret-ssh-wrapper'\nerror: provider rejected prov-live-secret-9f4c2e\nabc stays\n"),
		injected)
	got := string(out)
	for _, leaked := range []string{"prov-live-secret-9f4c2e", "/opt/secret-ssh-wrapper"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("injected value %q survived the scrub: %s", leaked, got)
		}
	}
	if !strings.Contains(got, ScrubMarker) {
		t.Fatalf("scrubbed values must leave the marker, not silence: %s", got)
	}
	if !strings.Contains(got, "abc stays") {
		t.Fatalf("a sub-4-byte value must NOT be scrubbed — it cannot be told apart from ordinary text: %s", got)
	}

	// Longest-first: a value that is a suffix of another cannot leave its
	// tail visible after the shorter one is replaced first.
	overlap := ScrubInjectedValues(
		[]byte("x super-secret-value and secret-value y"),
		[]Var{
			{Entry: Entry{Name: "SHORT", Source: SourceFile}, Value: "secret-value"},
			{Entry: Entry{Name: "LONG", Source: SourceFile}, Value: "super-secret-value"},
		})
	want := "x " + ScrubMarker + " and " + ScrubMarker + " y"
	if string(overlap) != want {
		t.Fatalf("overlapping values must scrub longest-first: got %q want %q", overlap, want)
	}

	// No injected set, no rewrite — and nil inputs are safe.
	if string(ScrubInjectedValues([]byte("plain"), nil)) != "plain" {
		t.Fatal("an empty injected set must leave the stream alone")
	}
	if ScrubInjectedValues(nil, injected) != nil {
		t.Fatal("nil stream must stay nil")
	}
}

// TestReadEnvFileReturnsValuesFromSafeFile is the control for the read path:
// a 0600 regular file owned by the daemon's user opens once, validates on the
// descriptor, and returns its parsed pairs.
func TestReadEnvFileReturnsValuesFromSafeFile(t *testing.T) {
	path := writeEnvFile(t, 0o600, "A=good\nB=two\n")
	values, err := ReadEnvFile(path)
	if err != nil {
		t.Fatalf("a 0600 daemon-owned file was refused: %v", err)
	}
	if values["A"] != "good" || values["B"] != "two" {
		t.Fatalf("got %v", values)
	}
}

// TestReadEnvFileRefusesALeafSymlink is the core TOCTOU regression guard: a
// symlink planted at the env-file path must be refused at open time (O_NOFOLLOW
// → ELOOP), never followed into the target file's contents the way the old
// os.ReadFile re-open did. A reverted ReadEnvFile that re-opens the path with
// os.ReadFile would follow this symlink and return {A:evil} — that is exactly
// the regression this test pins.
func TestReadEnvFileRefusesALeafSymlink(t *testing.T) {
	dir := t.TempDir()
	evil := filepath.Join(dir, "evil")
	if err := os.WriteFile(evil, []byte("A=evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "operator.env")
	if err := os.Symlink(evil, link); err != nil {
		t.Fatal(err)
	}
	values, err := ReadEnvFile(link)
	if err == nil {
		t.Fatalf("ReadEnvFile followed a leaf symlink and returned %v — it must refuse the symlink at open (O_NOFOLLOW), never read the target", values)
	}
	if values != nil {
		t.Fatalf("a refused read must return no values, got %v", values)
	}
	var posture *PostureError
	if !errors.As(err, &posture) {
		t.Fatalf("a symlink refusal must be a *PostureError so doctor gives the posture remediation, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("the refusal must name the symlink contract, got: %v", err)
	}
}

// TestReadEnvFileRefusesAFIFO proves the open refuses a non-regular file
// planted at the path (here a FIFO) without wedging — the same guarded-open
// guarantee internal/fsprobe.OpenRegular gives transcript reads. A FIFO is
// the shape a planted "regular-looking" swap cannot take: O_NONBLOCK keeps the
// open from blocking, and the descriptor fstat refuses it as non-regular.
func TestReadEnvFileRefusesAFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "operator.env")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Defense in depth: if a future regression reintroduces a blocking read on
	// the FIFO, open it for writing non-blocking on cleanup so the reader
	// cannot hang the test runner.
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0); err == nil {
			_ = f.Close()
		}
		_ = os.Remove(fifo)
	})
	values, err := ReadEnvFile(fifo)
	if err == nil {
		t.Fatalf("ReadEnvFile opened a FIFO and returned %v — it must refuse a non-regular file on the descriptor's fstat", values)
	}
	if values != nil {
		t.Fatalf("a refused read must return no values, got %v", values)
	}
	var posture *PostureError
	if !errors.As(err, &posture) {
		t.Fatalf("a FIFO refusal must be a *PostureError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("the refusal must name the regular-file contract, got: %v", err)
	}
}

// TestReadEnvFileRefusesGroupReadable proves the descriptor fstat still enforces
// the mode posture the Lstat-based check did: a group/world-readable file is
// refused even though it opens fine, because the inode inspected is the inode
// read, and the file the descriptor pinned is the one whose mode is checked.
func TestReadEnvFileRefusesGroupReadable(t *testing.T) {
	path := writeEnvFile(t, 0o640, "A=1\n")
	_, err := ReadEnvFile(path)
	if err == nil {
		t.Fatal("a group-readable env file was accepted")
	}
	var posture *PostureError
	if !errors.As(err, &posture) {
		t.Fatalf("a group-readable refusal must be a *PostureError, got %T: %v", err, err)
	}
	if strings.Contains(err.Error(), "A=1") {
		t.Fatalf("the error leaked the file's contents")
	}
	if !strings.Contains(err.Error(), "group-") {
		t.Fatalf("the refusal must name the group/world-accessible posture, got: %v", err)
	}
}

// TestReadEnvFileRefusesDirectory proves a directory at the path is refused as a
// non-regular file on the descriptor's fstat — the open succeeds (a dir opens
// O_RDONLY) but the fstat refuses it.
func TestReadEnvFileRefusesDirectory(t *testing.T) {
	values, err := ReadEnvFile(t.TempDir())
	if err == nil {
		t.Fatalf("a directory was accepted: %v", values)
	}
	var posture *PostureError
	if !errors.As(err, &posture) {
		t.Fatalf("a directory refusal must be a *PostureError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("the refusal must name the regular-file contract, got: %v", err)
	}
}

// TestReadEnvFileNeverEchoesContent mirrors the parse-path guarantee for a
// posture refusal: a malformed line that may itself be a secret is never
// echoed in the error. The open validates posture without inspecting contents,
// and a parse failure names the line number only.
func TestReadEnvFileNeverEchoesContent(t *testing.T) {
	secret := "sk-ant-secret-DO-NOT-LEAK-remoteenv"
	// A malformed line (no '=') carries the secret; the parse error must name
	// the line number, never the line.
	path := writeEnvFile(t, 0o600, secret+"\n")
	_, err := ReadEnvFile(path)
	if err == nil {
		t.Fatal("a malformed line should fail to parse")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("a parse error leaked the secret value: %q", err)
	}
	var posture *PostureError
	if errors.As(err, &posture) {
		t.Fatalf("a parse failure of an accepted file must not be a PostureError: %v", err)
	}
}

// TestReadEnvFileSurvivesSymlinkSwapRace is the headline TOCTOU regression: a
// concurrent local attacker who can atomically rename a symlink over the env
// file's path between the check and the read must never get ReadEnvFile to
// return the symlink target's contents. The old Lstat-then-os.ReadFile pair
// left that window open (a few hundred reader iterations sufficed to leak
// A=evil under contention); the single guarded open closes it — the symlink is
// refused at open time, and the fstat that validates posture runs on the same
// descriptor that is read, so the inode validated is the inode returned.
//
// The hard guarantee is zero evil reads over a contended run. A successful
// read in this race can only ever be the real file's contents (A=good); the
// symlink state is answered as a refusal (a *PostureError), never followed.
func TestReadEnvFileSurvivesSymlinkSwapRace(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "operator.env")
	evil := filepath.Join(dir, "evil")
	if err := os.WriteFile(evil, []byte("A=evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed the target as the real file so it is never absent at the start.
	if err := os.WriteFile(target, []byte("A=good\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var readersWG, togglersWG sync.WaitGroup

	// Each toggler owns its own staging files so they never collide off the
	// target: it atomically renames a symlink→evil and a real A=good file
	// over the shared target path. Because rename(2) atomically replaces the
	// destination, the target is always some file (real or symlink) and never
	// absent — exactly the leaf swap an Lstat-then-ReadFile reader raced past.
	const togglers = 4
	for i := 0; i < togglers; i++ {
		link := filepath.Join(dir, fmt.Sprintf("link%d", i))
		real := filepath.Join(dir, fmt.Sprintf("real%d", i))
		togglersWG.Add(1)
		go func(link, real string) {
			defer togglersWG.Done()
			// The toggler runs until the readers are done: rename(2) atomically
			// replaces the destination, so the target is always some file.
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = os.Remove(link)
				_ = os.Symlink(evil, link)  // link -> evil (attacker payload)
				_ = os.Rename(link, target) // target = symlink (attack state)
				_ = os.WriteFile(real, []byte("A=good\n"), 0o600)
				_ = os.Rename(real, target) // target = real (safe state)
			}
		}(link, real)
	}

	const readers = 4
	const iters = 1000
	var evilSeen, goodSeen, refused atomic.Int64
	for r := 0; r < readers; r++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			for i := 0; i < iters; i++ {
				vals, err := ReadEnvFile(target)
				switch {
				case err != nil:
					// A refusal (symlink at open, or a swap caught mid-check)
					// is the safe outcome: the swap was caught, not followed.
					refused.Add(1)
				case vals["A"] == "evil":
					evilSeen.Add(1)
				case vals["A"] == "good":
					goodSeen.Add(1)
				}
			}
		}()
	}
	readersWG.Wait()
	close(stop)
	togglersWG.Wait()

	if evil := evilSeen.Load(); evil != 0 {
		t.Fatalf("TOCTOU: ReadEnvFile returned the symlink target's contents (A=evil) %d time(s) over %d reads — the single guarded open followed a swapped symlink",
			evil, readers*iters)
	}
	t.Logf("reads=%d good=%d refused=%d evil=%d (evil must be 0)", readers*iters, goodSeen.Load(), refused.Load(), evilSeen.Load())
}

func TestScrubInjectedValuesAndSpellings(t *testing.T) {
	quote := func(s string) []byte { return []byte(strings.ReplaceAll(s, `"`, `\"`)) }
	injected := []Var{
		{Value: `ab"cd`},
		{Value: `x"y`}, // three raw bytes: below the minimum even though its spelling is four
	}
	stream := []byte(`raw ab"cd escaped ab\"cd short x\"y`)

	got := string(ScrubInjectedValuesAndSpellings(stream, injected, quote))
	if want := `raw [REDACTED] escaped [REDACTED] short x\"y`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Raw-stream callers are unchanged: the escaped spelling is not theirs.
	got = string(ScrubInjectedValues([]byte(`escaped ab\"cd`), injected))
	if want := `escaped ab\"cd`; got != want {
		t.Fatalf("ScrubInjectedValues got %q, want %q", got, want)
	}

	// A nil spell is the raw scrub.
	got = string(ScrubInjectedValuesAndSpellings([]byte(`ab"cd ab\"cd`), injected, nil))
	if want := `[REDACTED] ab\"cd`; got != want {
		t.Fatalf("nil spell got %q, want %q", got, want)
	}
}

func TestScrubInjectedValuesAndSpellingsLongestFirst(t *testing.T) {
	// The spelling of the longer value contains the shorter value; longest
	// first means the whole spelling is replaced, not just its middle.
	spell := func(s string) []byte { return []byte("<" + s + ">") }
	injected := []Var{{Value: "secret"}, {Value: "secret-long"}}

	got := string(ScrubInjectedValuesAndSpellings([]byte("x <secret-long> y"), injected, spell))
	if want := "x [REDACTED] y"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
