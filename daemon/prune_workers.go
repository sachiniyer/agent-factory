package daemon

import (
	"context"
	"sync"
	"sync/atomic"
)

// pruneDryRunWorkers is how many archived rows a dry run judges at once
// (#8988). Each verdict is a dozen short git commands and a disk walk, ~90 ms a
// row on a 1,000-worktree repository, and `af sessions prune` is run by hand,
// so four git processes for the length of one scan is the agreed bound. Fixed,
// not a config key. Apply's re-judgments and deletes stay serial.
const pruneDryRunWorkers = 4

// pruneRowVerdict is one row's answer, held at the row's index so the merge
// can replay the enumeration order.
type pruneRowVerdict struct {
	entry  PruneCandidate
	listed bool // entry is a candidate
	skip   *PruneSkippedEntry
	warns  []string
}

// runPruneVerdicts calls judge(i) for every row on up to workers goroutines
// and returns how many rows were judged. It stops handing out rows once ctx
// ends. Every check a verdict runs is safe to run across rows at once — the
// busy check takes m.mu, the listing memo has its own lock, and the bounded
// probes' single-flight maps join or refuse by path — except one: the disk
// walk's single-flight refuses a second walk of a root that is still being
// measured, so two rows recording the same worktree path would turn the second
// into a "previous measurement is still running" warning. Rows that share a
// worktree path are therefore judged afterwards, one at a time.
func runPruneVerdicts(ctx context.Context, workers int, rows []pruneRow, judge func(int)) int {
	seen := make(map[string]int, len(rows))
	for _, row := range rows {
		if wt := row.instance.ToInstanceData().Worktree.WorktreePath; wt != "" {
			seen[wt]++
		}
	}
	var parallel, serial []int
	for i, row := range rows {
		if seen[row.instance.ToInstanceData().Worktree.WorktreePath] > 1 {
			serial = append(serial, i)
		} else {
			parallel = append(parallel, i)
		}
	}
	var judged atomic.Int64
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < max(1, min(workers, len(parallel))); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				judge(i)
				judged.Add(1)
			}
		}()
	}
dispatch:
	for _, i := range parallel {
		// A departed client stops the hand-out at once, even while every
		// worker is still inside a bounded probe. The Err check comes first
		// because select picks at random when a worker is also ready.
		if ctx.Err() != nil {
			break
		}
		select {
		case work <- i:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(work)
	wg.Wait()
	for _, i := range serial {
		if ctx.Err() != nil {
			break
		}
		judge(i)
		judged.Add(1)
	}
	return int(judged.Load())
}
