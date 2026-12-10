package config_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestAdminBlocks_ScopeValidation(t *testing.T) {
	const sqlite = "continuity: {store: sqlite, sqlite_path: ./continuity.db}\n"
	for _, tc := range []struct {
		name, continuity, blocks, wantError string
	}{
		{name: "omitted local"},
		{name: "omitted durable", continuity: sqlite},
		{name: "minimum", continuity: sqlite, blocks: "admin_blocks: {scope: A}\n"},
		{name: "maximum", continuity: sqlite, blocks: fmt.Sprintf("admin_blocks: {scope: %s}\n", strings.Repeat("a", 128))},
		{name: "exact namespace", continuity: sqlite, blocks: "admin_blocks: {scope: Prod.access_01-west}\n"},
		{name: "postgres", continuity: "continuity: {store: postgres, postgres_dsn: 'postgres://localhost/test'}\ndatabase: {max_open_conns: 2}\n", blocks: "admin_blocks: {scope: production}\n"},
		{name: "empty section", continuity: sqlite, blocks: "admin_blocks: {}\n", wantError: "admin_blocks.scope"},
		{name: "empty scope", continuity: sqlite, blocks: "admin_blocks: {scope: ''}\n", wantError: "admin_blocks.scope"},
		{name: "too long", continuity: sqlite, blocks: fmt.Sprintf("admin_blocks: {scope: %s}\n", strings.Repeat("a", 129)), wantError: "admin_blocks.scope"},
		{name: "whitespace", continuity: sqlite, blocks: "admin_blocks: {scope: ' prod '}\n", wantError: "admin_blocks.scope"},
		{name: "unicode", continuity: sqlite, blocks: "admin_blocks: {scope: pród}\n", wantError: "admin_blocks.scope"},
		{name: "separator", continuity: sqlite, blocks: "admin_blocks: {scope: prod/access}\n", wantError: "admin_blocks.scope"},
		{name: "default memory", blocks: "admin_blocks: {scope: prod}\n", wantError: "admin_blocks.scope"},
		{name: "explicit memory", continuity: "continuity: {store: memory}\n", blocks: "admin_blocks: {scope: prod}\n", wantError: "admin_blocks.scope"},
		{name: "missing durable path", continuity: "continuity: {store: sqlite}\n", blocks: "admin_blocks: {scope: prod}\n", wantError: "sqlite_path"},
		{name: "legacy conflict", continuity: "continuity: {in_memory: true, store: sqlite, sqlite_path: ./continuity.db}\n", blocks: "admin_blocks: {scope: prod}\n", wantError: "continuity.in_memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "server: {address: '127.0.0.1:0'}\n" + tc.continuity + tc.blocks
			effective, err := config.LoadEffective(t.Context(), []byte(raw), config.LoadEffectiveOptions{})
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("valid configuration rejected: %v", err)
				}
				if tc.blocks == "" && effective.Config.AdminBlocks != nil {
					t.Fatal("omission must preserve local blocks")
				}
				if tc.name == "exact namespace" && effective.Config.AdminBlocks.Scope != "Prod.access_01-west" {
					t.Fatalf("namespace was normalized: %q", effective.Config.AdminBlocks.Scope)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("want error naming %s, got %v", tc.wantError, err)
			}
		})
	}
}
