package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The two regexes must select exactly the strings below the cut and at or
// after it, for names near it (shared prefixes, proper prefixes, one byte off)
// and random identifiers. Together they cover every name once.
func TestShardRegexesMatchByteOrder(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_"
	rng := rand.New(rand.NewSource(8671))
	ident := func() string {
		var b strings.Builder
		b.WriteString([]string{"Test", "Example", "Fuzz", "Benchmark"}[rng.Intn(4)])
		for i := rng.Intn(30); i >= 0; i-- {
			b.WriteByte(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	cuts := []string{"TestResumeLimitedSessions_AutoSwap", "TestM", "Test_", "TestZzz9"}
	for i := 0; i < 20; i++ {
		cuts = append(cuts, ident())
	}
	for _, cut := range cuts {
		lt := regexp.MustCompile(lessThanRegex(cut))
		ge := regexp.MustCompile(atLeastRegex(cut))
		probes := []string{cut, cut + "A", cut + "_x"}
		for i := 1; i < len(cut); i++ {
			probes = append(probes, cut[:i], cut[:i]+"0", cut[:i]+"z", cut[:i]+"_")
		}
		for i := 0; i < 2000; i++ {
			probes = append(probes, ident())
		}
		for _, p := range probes {
			if got, want := lt.MatchString(p), p < cut; got != want {
				t.Fatalf("cut %q, name %q: shard 1 regex says %v, byte order says %v", cut, p, got, want)
			}
			if got, want := ge.MatchString(p), p >= cut; got != want {
				t.Fatalf("cut %q, name %q: shard 2 regex says %v, byte order says %v", cut, p, got, want)
			}
		}
	}
}

// Every name lands in exactly one shard, and the shards are about equal.
func TestSplitNamesCoversEveryNameOnce(t *testing.T) {
	names := []string{"TestB", "TestA", "ExampleX", "TestC_sub", "TestC", "FuzzY", "TestD"}
	s, err := splitNames(names)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameSet(append(append([]string{}, s.first...), s.second...), names); err != nil {
		t.Fatalf("union is not the list: %v", err)
	}
	for _, n := range s.first {
		for _, m := range s.second {
			if n == m {
				t.Fatalf("%s is in both shards", n)
			}
		}
	}
	if d := len(s.first) - len(s.second); d < -1 || d > 1 {
		t.Fatalf("unbalanced: %d and %d", len(s.first), len(s.second))
	}
	if _, err := splitNames([]string{"TestA", "TestA", "TestB"}); err == nil {
		t.Fatal("a duplicated name must be refused")
	}
	if _, err := splitNames([]string{"TestA"}); err == nil {
		t.Fatal("one test cannot be split")
	}
}

// run checks go test's own shard 1 selection against the split, so a
// disagreement between our regex and the testing package's matcher fails the
// job instead of silently dropping tests.
func TestRunChecksGoTestsOwnSelection(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	all := write("all.txt", "TestA\nTestB\nTestC\nTestD\nok  \tgithub.com/x/daemon\t0.012s\n")
	var out, errOut bytes.Buffer
	if err := run(all, 1, "", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != lessThanRegex("TestC") {
		t.Fatalf("shard 1 regex %q", got)
	}
	out.Reset()
	if err := run(all, 2, "", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != atLeastRegex("TestC") {
		t.Fatalf("shard 2 regex %q", got)
	}
	good := write("good.txt", "TestA\nTestB\nok  \tgithub.com/x/daemon\t0.010s\n")
	if err := run(all, 1, good, &out, &errOut); err != nil {
		t.Fatalf("matching selection refused: %v", err)
	}
	good2 := write("good2.txt", "TestC\nTestD\nok  \tgithub.com/x/daemon\t0.010s\n")
	if err := run(all, 2, good2, &out, &errOut); err != nil {
		t.Fatalf("matching shard 2 selection refused: %v", err)
	}
	bad := write("bad.txt", "TestA\nok  \tgithub.com/x/daemon\t0.010s\n")
	if err := run(all, 1, bad, &out, &errOut); err == nil {
		t.Fatal("a selection missing TestB must fail: TestB would run in neither shard")
	}
	if err := run(all, 3, "", &out, &errOut); err == nil {
		t.Fatal("there are only two shards")
	}
}

// A mismatch names the first few tests and counts the rest, so a selection
// that is wrong by thousands of tests still fits on a readable line.
func TestSameSetCapsItsError(t *testing.T) {
	var want []string
	for i := 0; i < 2000; i++ {
		want = append(want, fmt.Sprintf("Test%04d", i))
	}
	err := sameSet([]string{"TestExtra"}, want)
	if err == nil {
		t.Fatal("a different set must be reported")
	}
	msg := err.Error()
	if len(msg) > 300 {
		t.Fatalf("the error is %d bytes; it should list a few names and count the rest: %s", len(msg), msg)
	}
	for _, part := range []string{"2000 missing", "[Test0000 Test0001 Test0002 Test0003 Test0004] and 1995 more", "1 unexpected [TestExtra]"} {
		if !strings.Contains(msg, part) {
			t.Fatalf("error %q does not say %q", msg, part)
		}
	}
}
