package main

// The package split (#8671). Besides its half of the daemon tests, each shard
// runs a share of every other package. The shares are derived on every run,
// never kept by hand: each package weighs as many top-level Test, Example and
// Fuzz functions as its _test.go files declare, and the packages are dealt
// largest first to whichever shard holds less so far. Counting needs no
// compile, and on the CI timings it balanced as well as dealing by the real
// per-package times did.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// testFuncRe matches a top-level test, example or fuzz function. A method
// (`func (s *x) TestY`) is not one: go test runs only top-level functions.
var testFuncRe = regexp.MustCompile(`^func (Test|Example|Fuzz)\w*\(`)

type weightedPackage struct {
	path   string
	weight int
}

// runPackages prints shard's packages, one import path per line, after
// checking that every listed package but exclude lands in exactly one shard.
// listPath holds `go list -f '{{.ImportPath}}<TAB>{{.Dir}}' ./...` output.
func runPackages(listPath, exclude string, shard int, stdout, stderr io.Writer) error {
	if shard != 1 && shard != 2 {
		return fmt.Errorf("-shard must be 1 or 2, got %d", shard)
	}
	pkgs, err := readPackages(listPath, exclude)
	if err != nil {
		return err
	}
	bins, totals := splitPackages(pkgs)
	if err := checkPartition(pkgs, bins); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "testshard: %d packages besides %s; shard 1 has %d (weight %d), shard 2 has %d (weight %d)\n",
		len(pkgs), exclude, len(bins[0]), totals[0], len(bins[1]), totals[1])
	for _, p := range bins[shard-1] {
		fmt.Fprintln(stdout, p)
	}
	return nil
}

// readPackages reads the package list, drops exclude and weighs the rest.
func readPackages(listPath, exclude string) ([]weightedPackage, error) {
	f, err := os.Open(listPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var pkgs []weightedPackage
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		path, dir, ok := strings.Cut(line, "\t")
		if !ok || path == "" || dir == "" {
			return nil, fmt.Errorf("%s: want \"<import path>\\t<dir>\", got %q", listPath, line)
		}
		if seen[path] {
			return nil, fmt.Errorf("package %s is listed twice", path)
		}
		seen[path] = true
		if path == exclude {
			continue
		}
		w, err := countTestFuncs(dir)
		if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, weightedPackage{path: path, weight: w})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if exclude != "" && !seen[exclude] {
		return nil, fmt.Errorf("the package list does not hold %s", exclude)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("the package list holds nothing besides %s", exclude)
	}
	return pkgs, nil
}

// countTestFuncs counts the top-level test, example and fuzz functions in
// dir's _test.go files.
func countTestFuncs(dir string) (int, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return 0, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			if testFuncRe.MatchString(sc.Text()) {
				n++
			}
		}
		err = sc.Err()
		_ = f.Close()
		if err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
	}
	return n, nil
}

// splitPackages deals the packages, heaviest first, to the lighter shard.
// Ties break by import path and then to shard 1, so the split is the same on
// both runners.
func splitPackages(pkgs []weightedPackage) (bins [2][]string, totals [2]int) {
	sorted := append([]weightedPackage(nil), pkgs...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].weight != sorted[j].weight {
			return sorted[i].weight > sorted[j].weight
		}
		return sorted[i].path < sorted[j].path
	})
	for _, p := range sorted {
		i := 0
		if totals[1] < totals[0] {
			i = 1
		}
		bins[i] = append(bins[i], p.path)
		totals[i] += p.weight
	}
	return bins, totals
}

// checkPartition fails unless every package is in exactly one shard.
func checkPartition(pkgs []weightedPackage, bins [2][]string) error {
	count := map[string]int{}
	for _, b := range bins {
		for _, p := range b {
			count[p]++
		}
	}
	for _, p := range pkgs {
		if count[p.path] != 1 {
			return fmt.Errorf("package %s is in %d shards", p.path, count[p.path])
		}
		delete(count, p.path)
	}
	for p := range count {
		return fmt.Errorf("package %s is in a shard but not in the list", p)
	}
	return nil
}
