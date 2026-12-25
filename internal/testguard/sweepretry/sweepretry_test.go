package sweepretry

import (
	"fmt"
	"testing"
)

// fakeT records Until's verdict; Fatalf stops the call as testing's does.
type fakeT struct {
	testing.TB
	fatal string
}

type stop struct{}

func (f *fakeT) Helper()                        {}
func (f *fakeT) Logf(string, ...any)            {}
func (f *fakeT) Fatalf(format string, a ...any) { f.fatal = fmt.Sprintf(format, a...); panic(stop{}) }

// run calls Until over a scripted sequence of sweep results: a result >= 0
// is an answer when it is 1, a stated reason when it is 0, and -1 is a
// complete scan with the wrong answer.
func run(script []int) (sweeps int, fatal string) {
	f := &fakeT{}
	defer func() {
		if r := recover(); r != nil && r != (stop{}) {
			panic(r)
		}
	}()
	defer func() { fatal = f.fatal }()
	Until(f, func() int {
		r := script[min(sweeps, len(script)-1)]
		sweeps++
		return r
	}, func(r int) bool { return r == 1 }, func(r int) string {
		if r == 0 {
			return "unsettled"
		}
		return ""
	})
	return sweeps, ""
}

func TestUntil(t *testing.T) {
	pause = 0
	if n, fatal := run([]int{0, 0, 1}); fatal != "" || n != 3 {
		t.Fatalf("a stated reason must be retried until the answer: %d sweeps, %q", n, fatal)
	}
	if n, fatal := run([]int{0, -1, 1}); fatal == "" || n != 2 {
		t.Fatalf("a complete scan with the wrong answer must fail at once: %d sweeps, %q", n, fatal)
	}
	if n, fatal := run([]int{0}); fatal == "" || n != Attempts {
		t.Fatalf("a sweep that never answers must fail at the bound: %d sweeps, %q", n, fatal)
	}
}
