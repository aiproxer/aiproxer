package jsonshape

import (
	"errors"
	"testing"
)

func FuzzScanPreflight_PreviousFactsAndError(f *testing.F) {
	for _, seed := range []string{
		`{"🍎":1}`, `{"z":1,"\u007a":2}`, `{"z":"long\x"}`, `[0,0,?]`, `[[0,0],123456789]`,
		`[[[[0]]]]`, `[] "different"`, `[] 2x`, `[2222x]`, `[2222e+]`, `[0123]`, `truefalse`, `[[2`,
		`{"z":"bad`, `"\uD800\uD800"`, `"\uD800\uD800\uDC00"`, `"🍎longer"`, `1 2`, `{`, `} `, `"xxx"`, `[]`, `{"a":1}`, "?\xff", "\"long\"\xff", "",
	} {
		f.Add([]byte(seed), uint8(1), uint8(7))
	}
	f.Fuzz(func(t *testing.T, data []byte, chunk, tokens uint8) {
		if len(data) > 1024 {
			t.Skip()
		}
		limits := Limits{
			MaxBytes: 512, MaxTokens: int(tokens) + 1, MaxDepth: 3, MaxArrayElems: 2,
			MaxObjectKeys: 2, MaxStringBytes: 7, MaxKeyBytes: 5, MaxNumberBytes: 3,
			RejectDuplicateNames: true,
		}
		want, wantErr := PreflightWithContext(t.Context(), data, limits)
		s := NewScanner(t.Context(), limits)
		s.preflight = true
		got, gotErr := scanPreflight(s, data, max(int(chunk), 1), false)
		ge, _ := errors.AsType[*Error](gotErr)
		we, _ := errors.AsType[*Error](wantErr)
		if got != want || (ge == nil) != (we == nil) || (ge != nil && *ge != *we) {
			t.Fatalf("got %+v, %#v; want %+v, %#v", got, ge, want, we)
		}
	})
}
