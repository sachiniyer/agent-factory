package config

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestInstancesEnvelopeFastPathMatchesDecodedPath pins #8861's write: for
// every input marshalInstancesEnvelope accepts, the one-pass envelope is the
// same bytes the decode-and-remarshal path writes, and input it cannot
// reproduce exactly falls back to that path rather than writing different
// bytes.
func TestInstancesEnvelopeFastPathMatchesDecodedPath(t *testing.T) {
	type row struct {
		Title  string            `json:"title"`
		ID     string            `json:"id"`
		Prompt string            `json:"prompt,omitempty"`
		Tabs   []map[string]any  `json:"tabs"`
		Empty  []string          `json:"empty"`
		Obj    map[string]string `json:"obj"`
		Nested [][]int           `json:"nested,omitempty"`
		Num    float64           `json:"num"`
		Nil    *string           `json:"nil"`
	}
	marshalled, err := json.Marshal([]row{
		{Title: "a", ID: "1", Prompt: "quote \" backslash \\ tab \t newline \n é 日本 <b> & </b>",
			Tabs: []map[string]any{{"kind": "agent", "n": 1}, {}}, Empty: []string{}, Obj: map[string]string{},
			Nested: [][]int{{}, {1, 2}}, Num: 1.5e-7},
		{Title: "b", ID: "2"},
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		input    string
		wantFast bool
	}{
		{name: "json.Marshal rows", input: string(marshalled), wantFast: true},
		{name: "empty array", input: `[]`, wantFast: true},
		{name: "spaced empty array", input: " [ \n ] ", wantFast: true},
		{name: "whitespace everywhere", input: "\n[ {\"title\" : \"x\" ,\n\t\"a\":[ 1 , 2 ],\"o\":{ }} ,\n {\"title\":\"y\"} ]\n", wantFast: true},
		{name: "scalars", input: `[1, "s", true, null, -0.0, 1E+30]`, wantFast: true},
		{name: "escapes kept verbatim", input: `[{"t":"\u00e9\n\"\\\/\ud83d\ude00 é 😀"}]`, wantFast: true},
		{name: "previous file's rows", input: `[{"t":"\u003cb\u003e \u0026"}]`, wantFast: true},
		{name: "raw html", input: `[{"t":"<b> & </b>"}]`},
		{name: "raw line separator", input: "[{\"t\":\"a b c\"}]"},
		{name: "null", input: `null`},
		{name: "not an array", input: `{"title":"x"}`},
		{name: "invalid", input: `[{"title":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := marshalInstancesEnvelopeDecoded(json.RawMessage(tc.input))
			fast, ok := instancesEnvelopeFromValidArray(json.RawMessage(tc.input))
			require.Equal(t, tc.wantFast, ok, "which path the input takes")
			if ok {
				require.NoError(t, wantErr)
				require.Equal(t, string(want), string(fast), "the one-pass envelope must be byte for byte the decoded path's")
			}
			got, gotErr := marshalInstancesEnvelope(json.RawMessage(tc.input))
			if wantErr != nil {
				require.Error(t, gotErr)
				return
			}
			require.NoError(t, gotErr)
			require.Equal(t, string(want), string(got))
		})
	}
}

// TestLoadRepoInstancesFastPathRoundTrip: a file SaveRepoInstances wrote reads
// back through the proved-current fast path as the same rows, and a legacy
// array-root file still takes the migration path (#8861).
func TestLoadRepoInstancesFastPathRoundTrip(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	rows := `[{"title":"a","id":"1","tabs":[{"kind":"agent"}]},{"title":"b","id":"2","prompt":"\u003cx\u003e"}]`
	require.NoError(t, SaveRepoInstances("repo", json.RawMessage(rows)))
	path, err := RepoInstancesPath("repo")
	require.NoError(t, err)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, ProveJSONSchemaVersion(written, InstancesSchemaVersion))

	raw, err := LoadRepoInstances("repo")
	require.NoError(t, err)
	var got, want []map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	require.NoError(t, json.Unmarshal([]byte(rows), &want))
	require.Equal(t, want, got)

	require.NoError(t, AtomicWriteFile(path, []byte(`[{"title":"old"}]`), 0o644))
	raw, err = LoadRepoInstances("repo")
	require.NoError(t, err)
	require.JSONEq(t, `[{"title":"old"}]`, string(raw))
}
