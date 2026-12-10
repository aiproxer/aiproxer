package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestLoadFile_BackendOverridesIdentity(t *testing.T) {
	sqlite := "continuity: {store: sqlite, sqlite_path: ./continuity.db}\n"
	identity := func(scope, instance string) string {
		return fmt.Sprintf("backend_overrides: {scope: %q, instance_id: %q}\n", scope, instance)
	}
	for _, tc := range []struct {
		name, continuity, overrides, wantError string
	}{
		{"omitted memory", "", "", ""},
		{"omitted durable", sqlite, "", ""},
		{"sqlite", sqlite, identity("fleet.A_1-", "slot.01"), ""},
		{"postgres", "database: {max_open_conns: 2}\ncontinuity: {store: postgres, postgres_dsn: 'postgres://localhost/continuity'}\n", identity("other-fleet", "slot.02"), ""},
		{"one character", sqlite, identity(".", "_"), ""},
		{"max length", sqlite, identity(strings.Repeat("a", 128), strings.Repeat("Z", 128)), ""},
		{"empty block", sqlite, "backend_overrides: {}\n", "backend_overrides.scope"},
		{"missing scope", sqlite, "backend_overrides: {instance_id: slot-01}\n", "backend_overrides.scope"},
		{"missing instance", sqlite, "backend_overrides: {scope: fleet}\n", "backend_overrides.instance_id"},
		{"empty instance", sqlite, identity("fleet", ""), "backend_overrides.instance_id"},
		{"long scope", sqlite, identity(strings.Repeat("a", 129), "slot"), "backend_overrides.scope"},
		{"long instance", sqlite, identity("fleet", strings.Repeat("a", 129)), "backend_overrides.instance_id"},
		{"whitespace scope", sqlite, identity(" fleet", "slot"), "backend_overrides.scope"},
		{"whitespace instance", sqlite, identity("fleet", "slot "), "backend_overrides.instance_id"},
		{"non ASCII scope", sqlite, identity("fléet", "slot"), "backend_overrides.scope"},
		{"non ASCII instance", sqlite, identity("fleet", "slöt"), "backend_overrides.instance_id"},
		{"path separator", sqlite, identity("fleet/other", "slot"), "backend_overrides.scope"},
		{"control character", sqlite, identity("fleet", "slot\n"), "backend_overrides.instance_id"},
		{"implicit memory", "", identity("fleet", "slot"), "backend_overrides"},
		{"explicit memory", "continuity: {store: memory}\n", identity("fleet", "slot"), "backend_overrides"},
		{"legacy memory", "continuity: {in_memory: true}\n", identity("fleet", "slot"), "backend_overrides"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("server: {address: '127.0.0.1:0'}\n"+tc.continuity+tc.overrides), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := config.LoadFile(path)
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("valid configuration rejected: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "validate config:") {
				t.Fatalf("want validation error naming %s, got %v", tc.wantError, err)
			}
		})
	}
}
