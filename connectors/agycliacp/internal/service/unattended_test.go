package service

import "testing"

func TestConfig_UnattendedByDefaultWithExplicitOptOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", true},
		{"skip_permissions: false\n", false},
	} {
		cfg, err := ParseConfigYAML([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := mustProduct(t, cfg).SkipPermissions; got != tc.want {
			t.Errorf("config %q: SkipPermissions = %t, want %t", tc.raw, got, tc.want)
		}
	}
}
