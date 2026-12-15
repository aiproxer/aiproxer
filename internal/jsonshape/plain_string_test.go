package jsonshape_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

func TestPlainJSONStringMatchesAuthoritativeUnmarshal(t *testing.T) {
	for _, raw := range []string{`""`, `"plain"`, `"with space"`, `"αβγ δεζ"`, "\"a\u0080b\"", "\"del\x7f\""} {
		var want string
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatalf("fixture %q does not unmarshal: %v", raw, err)
		}
		got, ok := jsonshape.PlainJSONString([]byte(raw))
		if !ok || got != want {
			t.Fatalf("PlainJSONString(%q) = %q, %v; want %q, true", raw, got, ok, want)
		}
		inner, ok := jsonshape.PlainJSONStringInner([]byte(raw))
		if !ok || string(inner) != want {
			t.Fatalf("PlainJSONStringInner(%q) = %q, %v; want %q, true", raw, inner, ok, want)
		}
	}
}

func TestPlainJSONStringDeclines(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte(`"esc\nape"`),
		[]byte(`"quo\"te"`),
		[]byte("\"ctrl\x01\""),
		[]byte("\"a\xffb\""),
		[]byte(`123`),
		[]byte(`true`),
		[]byte(`null`),
		[]byte(`{}`),
		[]byte(`"unterminated`),
		[]byte(`"embedded"quote"`),
		[]byte(` "leading space"`),
		[]byte(`"trailing space" `),
		[]byte(`"`),
	} {
		if got, ok := jsonshape.PlainJSONString(raw); ok || got != "" {
			t.Fatalf("PlainJSONString(%q) = %q, %v; want decline", raw, got, ok)
		}
		if inner, ok := jsonshape.PlainJSONStringInner(raw); ok || inner != nil {
			t.Fatalf("PlainJSONStringInner(%q) = %q, %v; want decline", raw, inner, ok)
		}
	}
}

func FuzzPlainJSONStringAgreesWithAuthoritativeUnmarshal(f *testing.F) {
	for _, raw := range [][]byte{
		[]byte(`""`),
		[]byte(`"plain"`),
		[]byte(`"αβγ"`),
		[]byte(`"esc\nape"`),
		[]byte("\"a\xffb\""),
		[]byte(`"`),
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, ok := jsonshape.PlainJSONString(raw)
		inner, innerOK := jsonshape.PlainJSONStringInner(raw)
		if ok != innerOK {
			t.Fatalf("PlainJSONString/PlainJSONStringInner disagree for %q: %v vs %v", raw, ok, innerOK)
		}
		if !ok {
			return
		}
		var want string
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatalf("fast path accepted %q but authoritative unmarshal failed: %v", raw, err)
		}
		if got != want {
			t.Fatalf("PlainJSONString(%q) = %q; authoritative unmarshal = %q", raw, got, want)
		}
		if string(inner) != want {
			t.Fatalf("PlainJSONStringInner(%q) = %q; authoritative unmarshal = %q", raw, inner, want)
		}
	})
}
