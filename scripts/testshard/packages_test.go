package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writePkg makes a package directory whose _test.go files declare n top-level
// tests, plus a method and an ordinary helper that must not count.
func writePkg(t *testing.T, root, name string, n int) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("package p\n\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "func Test%s%d(t *testing.T) {}\n", strings.ReplaceAll(name, "/", "_"), i)
	}
	b.WriteString("func (s *suite) TestMethodIsNotATest() {}\nfunc helperTest() {}\n")
	if err := os.WriteFile(filepath.Join(dir, "p_test.go"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCountTestFuncsCountsTopLevelTestsOnly(t *testing.T) {
	dir := writePkg(t, t.TempDir(), "a", 3)
	extra := "package p\nfunc ExampleA() {}\nfunc FuzzA(f *testing.F) {}\n"
	if err := os.WriteFile(filepath.Join(dir, "q_test.go"), []byte(extra), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package p\nfunc TestNotInATestFile() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := countTestFuncs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("counted %d, want 3 tests + 1 example + 1 fuzz target", n)
	}
}

// Every package but the excluded one lands in exactly one shard, the shards
// come out about even, and both runners compute the same split.
func TestRunPackagesPartitionsEveryPackage(t *testing.T) {
	root := t.TempDir()
	sizes := map[string]int{"daemon": 400, "big": 120, "mid": 60, "mid2": 55, "small": 10, "tiny": 1, "none": 0}
	var list strings.Builder
	for name, n := range sizes {
		fmt.Fprintf(&list, "example.com/m/%s\t%s\n", name, writePkg(t, root, name, n))
	}
	path := filepath.Join(root, "pkgs.txt")
	if err := os.WriteFile(path, []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var shards [2][]string
	for n := 1; n <= 2; n++ {
		var out, errOut bytes.Buffer
		if err := runPackages(path, "example.com/m/daemon", n, &out, &errOut); err != nil {
			t.Fatal(err)
		}
		shards[n-1] = strings.Fields(out.String())
	}
	got := map[string]int{}
	weight := [2]int{}
	for i, s := range shards {
		for _, p := range s {
			got[p]++
			weight[i] += sizes[strings.TrimPrefix(p, "example.com/m/")]
		}
	}
	for name := range sizes {
		p := "example.com/m/" + name
		want := 1
		if name == "daemon" {
			want = 0
		}
		if got[p] != want {
			t.Fatalf("%s is in %d shards, want %d (shards %v)", p, got[p], want, shards)
		}
	}
	if d := weight[0] - weight[1]; d < -10 || d > 10 {
		t.Fatalf("unbalanced: weights %v for %v", weight, shards)
	}
	var again bytes.Buffer
	if err := runPackages(path, "example.com/m/daemon", 1, &again, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(strings.Fields(again.String()), " ") != strings.Join(shards[0], " ") {
		t.Fatal("the split is not deterministic")
	}
}

func TestRunPackagesRefusesABadList(t *testing.T) {
	root := t.TempDir()
	dir := writePkg(t, root, "a", 1)
	for name, body := range map[string]string{
		"no daemon":    "example.com/m/a\t" + dir + "\n",
		"only daemon":  "example.com/m/daemon\t" + dir + "\n",
		"listed twice": "example.com/m/a\t" + dir + "\nexample.com/m/a\t" + dir + "\nexample.com/m/daemon\t" + dir + "\n",
		"no dir":       "example.com/m/a\nexample.com/m/daemon\t" + dir + "\n",
	} {
		path := filepath.Join(root, strings.ReplaceAll(name, " ", "_")+".txt")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runPackages(path, "example.com/m/daemon", 1, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("%s: a bad package list must be refused", name)
		}
	}
}
