package openresponses

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSplitStreamControlErrorTexts pins the scanner rewrite's per-phase
// error texts to the previous streaming-decoder walk.
func TestSplitStreamControlErrorTexts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "empty", body: ``, wantErr: "invalid stream control"},
		{name: "non-object", body: `[1,2]`, wantErr: "request must be an object"},
		{name: "duplicate stream", body: `{"stream":true,"stream":false}`, wantErr: `duplicate request field "stream"`},
		{name: "truncated stream literal", body: `{"stream":tru}`, wantErr: `invalid request field "stream"`},
		{name: "trailing value", body: `{"stream":true} false`, wantErr: "trailing request data"},
		{name: "trailing garbage", body: `{"stream":true} garbage`, wantErr: "trailing request data"},
		{name: "unterminated object", body: `{"stream":true`, wantErr: "invalid request object"},
		{name: "lone open brace", body: `{`, wantErr: "invalid request object"},
		{name: "unterminated member", body: `{"x":1`, wantErr: "invalid request object"},
		{name: "eof in stream literal", body: `{"stream":tru`, wantErr: `invalid request field "stream"`},
		{name: "eof at stream value", body: `{"stream":`, wantErr: `invalid request field "stream"`},
		{name: "eof in string value", body: `{"input":"unterminated`, wantErr: `invalid request field "input"`},
		{name: "eof in array value", body: `{"input":[`, wantErr: `invalid request field "input"`},
		{name: "eof in nested object value", body: `{"input":{"x":1`, wantErr: `invalid request field "input"`},
		{name: "unfinished key", body: `{"`, wantErr: "invalid request field"},
		{name: "mismatched closer", body: `{]`, wantErr: "invalid request object"},
		{name: "mismatched closer after member", body: `{"stream":true]}`, wantErr: "invalid request object"},
		{name: "non-boolean stream", body: `{"stream":"yes"}`, wantErr: "stream must be a boolean"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := splitStreamControl([]byte(tc.body))
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
