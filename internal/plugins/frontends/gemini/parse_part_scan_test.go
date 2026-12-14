package gemini

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// Boundary probes for the byte-scan fast path in parsePart (PR #3020).
// The scanner must decline to the historical scanner/map decode for
// every spelling it cannot decide exactly; a missed folded variant
// would let the struct decode's case-insensitive matching accept keys
// the map decode rejects.
func TestParsePartScanBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		kind    aipapi.PartKind
		text    string
	}{
		{
			name:    "folded TEXT variant rejected",
			raw:     `{"TEXT":"hi"}`,
			wantErr: true,
		},
		{
			name:    "folded variant at eighth key rejected",
			raw:     `{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"TEXT":"hi"}`,
			wantErr: true,
		},
		{
			name:    "folded variant at ninth key rejected via fallback scanner",
			raw:     `{"a":1,"b":2,"c":3,"d":4,"e":5,"f":6,"g":7,"h":8,"TEXT":"hi"}`,
			wantErr: true,
		},
		{
			name: "escaped key spelling decodes exactly",
			raw:  `{"t\u0065xt":"hi"}`,
			kind: aipapi.PartText, text: "hi",
		},
		{
			name: "duplicate exact text keys last wins",
			raw:  `{"text":"first","text":"second"}`,
			kind: aipapi.PartText, text: "second",
		},
		{
			name: "escaped text value decodes via unmarshal",
			raw:  `{"text":"a\nb\t\"q\""}`,
			kind: aipapi.PartText, text: "a\nb\t\"q\"",
		},
		{
			name:    "empty object rejected",
			raw:     `{}`,
			wantErr: true,
		},
		{
			name:    "folded inlineData variant rejected",
			raw:     `{"INLINEDATA":{"mimeType":"image/png","data":"aGk="}}`,
			wantErr: true,
		},
		{
			name: "nested brackets and quotes in args string",
			raw:  `{"functionCall":{"name":"f","args":{"s":"}]{[\"x","n":[1,{"a":2}]}}}`,
			kind: aipapi.PartJSON,
		},
		{
			name: "valid multibyte text fast path",
			raw:  `{"text":"αβγ δεζ"}`,
			kind: aipapi.PartText, text: "αβγ δεζ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			part, err := parsePart(jsoncodec.RawMessage(tc.raw))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.kind, part.Kind)
			if tc.text != "" {
				require.Equal(t, tc.text, part.Text)
			}
			if tc.kind == aipapi.PartJSON {
				require.Equal(t, "f", part.ToolName)
				require.Contains(t, string(part.Content), `}]{[\"x`)
			}
		})
	}
}

// Invalid UTF-8 in an escape-free text token must keep the
// authoritative unmarshal's U+FFFD replacement semantics; the fast
// path must decline instead of returning the raw bytes as a string.
func TestParsePartInvalidUTF8TextReplacement(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"text":"a` + "\xff" + ` b"}`)
	part, err := parsePart(jsoncodec.RawMessage(raw))
	require.NoError(t, err)
	require.Equal(t, aipapi.PartText, part.Kind)
	require.Equal(t, "a\uFFFD b", part.Text)
}

// A folded variant hiding behind a nested value whose strings contain
// braces must still be detected (depth/string skipping in the scan).
// If the scan missed TEXT, the struct decode would accept it via
// case-insensitive field matching and return a text part.
func TestParsePartFoldedAfterNestedValue(t *testing.T) {
	t.Parallel()
	raw := `{"meta":{"s":"}][{"},"TEXT":"hi"}`
	_, err := parsePart(jsoncodec.RawMessage(raw))
	require.Error(t, err)
}

func TestFastRawJSONStringDeclines(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`"plain"`,
		`"αβγ"`,
		`""`,
	} {
		_, ok := fastRawJSONString([]byte(raw))
		require.True(t, ok, raw)
	}
	for _, raw := range []string{
		`"esc\nape"`,
		`"quo\"te"`,
		"\"ctrl\x01\"",
		`123`,
		`"unterminated`,
	} {
		_, ok := fastRawJSONString([]byte(raw))
		require.False(t, ok, raw)
	}
	// Invalid UTF-8 declines so unmarshal replacement semantics apply.
	_, ok := fastRawJSONString([]byte("\"a\xffb\""))
	require.False(t, ok)
}
