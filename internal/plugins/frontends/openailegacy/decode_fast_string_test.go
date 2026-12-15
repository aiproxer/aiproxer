package openailegacy

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestParseChatContentArenaStringPreservesUnmarshalSemantics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "escape-free", raw: `"plain αβγ"`, want: "plain αβγ"},
		{name: "escape", raw: `"line1\nline2"`, want: "line1\nline2"},
		{name: "embedded quote", raw: `"say \"hi\""`, want: `say "hi"`},
		{name: "unicode escape", raw: `"\u03b1"`, want: "α"},
		{name: "invalid UTF-8", raw: "\"a\xffb\"", want: "a\uFFFDb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parts, err := parseChatContentArena(jsoncodec.RawMessage(tc.raw), nil)
			if err != nil {
				t.Fatalf("parseChatContentArena(%q): %v", tc.raw, err)
			}
			if len(parts) != 1 || parts[0].Text != tc.want {
				t.Fatalf("parseChatContentArena(%q) = %+v, want text %q", tc.raw, parts, tc.want)
			}
		})
	}
	if _, err := parseChatContentArena(jsoncodec.RawMessage(`"   "`), nil); !errors.Is(err, errEmptyChatContent) {
		t.Fatalf("whitespace content error = %v, want %v", err, errEmptyChatContent)
	}
}
