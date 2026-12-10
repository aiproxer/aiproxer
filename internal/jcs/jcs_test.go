package jcs

import (
	"bytes"
	"strings"
	"testing"
)

func TestCanonicalize_InvalidDomainReturnsNoBytes(t *testing.T) {
	for _, raw := range []string{`{} {}`, `1 trailing`, `{"x":1,"\u0078":2}`, `{"x":{"a":0,"a":1}}`, `"\ud800"`, `"\udfff"`, `"\ud800\u0041"`, `"` + string([]byte{0xff}) + `"`, `1e309`, strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65)} {
		t.Run(raw, func(t *testing.T) {
			got, err := Canonicalize([]byte(raw), 64)
			if err == nil || got != nil {
				t.Fatalf("invalid input returned %s, %v", got, err)
			}
		})
	}
}

func TestCanonicalize_Binary64AndUnicodeBoundaries(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{`[-0,1e-9999,1.7976931348623157e308,2.2250738585072014e-308]`, `[0,0,1.7976931348623157e+308,2.2250738585072014e-308]`},
		{`{"\ue000":0,"\ud800\udc00":1}`, "{\"𐀀\":1,\"\ue000\":0}"},
		{`["e\u0301","é","\\ud800"]`, "[\"é\",\"é\",\"\\\\ud800\"]"},
		{strings.Repeat("[", 64) + "0" + strings.Repeat("]", 64), strings.Repeat("[", 64) + "0" + strings.Repeat("]", 64)},
	} {
		got, err := Canonicalize([]byte(tt.raw), 64)
		if err != nil || string(got) != tt.want {
			t.Errorf("input %s got %s, %v want %s", tt.raw, got, err, tt.want)
		}
	}
}

func FuzzCanonicalize(f *testing.F) {
	for _, raw := range []string{`{"n":333333333.33333329}`, `{"\ud83d\ude00":1,"\ue000":2}`, `"\ud800"`, `{"x":1,"x":2}`, `{} {}`} {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 1<<20 {
			t.Skip()
		}
		canonical, err := Canonicalize(raw, 64)
		if err != nil {
			if canonical != nil {
				t.Fatal("invalid input produced bytes")
			}
			return
		}
		second, err := Canonicalize(canonical, 64)
		if err != nil || !bytes.Equal(canonical, second) {
			t.Fatalf("not idempotent: %q -> %q (%v)", canonical, second, err)
		}
	})
}
