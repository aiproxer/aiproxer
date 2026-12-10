package jsoncodec_test

import (
	stdjson "encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Ineligible destinations go straight to stdlib. This pins the value, error
// type, error text, and syntax-before-destination precedence that the hoisted
// compatibility gate must preserve.
func TestUnmarshalIneligibleDestinationMatchesStdlib(t *testing.T) {
	t.Parallel()

	type timestamped struct {
		When time.Time
		N    int
	}
	type stringTagged struct {
		N int `json:",string"`
	}
	type plain struct {
		N int
	}

	tests := []struct {
		name    string
		newDest func() any
		data    string
	}{
		{"custom unmarshaler valid", func() any { return &timestamped{} }, `{"When":"2026-01-02T03:04:05Z","N":1}`},
		{"custom unmarshaler wrong type", func() any { return &timestamped{} }, `{"When":7,"N":1}`},
		{"custom unmarshaler malformed", func() any { return &timestamped{} }, `{"When":"2026-01-02T03:04:05Z"`},
		{"string tag valid", func() any { return &stringTagged{} }, `{"N":"42"}`},
		{"string tag wrong type", func() any { return &stringTagged{} }, `{"N":42}`},
		{"string tag malformed", func() any { return &stringTagged{} }, `{"N":"42"`},
		{"unsupported map key", func() any { return &map[float64]int{} }, `{"1.5":3}`},
		{"unsupported map key malformed", func() any { return &map[float64]int{} }, `{"1.5":`},
		{"reused destination valid", func() any { return &plain{N: 8} }, `{"N":null}`},
		{"reused destination malformed", func() any { return &plain{N: 8} }, `{"N":`},
		{"nil destination valid", func() any { return nil }, `{}`},
		{"nil destination malformed", func() any { return nil }, `{`},
		{"non-pointer destination valid", func() any { return plain{} }, `{}`},
		{"non-pointer destination malformed", func() any { return plain{} }, `{`},
		{"typed nil pointer valid", func() any { return (*plain)(nil) }, `{}`},
		{"typed nil pointer malformed", func() any { return (*plain)(nil) }, `{`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.newDest()
			want := tc.newDest()

			actual := jsoncodec.Unmarshal([]byte(tc.data), got)
			expected := stdjson.Unmarshal([]byte(tc.data), want)
			if (actual == nil) != (expected == nil) {
				t.Fatalf("acceptance differs: got %v, want %v", actual, expected)
			}
			if actual != nil {
				if reflect.TypeOf(actual) != reflect.TypeOf(expected) {
					t.Fatalf("error type differs: got %T %v, want %T %v", actual, actual, expected, expected)
				}
				if actual.Error() != expected.Error() {
					t.Fatalf("error text differs: got %q, want %q", actual, expected)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("destination differs: got %#v, want %#v", got, want)
			}
		})
	}
}

// A nil or non-pointer destination must keep stdlib's syntax-first precedence.
func TestUnmarshalInvalidDestinationSyntaxPrecedence(t *testing.T) {
	t.Parallel()

	err := jsoncodec.Unmarshal([]byte("{"), nil)
	if err == nil {
		t.Fatal("malformed data with nil destination: got nil error")
	}
	if _, ok := err.(*stdjson.SyntaxError); !ok {
		t.Fatalf("malformed data with nil destination: got %T %v, want *json.SyntaxError", err, err)
	}
	err = jsoncodec.Unmarshal([]byte("{}"), nil)
	if err == nil {
		t.Fatal("valid data with nil destination: got nil error")
	}
	if _, ok := err.(*stdjson.InvalidUnmarshalError); !ok {
		t.Fatalf("valid data with nil destination: got %T %v, want *json.InvalidUnmarshalError", err, err)
	}
}
