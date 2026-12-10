package config

import (
	"strings"
	"testing"
)

func TestLiveVisibility_ExplicitLocalAndStrictCluster(t *testing.T) {
	for _, scope := range []string{"", "production", "abc-._123", "unsafe/namespace", strings.Repeat("x", 129), " production"} {
		for _, store := range []string{"memory", "sqlite", "postgres"} {
			cfg := &Config{LiveVisibility: &LiveVisibilityConfig{ClusterScope: scope}, Continuity: ContinuityConfig{Store: store}}
			err := cfg.ValidateLiveVisibility()
			valid := scope == "" || (scope == "production" || scope == "abc-._123") && store == "postgres"
			if (err == nil) != valid {
				t.Fatalf("scope %q store %q: %v", scope, store, err)
			}
		}
	}
	if err := (&Config{}).ValidateLiveVisibility(); err != nil {
		t.Fatal(err)
	}
}
