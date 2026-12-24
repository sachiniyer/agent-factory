package main

import (
	"fmt"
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
"list -f")
	R="$SHARD_PKG_ROOT"
	case "$SHARD_GO_LIST" in
	fail) echo "go: cannot load packages" >&2; exit 1 ;;
	empty) exit 0 ;;
	nodaemon) printf 'example.com/m\t%s/root\nexample.com/m/config\t%s/config\n' "$R" "$R"; exit 0 ;;
	onlydaemon) printf 'example.com/m/daemon\t%s/daemon\n' "$R"; exit 0 ;;
	*) printf 'example.com/m\t%s/root\nexample.com/m/config\t%s/config\nexample.com/m/daemon\t%s/daemon\nexample.com/m/mail\t%s/mail\n' "$R" "$R" "$R" "$R"; exit 0 ;;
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
	// Package directories for the package split to weigh: config is the
	// heaviest, so it gets a shard to itself.
	pkgRoot := filepath.Join(dir, "pkgs")
	for name, n := range map[string]int{"root": 1, "config": 5, "daemon": 4, "mail": 2} {
		d := filepath.Join(pkgRoot, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString("package p\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "func Test%d(t *testing.T) {}\n", i)
		}
		if err := os.WriteFile(filepath.Join(d, "p_test.go"), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(dir, "calls.log")
	cmd := exec.Command("bash", filepath.Join("scripts", "ci-test-shard.sh"), shard)
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"SHARD_CALL_LOG="+log,
		"SHARD_GO_LIST="+goList,
		"REAL_GO="+realGo,
		"SHARD_PKG_ROOT="+pkgRoot,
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

// The healthy path: each shard tests its half of the daemon tests and its
// share of the other packages, and between them every other package is
// tested exactly once.
func TestCITestShardRunsTheRightPackages(t *testing.T) {
	tested := map[string]int{}
	for _, shard := range []string{"1", "2"} {
		out, calls, err := runShardScript(t, shard, "ok")
		if err != nil {
			t.Fatalf("shard %s failed: %v\n%s", shard, err, out)
		}
		daemonRuns := 0
		for _, c := range calls {
			if !strings.HasPrefix(c, "test -v -race -count=1 -timeout 30m") {
				continue
			}
			if strings.HasSuffix(c, "./daemon/") {
				daemonRuns++
				if !strings.Contains(c, "-run ^(?:") {
					t.Fatalf("shard %s's daemon run has no split regex: %q", shard, c)
				}
				continue
			}
			for _, p := range strings.Fields(strings.TrimPrefix(c, "test -v -race -count=1 -timeout 30m")) {
				tested[p]++
			}
		}
		if daemonRuns != 1 {
			t.Fatalf("shard %s ran the daemon tests %d times", shard, daemonRuns)
		}
	}
	want := map[string]int{"example.com/m": 1, "example.com/m/config": 1, "example.com/m/mail": 1}
	if fmt.Sprint(tested) != fmt.Sprint(want) {
		t.Fatalf("the shards tested %v, want every other package once: %v", tested, want)
	}
}
