package openairesponses_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestDecodeCreate_MessageContentStringPreservesUnmarshalSemantics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content []byte
		want    string
	}{
		{name: "escape-free", content: []byte(`"plain αβγ"`), want: "plain αβγ"},
		{name: "escape", content: []byte(`"line1\nline2"`), want: "line1\nline2"},
		{name: "embedded quote", content: []byte(`"say \"hi\""`), want: `say "hi"`},
		{name: "unicode escape", content: []byte(`"\u03b1"`), want: "α"},
		{name: "invalid UTF-8", content: []byte("\"a\xffb\""), want: "a\uFFFDb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"model":"m","input":[{"role":"user","content":` + string(tc.content) + `}]}`)
			decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			items := decoded.Call.Items
			if len(items) != 1 || items[0].Kind != aipapi.ItemKindMessage ||
				len(items[0].Content) != 1 || items[0].Content[0].Text != tc.want {
				t.Fatalf("decoded content = %+v, want text %q", items, tc.want)
			}
		})
	}
}
