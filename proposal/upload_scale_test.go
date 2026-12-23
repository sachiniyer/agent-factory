package proposal

import (
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
)

// The size #8654 names: a couple of dozen docs, one a table of about a
// thousand long rows, and about 20 off-box sessions checkpointing at once from
// the same base. Every edit must either land or come back as a conflict that
// carries it — none may be lost — and the log line reports how often rows
// close together conflicted, the number that decides on row-level merging.
func TestUploadAtProposalScale(t *testing.T) {
	const (
		docs      = 24
		rows      = 1000
		sessions  = 20
		rowsEach  = 3
		rowLength = 240
	)
	s, _ := newTestStore(t)
	names := make([]string, docs)
	for i := range names {
		names[i] = fmt.Sprintf("doc-%02d", i)
	}
	ids := make([]string, sessions)
	for i := range ids {
		ids[i] = fmt.Sprintf("%08x-0000-4000-8000-%012x", i+1, i+1)
	}
	startAttached(t, s, "p", ids[0], names...)
	for _, id := range ids[1:] {
		if err := s.Attach("p", id); err != nil {
			t.Fatal(err)
		}
	}
	var table strings.Builder
	table.WriteString("| row | text |\n|---|---|\n")
	for r := 0; r < rows; r++ {
		fmt.Fprintf(&table, "| %d | %s |\n", r, strings.Repeat(string(rune('a'+r%26)), rowLength))
	}
	if _, _, err := s.Write("p", names[0], table.String(), Committer{Author: AuthorHuman}); err != nil {
		t.Fatal(err)
	}
	base := mustHead(t, s)
	baseTable := docAtHead(t, s, "p/"+docFile(names[0]))

	// Each session edits its own rows of the table, and its own doc.
	rng := rand.New(rand.NewSource(8654))
	taken := map[int]bool{}
	edits := make([]map[int]string, sessions)
	for i := range edits {
		edits[i] = map[int]string{}
		for len(edits[i]) < rowsEach {
			r := rng.Intn(rows)
			if taken[r] {
				continue
			}
			taken[r] = true
			edits[i][r] = fmt.Sprintf("| %d | edited by session %d |\n", r, i)
		}
	}
	apply := func(text string, i int) string {
		ls := strings.SplitAfter(text, "\n")
		for r, line := range edits[i] {
			for j, l := range ls {
				if strings.HasPrefix(l, fmt.Sprintf("| %d | ", r)) {
					ls[j] = line
				}
			}
		}
		return strings.Join(ls, "")
	}

	results := make([]*Checkpoint, sessions)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cp, err := s.CheckpointUpload(ids[i], "", []DocUpload{
				{Doc: names[0], Text: apply(baseTable, i), Base: base},
				{Doc: names[1+i%(docs-1)], Text: fmt.Sprintf("notes of session %d\n", i), Base: base},
			})
			if err != nil {
				t.Errorf("session %d: %v", i, err)
				return
			}
			results[i] = cp
		}(i)
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}

	counts := map[UploadStatus]int{}
	var conflicted []int
	for i, cp := range results {
		tableRes, other := cp.Docs[0], cp.Docs[1]
		counts[tableRes.Status]++
		if other.Status != UploadSaved {
			t.Errorf("session %d: its own doc = %s, want saved", i, other.Status)
		}
		if tableRes.Status == UploadConflict {
			conflicted = append(conflicted, i)
			for _, line := range edits[i] {
				if !strings.Contains(tableRes.Text, line) {
					t.Errorf("session %d: the conflict text lost its edit %q", i, line)
				}
			}
		}
	}
	t.Logf("table checkpoints from %d sessions at one base: %d saved, %d merged, %d conflicted (%d%%)",
		sessions, counts[UploadSaved], counts[UploadMerged], counts[UploadConflict], 100*counts[UploadConflict]/sessions)

	// Each conflicted session resolves on the version it was handed and
	// checkpoints again (a resolution can itself meet a neighbour's, so it
	// retries on the next version handed back); then every session's every
	// edit is in the table.
	for _, i := range conflicted {
		r := results[i].Docs[0]
		for attempt := 0; r.Status == UploadConflict; attempt++ {
			if attempt == sessions {
				t.Fatalf("session %d: still conflicting after %d resolutions", i, attempt)
			}
			cp, err := s.CheckpointUpload(ids[i], "", []DocUpload{{Doc: names[0], Text: apply(r.Theirs, i), Base: r.Base}})
			if err != nil {
				t.Fatal(err)
			}
			r = cp.Docs[0]
		}
		if r.Status != UploadSaved && r.Status != UploadMerged {
			t.Fatalf("session %d: resolving on the handed version = %s", i, r.Status)
		}
	}
	final := docAtHead(t, s, "p/"+docFile(names[0]))
	for i := range edits {
		for _, line := range edits[i] {
			if !strings.Contains(final, line) {
				t.Errorf("session %d: edit %q is missing from the table", i, strings.TrimSpace(line))
			}
		}
	}
	if got := strings.Count(final, "\n"); got != strings.Count(baseTable, "\n") {
		t.Errorf("the table has %d lines, want %d", got, strings.Count(baseTable, "\n"))
	}
}
