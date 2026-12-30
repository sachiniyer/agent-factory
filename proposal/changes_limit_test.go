package proposal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// bigText is about n bytes of lines unique to tag, so each edit's patch
// replaces every line of the one before.
func bigText(tag string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%s line %d\n", tag, i)
	}
	return b.String()
}

func marshalSize(t *testing.T, v any) int {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// A session far behind sees every edit, oldest first, over repeated runs, and
// no run prints much more than changesLimit (#8965).
func TestChangesCutOffRunLosesNothing(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA)
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := 0; i < 12; i++ {
		editOnDisk(t, s, "p", "goals.md", bigText(fmt.Sprintf("edit %d", i), 4<<10))
		cp, err := s.Checkpoint(sessB)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, cp.Commit)
	}
	editOnDisk(t, s, "p", "api.md", "the user's own edit\n")

	var got []string
	runs := 0
	for {
		runs++
		if runs > len(want)+2 {
			t.Fatalf("changes never caught up after %d runs", runs)
		}
		c := mustChanges(t, s, sessA)
		if size := marshalSize(t, c); size > changesLimit+1024 {
			t.Fatalf("run %d printed %d bytes, over the %d limit", runs, size, changesLimit)
		}
		for _, e := range c.Edits {
			got = append(got, e.Commit)
			if e.Truncated {
				t.Fatalf("edit %s fits on its own and must not be truncated", e.Commit)
			}
		}
		if c.Remaining == 0 {
			if c.Next != "" {
				t.Fatalf("next = %q with nothing remaining", c.Next)
			}
			head, _ := s.head()
			if c.To != head {
				t.Fatalf("last run to = %s, want HEAD %s", c.To, head)
			}
			if user := c.Edits[len(c.Edits)-1]; user.Author != AuthorExternal || !strings.Contains(user.Patch, "the user's own edit") {
				t.Fatalf("last edit = %+v, want the user's own edit", user)
			}
			break
		}
		if runs == 1 && len(c.Edits) == 0 {
			t.Fatal("a cut run must show at least one edit")
		}
		if c.To != c.Edits[len(c.Edits)-1].Commit {
			t.Fatalf("cut run to = %s, want the last edit shown %s", c.To, c.Edits[len(c.Edits)-1].Commit)
		}
		if !strings.Contains(c.Next, "run af proposal changes again") {
			t.Fatalf("cut run next = %q, want it to say to run again", c.Next)
		}
	}
	if runs < 2 {
		t.Fatal("about 100 KB of edits must not fit in one run")
	}
	got = got[:len(got)-1] // the user's edit, checked above
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("runs showed %d edits %v, want each of %d once in order %v", len(got), got, len(want), want)
	}
	if c := mustChanges(t, s, sessA); len(c.Edits) != 0 || c.Remaining != 0 {
		t.Fatalf("after catching up, changes = %+v, want nothing", c)
	}
}

// A single edit bigger than the limit still gets through, cut short and
// flagged, and the edit after it waits for the next run.
func TestChangesOversizedEdit(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA)
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	editOnDisk(t, s, "p", "goals.md", bigText("huge", 100<<10))
	big, err := s.Checkpoint(sessB)
	if err != nil {
		t.Fatal(err)
	}
	editOnDisk(t, s, "p", "api.md", "small\n")

	c := mustChanges(t, s, sessA)
	if len(c.Edits) != 1 || c.Edits[0].Commit != big.Commit {
		t.Fatalf("edits = %+v, want only the oversized edit %s", c.Edits, big.Commit)
	}
	e := c.Edits[0]
	if !e.Truncated || len(e.Patch) == 0 || len(e.Patch) > changesLimit {
		t.Fatalf("oversized edit truncated=%v patch=%d bytes, want a truncated patch under %d", e.Truncated, len(e.Patch), changesLimit)
	}
	if size := marshalSize(t, c); size > changesLimit+1024 {
		t.Fatalf("printed %d bytes, over the %d limit", size, changesLimit)
	}
	if c.To != big.Commit || c.Remaining != 1 {
		t.Fatalf("to=%s remaining=%d, want %s and 1", c.To, c.Remaining, big.Commit)
	}
	if !strings.Contains(c.Next, "cut short") || !strings.Contains(c.Next, "run af proposal changes again") {
		t.Fatalf("next = %q, want it to say the patch was cut and to run again", c.Next)
	}

	c = mustChanges(t, s, sessA)
	if len(c.Edits) != 1 || c.Edits[0].Truncated || !strings.Contains(c.Edits[0].Patch, "+small") || c.Remaining != 0 || c.Next != "" {
		t.Fatalf("second run = %+v, want only the small edit, whole", c)
	}
}

// When everything fits, the output is what it was before the limit: every
// edit, the cursor at HEAD, and none of the new fields.
func TestChangesUnchangedWhenEverythingFits(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA)
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	editOnDisk(t, s, "p", "api.md", "B edit\n")
	if _, err := s.Checkpoint(sessB); err != nil {
		t.Fatal(err)
	}
	editOnDisk(t, s, "p", "goals.md", "user edit\n")

	c := mustChanges(t, s, sessA)
	head, _ := s.head()
	if len(c.Edits) != 2 || c.To != head {
		t.Fatalf("changes = %+v, want both edits up to HEAD %s", c, head)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 4 {
		t.Fatalf("output keys = %s, want only slug, from, to and edits", b)
	}
	for _, e := range []string{`"remaining"`, `"next"`, `"truncated"`} {
		if strings.Contains(string(b), e) {
			t.Fatalf("output %s carries %s", b, e)
		}
	}
}
