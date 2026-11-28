package service

import "testing"

func TestConfig_UnattendedByDefaultWithExplicitOptOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", true},
		{"auto_accept: false\n", false},
	} {
		cfg, err := ParseConfigYAML([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := mustProduct(t, cfg).AutoAccept; got != tc.want {
			t.Errorf("config %q: AutoAccept = %t, want %t", tc.raw, got, tc.want)
		}
	}
}
