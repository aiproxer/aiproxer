package refbackend_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/refbackend"
)

// Claim: only a single JSON object counts as a well-formed request body;
// empty, scalar, truncated, and trailing-garbage bodies are rejected so
// probing backends never serve them as zero-value requests.
// Source: Slice D D1 (strict reference backends).
// Mutant: dropping the '{' guard or json.Valid accepts scalars/truncation.
func TestIsJSONRequestObject_OnlySingleObjectPasses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want bool
	}{
		{"object", `{"model":"m"}`, true},
		{"empty object", `{}`, true},
		{"padded object", "  {\"model\":\"m\"}\n", true},
		{"empty", ``, false},
		{"whitespace", "  \n", false},
		{"truncated", `{"model":`, false},
		{"trailing garbage", `{"model":"m"} junk`, false},
		{"two objects", `{} {}`, false},
		{"scalar number", `123`, false},
		{"scalar string", `"hi"`, false},
		{"null", `null`, false},
		{"array", `[{"model":"m"}]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := refbackend.IsJSONRequestObject([]byte(tc.body)); got != tc.want {
				t.Fatalf("IsJSONRequestObject(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}
