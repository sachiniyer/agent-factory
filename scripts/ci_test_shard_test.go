package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// These tests cover scripts/ci-test-shard.sh's package list (#8839 review): a
// failing, empty or wrong `go list ./...` must stop the shard before any test
// runs, never leave leg 1 testing only the module root and going green.
//
// go is stubbed. The stub records every call, answers `go list` as each case
// asks, answers the daemon test listing with four names, and hands `go run`
// (the split itself, scripts/testshard) to the real go.

const shardGoStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$SHARD_CALL_LOG"
case "$1 $2" in
"list ./daemon/") echo "example.com/m/daemon"; exit 0 ;;
"list ./...")
	case "$SHARD_GO_LIST" in
	fail) echo "go: cannot load packages" >&2; exit 1 ;;
	empty) exit 0 ;;
	nodaemon) printf 'example.com/m\nexample.com/m/config\n'; exit 0 ;;
	onlydaemon) echo "example.com/m/daemon"; exit 0 ;;
	*) printf 'example.com/m\nexample.com/m/config\nexample.com/m/daemon\nexample.com/m/mail\n'; exit 0 ;;
	esac ;;
"run ./scripts/testshard") exec "$REAL_GO" "$@" ;;
esac
if [ "$1" = test ] && [ "$3" = -list ]; then
	case "$4" in
	'.*') printf 'TestA\nTestB\nTestC\nTestD\nok  \texample.com/m/daemon\t0.01s\n' ;;
	'^(?:TestC|'*) printf 'TestC\nTestD\nok  \texample.com/m/daemon\t0.01s\n' ;;
	*) printf 'TestA\nTestB\nok  \texample.com/m/daemon\t0.01s\n' ;;
	esac
	exit 0
fi
exit 0
`

func runShardScript(t *testing.T, shard, goList string) (out string, calls []string, err error) {
	t.Helper()
	realGo, lerr := exec.LookPath("go")
	if lerr != nil {
		t.Skip("go is not on PATH")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shardGoStub), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls.log")
	cmd := exec.Command("bash", filepath.Join("scripts", "ci-test-shard.sh"), shard)
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SHARD_CALL_LOG="+log,
		"SHARD_GO_LIST="+goList,
		"REAL_GO="+realGo,
		"RUNNER_TEMP="+dir,
	)
	b, err := cmd.CombinedOutput()
	raw, _ := os.ReadFile(log)
	return string(b), strings.Split(strings.TrimSpace(string(raw)), "\n"), err
}

func TestCITestShardRefusesABadPackageList(t *testing.T) {
	for _, tc := range []struct{ goList, want string }{
		{"fail", "go list ./... failed"},
		{"empty", "printed no packages"},
		{"nodaemon", "does not list example.com/m/daemon"},
		{"onlydaemon", "lists no package but example.com/m/daemon"},
	} {
		t.Run(tc.goList, func(t *testing.T) {
			out, calls, err := runShardScript(t, "1", tc.goList)
			if err == nil {
				t.Fatalf("shard 1 succeeded with go list %s:\n%s", tc.goList, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("output does not say %q:\n%s", tc.want, out)
			}
			for _, c := range calls {
				if strings.HasPrefix(c, "test ") {
					t.Fatalf("go test ran after a bad package list: %q", c)
				}
			}
		})
	}
}

// The healthy path: leg 1 tests every listed package but daemon, and its half
// of the daemon tests; leg 2 tests only the other half.
func TestCITestShardRunsTheRightPackages(t *testing.T) {
	out, calls, err := runShardScript(t, "1", "ok")
	if err != nil {
		t.Fatalf("shard 1 failed: %v\n%s", err, out)
	}
	var others, daemon string
	for _, c := range calls {
		switch {
		case strings.HasPrefix(c, "test -v -race") && strings.HasSuffix(c, "./daemon/"):
			daemon = c
		case strings.HasPrefix(c, "test -v -race"):
			others = c
		}
	}
	if want := "test -v -race -count=1 -timeout 30m example.com/m example.com/m/config example.com/m/mail"; others != want {
		t.Fatalf("leg 1 tested %q, want %q", others, want)
	}
	if !strings.Contains(daemon, "-run ^(?:") {
		t.Fatalf("leg 1's daemon run has no split regex: %q", daemon)
	}

	out, calls, err = runShardScript(t, "2", "ok")
	if err != nil {
		t.Fatalf("shard 2 failed: %v\n%s", err, out)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "test -v -race") && !strings.HasSuffix(c, "./daemon/") {
			t.Fatalf("leg 2 tested more than daemon: %q", c)
		}
	}
}
