package textinspect

import "testing"

func TestNormalizePreservesTextExceptLineEndingsAndNFC(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"  e\u0301\r\n中\rword\n  ", "  é\n中\nword\n  ", true},
		{"", "", true},
		{"\xff", "", false},
	} {
		got, ok := Normalize(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("Normalize(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
