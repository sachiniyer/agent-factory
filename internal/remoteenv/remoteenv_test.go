package remoteenv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
