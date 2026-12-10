package configreload_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
)

func TestAdminBlocks_ScopeRestartRequired(t *testing.T) {
	load := func(scope string) *config.Config {
		t.Helper()
		raw := "server: {address: '127.0.0.1:0'}\ncontinuity: {store: sqlite, sqlite_path: ./continuity.db}\n"
		if scope != "" {
			raw += fmt.Sprintf("admin_blocks: {scope: %s}\n", scope)
		}
		effective, err := config.LoadEffective(t.Context(), []byte(raw), config.LoadEffectiveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return effective.Config
	}
	for _, tc := range []struct{ active, candidate string }{
		{"", ""}, {"prod", "prod"}, {"", "prod"}, {"prod", ""}, {"prod", "Prod"},
	} {
		t.Run(tc.active+"->"+tc.candidate, func(t *testing.T) {
			active, candidate := load(tc.active), load(tc.candidate)
			changes, err := configreload.Classify(active, candidate)
			if tc.active == tc.candidate {
				if err != nil || len(changes) != 0 {
					t.Fatalf("same namespace must be a no-op: changes=%v err=%v", changes, err)
				}
				return
			}
			var restart *configreload.RestartRequiredError
			if !errors.As(err, &restart) || !containsPath(restart.RestartRequiredFields, "admin_blocks.scope") || len(changes) != 0 {
				t.Fatalf("scope migration requires restart: changes=%v err=%v", changes, err)
			}
			candidate.Routing.DefaultRoute = "stub:other"
			changes, err = configreload.Classify(active, candidate)
			if !errors.As(err, &restart) || len(changes) != 0 {
				t.Fatalf("mixed changes must reject atomically: changes=%v err=%v", changes, err)
			}
		})
	}
}
