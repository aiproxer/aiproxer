package jsoncodec_test

import (
	stdjson "encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestMarshalIndentParity(t *testing.T) {
	t.Parallel()

	type nested struct {
		Label string            `json:"label"`
		Meta  map[string]string `json:"meta,omitempty"`
	}
	value := struct {
		Model  string               `json:"model"`
		Stream bool                 `json:"stream"`
		Num    jsoncodec.Number     `json:"num"`
		Raw    jsoncodec.RawMessage `json:"raw"`
		Items  []nested             `json:"items"`
		Esc    string               `json:"esc"`
		Zero   int                  `json:"zero,omitzero"`
		Bytes  []byte               `json:"bytes"`
	}{
		Model:  "m",
		Stream: true,
		Num:    "1.5",
		Raw:    jsoncodec.RawMessage(` { "z" : [1,2], "w":"<&>" } `),
		Items:  []nested{{Label: "a", Meta: map[string]string{"<": "1", "&": "2", "a": "3", "A": "4"}}},
		Esc:    "\u2028<&>\xff\u0000世界",
		Zero:   0,
		Bytes:  []byte{0, 1, 2, 0xff},
	}
	cases := []struct {
		name   string
		value  any
		prefix string
		indent string
	}{
		{"struct", value, "", "  "},
		{"struct tab", value, "", "\t"},
		{"struct prefix", value, "> ", " "},
		{"struct empty indent", value, "", ""},
		{"struct prefix only", value, "pre", ""},
		{"scalar", 42, "", "  "},
		{"slice", []int{1, 2, 3}, "", "  "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, gotErr := jsoncodec.MarshalIndent(tc.value, tc.prefix, tc.indent)
			want, wantErr := stdjson.MarshalIndent(tc.value, tc.prefix, tc.indent)
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error presence differs: got %v, want %v", gotErr, wantErr)
			}
			if gotErr != nil {
				if reflect.TypeOf(gotErr) != reflect.TypeOf(wantErr) || gotErr.Error() != wantErr.Error() {
					t.Fatalf("error differs: got %T %v, want %T %v", gotErr, gotErr, wantErr, wantErr)
				}
				return
			}
			if string(got) != string(want) {
				t.Fatalf("output differs:\n got %q\nwant %q", got, want)
			}
		})
	}

	t.Run("unsupported type error", func(t *testing.T) {
		t.Parallel()
		for _, value := range []any{
			map[string]any{"bad": make(chan int)},
			struct{ F func() }{F: func() {}},
			struct{ F chan int }{F: make(chan int)},
		} {
			_, gotErr := jsoncodec.MarshalIndent(value, "", "  ")
			_, wantErr := stdjson.MarshalIndent(value, "", "  ")
			if gotErr == nil || wantErr == nil {
				t.Fatalf("%T: got %v, want %v", value, gotErr, wantErr)
			}
			if reflect.TypeOf(gotErr) != reflect.TypeOf(wantErr) || gotErr.Error() != wantErr.Error() {
				t.Fatalf("%T: error differs: got %T %v, want %T %v", value, gotErr, gotErr, wantErr, wantErr)
			}
		}
	})
}

func TestMarshalIndentEmptyIndentKeepsNewlines(t *testing.T) {
	t.Parallel()

	got, err := jsoncodec.MarshalIndent(map[string]string{"a": "1", "b": "2"}, "", "")
	if err != nil {
		t.Fatalf("marshal indent: %v", err)
	}
	want, err := stdjson.MarshalIndent(map[string]string{"a": "1", "b": "2"}, "", "")
	if err != nil {
		t.Fatalf("stdlib marshal indent: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("output differs:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(string(got), "\n") {
		t.Fatalf("empty indent dropped line breaks: %q", got)
	}
}
