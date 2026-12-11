package daemon

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The notice page embeds a URL inside a double-quoted href. htmlLinkify must
// never let a literal '"' reach that attribute (CodeQL go/unsafe-quoting):
// whatever message carries — markup, quotes, a quoted-JSON-shaped error — the
// emitted attribute value cannot terminate early.
func TestHtmlLinkify(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "no url stays text",
			message: "VS Code is still starting…",
			want:    `VS Code is still starting…`,
		},
		{
			name:    "https url is linked",
			message: "see https://example.com/install for the installer",
			want:    `see <a href="https://example.com/install" target="_blank" rel="noopener noreferrer">https://example.com/install</a> for the installer`,
		},
		{
			name:    "url inside parens is trimmed",
			message: "(https://example.com/a)",
			want:    `(<a href="https://example.com/a" target="_blank" rel="noopener noreferrer">https://example.com/a</a>)`,
		},
		{
			name:    "markup is escaped not rendered",
			message: `<img src=x> https://example.com/i`,
			want:    `&lt;img src=x&gt; <a href="https://example.com/i" target="_blank" rel="noopener noreferrer">https://example.com/i</a>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, htmlLinkify(tc.message))
		})
	}
}

// A '"' in message becomes &#34; before the URL token is cut, so it can never
// reach the attribute raw — and the href build percent-encodes '"' again at
// the point of embedding. The emitted <a> tag carries exactly the six '"'
// delimiters of its three attributes; one more means a quote broke through.
func TestHtmlLinkifyQuoteCannotBreakHref(t *testing.T) {
	for _, message := range []string{
		`see https://a"b for details`,
		`{"link":"https://x\"y"}`,
		`https://x/'quoted'`,
		`bad https://a<>&"'`,
	} {
		got := htmlLinkify(message)
		start := strings.Index(got, `<a href="`)
		require.NotEqual(t, -1, start, "message %q", message)
		end := strings.Index(got[start:], `>`)
		require.NotEqual(t, -1, end, "message %q", message)
		tag := got[start : start+end+1]
		assert.Equal(t, 6, strings.Count(tag, `"`), "tag %q for %q", tag, message)
	}
}
