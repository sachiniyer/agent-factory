// Command testshard splits one package's tests into two CI shards (#8671).
//
// The split is derived on every run from `go test -list` output, never kept
// by hand: the sorted names are cut at their median, M. Shard 1 runs every
// name that sorts before M, and shard 2 every name that sorts at or after it,
// each with its own `go test -run` regex. The two regexes split every possible
// name, so a test added later lands in exactly one shard by construction.
//
// Each regex is built from M alone, so it stays a few kilobytes however many
// tests there are. Listing the names instead would pass a single argument near
// Linux's 128 KiB limit for one argv string. Both shards use -run rather than
// one using -skip because `go test -list` ignores -skip, and -list is how a
// shard checks go test's own selection.
//
// Usage:
//
//	testshard -list all.txt -shard N                 print shard N's -run regex, after checking the split
//	testshard -list all.txt -shard N -selected got   also check go test's own selection for shard N
//	testshard -packages pkgs.txt -exclude P -shard N print shard N's share of every package but P
//
// all.txt is `go test -list '.*' <pkg>` output. got is
// `go test -list <regex> <pkg>` output for shard N's regex: the names go test
// itself selects. The check fails unless that set is exactly shard N's names,
// so between them the two shards run every listed test exactly once.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
)

func main() {
	list := flag.String("list", "", "file holding `go test -list '.*'` output for the package")
	shard := flag.Int("shard", 0, "which shard's regex (or packages) to print: 1 or 2")
	selected := flag.String("selected", "", "optional file holding `go test -list <regex>` output: go test's own selection for -shard")
	packages := flag.String("packages", "", "file holding `go list -f '{{.ImportPath}}<TAB>{{.Dir}}' ./...` output: print -shard's share of the packages instead (packages.go)")
	exclude := flag.String("exclude", "", "with -packages: the package split by test instead (daemon), left out of the package split")
	flag.Parse()
	var err error
	if *packages != "" {
		err = runPackages(*packages, *exclude, *shard, os.Stdout, os.Stderr)
	} else {
		err = run(*list, *shard, *selected, os.Stdout, os.Stderr)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "testshard:", err)
		os.Exit(1)
	}
}

func run(listPath string, shard int, selectedPath string, stdout, stderr io.Writer) error {
	if shard != 1 && shard != 2 {
		return fmt.Errorf("-shard must be 1 or 2, got %d", shard)
	}
	all, err := readNames(listPath)
	if err != nil {
		return err
	}
	split, err := splitNames(all)
	if err != nil {
		return err
	}
	expr, names := split.firstRegex, split.first
	if shard == 2 {
		expr, names = split.secondRegex, split.second
	}
	if selectedPath != "" {
		got, err := readNames(selectedPath)
		if err != nil {
			return err
		}
		if err := sameSet(got, names); err != nil {
			return fmt.Errorf("go test's selection for shard %d differs from the split: %w", shard, err)
		}
	}
	fmt.Fprintf(stderr, "testshard: %d tests; shard 1 has %d (names before %s), shard 2 has %d\n",
		len(all), len(split.first), split.cut, len(split.second))
	fmt.Fprintln(stdout, expr)
	return nil
}

// shardSplit is one package's split: shard 1 runs `-run firstRegex`, shard 2
// runs `-run secondRegex`.
type shardSplit struct {
	cut                     string // the median name: the first name of shard 2
	firstRegex, secondRegex string
	first, second           []string
}

// splitNames cuts the names at their median and checks that each name
// matches exactly one of the two regexes, the one on its side of the cut, so
// the shards are disjoint and together hold every name.
func splitNames(names []string) (shardSplit, error) {
	if len(names) < 2 {
		return shardSplit{}, fmt.Errorf("need at least 2 tests to split, got %d", len(names))
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			return shardSplit{}, fmt.Errorf("test %s is listed twice", sorted[i])
		}
	}
	cut := sorted[len(sorted)/2]
	s := shardSplit{cut: cut, firstRegex: lessThanRegex(cut), secondRegex: atLeastRegex(cut)}
	lt, err := regexp.Compile(s.firstRegex)
	if err != nil {
		return shardSplit{}, fmt.Errorf("compile %q: %w", s.firstRegex, err)
	}
	ge, err := regexp.Compile(s.secondRegex)
	if err != nil {
		return shardSplit{}, fmt.Errorf("compile %q: %w", s.secondRegex, err)
	}
	for _, n := range sorted {
		if lt.MatchString(n) != (n < cut) || ge.MatchString(n) != (n >= cut) {
			return shardSplit{}, fmt.Errorf("a shard regex disagrees with the cut on %s", n)
		}
		if n < cut {
			s.first = append(s.first, n)
		} else {
			s.second = append(s.second, n)
		}
	}
	if len(s.first) == 0 || len(s.second) == 0 {
		return shardSplit{}, fmt.Errorf("a shard is empty (%d and %d)", len(s.first), len(s.second))
	}
	return s, nil
}

// lessThanRegex matches exactly the strings that sort before cut, byte by
// byte. A string is before cut when it is a proper prefix of cut, or when, at
// the first byte where they differ, its byte is smaller. Each alternative
// spells one of those cases: a literal prefix of cut, then either the end of
// the string or a byte below cut's next byte.
func lessThanRegex(cut string) string {
	var alts []string
	for i := 0; i < len(cut); i++ {
		prefix := regexp.QuoteMeta(cut[:i])
		if i > 0 {
			alts = append(alts, prefix+"$")
		}
		if b := cut[i]; b > 0 {
			alts = append(alts, fmt.Sprintf(`%s[\x00-\x%02x]`, prefix, b-1))
		}
	}
	return "^(?:" + strings.Join(alts, "|") + ")"
}

// atLeastRegex matches exactly the strings that sort at or after cut: cut
// itself or anything it prefixes, or a string that, at the first byte where it
// differs from cut, has a larger byte.
func atLeastRegex(cut string) string {
	alts := []string{regexp.QuoteMeta(cut)}
	for i := 0; i < len(cut); i++ {
		if b := cut[i]; b < 0x7f {
			alts = append(alts, fmt.Sprintf(`%s[\x%02x-\x{10FFFF}]`, regexp.QuoteMeta(cut[:i]), b+1))
		}
	}
	return "^(?:" + strings.Join(alts, "|") + ")"
}

// readNames reads `go test -list` output: one name per line, then the
// trailing `ok <pkg> <time>` line, which is not a name.
func readNames(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var names []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "ok ") || strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "?") {
			continue
		}
		if strings.ContainsAny(line, " \t") {
			return nil, fmt.Errorf("%s: unexpected line %q", path, line)
		}
		names = append(names, line)
	}
	return names, sc.Err()
}

// sameSet reports how two name lists differ as sets.
func sameSet(got, want []string) error {
	in := map[string]bool{}
	for _, n := range got {
		in[n] = true
	}
	var missing, extra []string
	for _, n := range want {
		if !in[n] {
			missing = append(missing, n)
		}
		delete(in, n)
	}
	for n := range in {
		extra = append(extra, n)
	}
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("%d missing %s, %d unexpected %s", len(missing), firstNames(missing), len(extra), firstNames(extra))
	}
	return nil
}

// errorNames caps how many names a mismatch lists: a broken selection can
// differ by thousands of tests, and one log line of all of them helps nobody
// (#8839 review).
const errorNames = 5

// firstNames lists up to errorNames names, saying how many it left out.
func firstNames(names []string) string {
	if len(names) <= errorNames {
		return fmt.Sprintf("%v", names)
	}
	return fmt.Sprintf("%v and %d more", names[:errorNames], len(names)-errorNames)
}
