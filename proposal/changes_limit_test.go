package proposal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/apiproto"
)

// printedLimit is what the whole printed reply must stay under: some agent
// shells cut at 30,000 characters (#8965).
const printedLimit = 28_000

// printedSizes is what af proposal changes prints for c, both ways: plain, as
// jsonOut indents it, and under --json, as the envelope does; each with every
// doc of the proposal as a working copy's "kept" list.
func printedSizes(t *testing.T, s *Store, c *Changes) (plain, envelope int) {
	t.Helper()
	docs, err := s.Docs(c.Slug)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	kept := []string{}
	for _, d := range docs {
		kept = append(kept, d+".md")
	}
	out["kept"] = kept
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		t.Fatal(err)
	}
	env, err := apiproto.MarshalIndented(apiproto.Success(out))
	if err != nil {
		t.Fatal(err)
	}
	return buf.Len(), len(env) + 1
}

func checkPrinted(t *testing.T, s *Store, c *Changes) {
	t.Helper()
	plain, envelope := printedSizes(t, s, c)
	if plain > printedLimit || envelope > printedLimit {
		t.Fatalf("printed %d bytes plain and %d under --json, want both under %d", plain, envelope, printedLimit)
	}
}

// A session far behind on many small edits sees every one, oldest first, over
// repeated runs, and no run prints past the limit (#8965).
func TestChangesCutOffRunLosesNothing(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA)
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := 0; i < 150; i++ {
		editOnDisk(t, s, "p", "goals.md", fmt.Sprintf("edit %d\n", i))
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
		checkPrinted(t, s, c)
		if len(c.Edits) == 0 {
			t.Fatalf("run %d showed no edit", runs)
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
		if c.To != c.Edits[len(c.Edits)-1].Commit {
			t.Fatalf("cut run to = %s, want the last edit shown %s", c.To, c.Edits[len(c.Edits)-1].Commit)
		}
		if !strings.Contains(c.Next, "run af proposal changes again") {
			t.Fatalf("cut run next = %q, want it to say to run again", c.Next)
		}
	}
	if runs < 2 {
		t.Fatal("150 edits must not fit in one run")
	}
	got = got[:len(got)-1] // the user's edit, checked above
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("runs showed %d edits, want each of %d once in order", len(got), len(want))
	}
	if c := mustChanges(t, s, sessA); len(c.Edits) != 0 || c.Remaining != 0 {
		t.Fatalf("after catching up, changes = %+v, want nothing", c)
	}
}

// A single edit bigger than the limit still gets through, cut short and
// flagged, and the edit after it waits for the next run. Its patch is all
// characters JSON escapes, so the printed reply is several times the patch.
func TestChangesOversizedEdit(t *testing.T) {
	s, _ := newTestStore(t)
	startAttached(t, s, "p", sessA)
	if err := s.Attach("p", sessB); err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for text.Len() < 40<<10 {
		text.WriteString("<&>\"\\\x01\t<&>\"\\\x02\n")
	}
	editOnDisk(t, s, "p", "goals.md", text.String())
	big, err := s.Checkpoint(sessB)
	if err != nil {
		t.Fatal(err)
	}
	editOnDisk(t, s, "p", "api.md", "small\n")

	c := mustChanges(t, s, sessA)
	if len(c.Edits) != 1 || c.Edits[0].Commit != big.Commit {
		t.Fatalf("edits = %+v, want only the oversized edit %s", c.Edits, big.Commit)
	}
	checkPrinted(t, s, c)
	e := c.Edits[0]
	if !e.Truncated || !strings.Contains(e.Patch, "+<&>") {
		t.Fatalf("oversized edit truncated=%v patch=%d bytes, want a partial patch", e.Truncated, len(e.Patch))
	}
	if c.To != big.Commit || c.Remaining != 1 {
		t.Fatalf("to=%s remaining=%d, want %s and 1", c.To, c.Remaining, big.Commit)
	}
	for _, w := range []string{"partial", "current text", s.SlugPath("p"), "run af proposal changes again"} {
		if !strings.Contains(c.Next, w) {
			t.Fatalf("next = %q, want it to say %q", c.Next, w)
		}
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
