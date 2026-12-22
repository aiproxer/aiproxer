package config_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

// The legacy accounting.authority shape (rules, store, timeouts, query) is
// retired. Strict decoding must reject every removed key rather than silently
// dropping enforcement configuration an operator still has on disk.
func TestAccountingAuthorityRetiredYAMLKeysFailStrictDecode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "mode", raw: "accounting:\n  authority:\n    enabled: false\n    mode: strict\n"},
		{name: "store", raw: "accounting:\n  authority:\n    enabled: false\n    store: memory\n"},
		{name: "sqlite_path", raw: "accounting:\n  authority:\n    enabled: false\n    sqlite_path: /tmp/a.db\n"},
		{name: "postgres_dsn", raw: "accounting:\n  authority:\n    enabled: false\n    postgres_dsn: postgres://x\n"},
		{name: "startup_posture", raw: "accounting:\n  authority:\n    enabled: false\n    startup_posture: fail_closed\n"},
		{name: "unknown_attribution", raw: "accounting:\n  authority:\n    enabled: false\n    unknown_attribution: preserve\n"},
		{name: "evaluation_timeout", raw: "accounting:\n  authority:\n    enabled: false\n    evaluation_timeout: 250ms\n"},
		{name: "cleanup_timeout", raw: "accounting:\n  authority:\n    enabled: false\n    cleanup_timeout: 2s\n"},
		{name: "snapshot_version", raw: "accounting:\n  authority:\n    enabled: false\n    snapshot_version: v1\n"},
		{name: "query", raw: "accounting:\n  authority:\n    enabled: false\n    query:\n      enabled: true\n"},
		{name: "rules", raw: "accounting:\n  authority:\n    enabled: false\n    rules: []\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, cat, err := config.StrictDecode([]byte(tc.raw)); err == nil || cat != config.CategoryUnknownCoreField {
				t.Fatalf("StrictDecode(%s) = cat %q err %v, want %q", tc.name, cat, err, config.CategoryUnknownCoreField)
			}
		})
	}
}
