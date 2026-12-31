package proposal

import (
	"encoding/json"
	"os"
	"testing"
)

// TestCountOpenQuestionsSharedCases pins the daemon's counter to the cases
// web/src/callouts.test.ts also runs countOpenQuestions on, so the per-doc
// count GetProposal sends is the count the Docs tab would get from the text.
func TestCountOpenQuestionsSharedCases(t *testing.T) {
	data, err := os.ReadFile("testdata/question_counts.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name      string `json:"name"`
		Text      string `json:"text"`
		Questions int    `json:"questions"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range cases {
		if got := CountOpenQuestions(c.Text); got != c.Questions {
			t.Errorf("%s: CountOpenQuestions = %d, want %d", c.Name, got, c.Questions)
		}
	}
}
