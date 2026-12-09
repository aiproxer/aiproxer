package dbmigrate

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
	"github.com/aiproxer/aiproxer/internal/testkit/sqlitefixture"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/uptrace/bun"
)

func TestLiveInventory_AdminComponentLifecycle(t *testing.T) {
	dsn, err := sqlitefixture.FileDSN(filepath.Join(t.TempDir(), "migration.db"))
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	d, err := db.NewBunDB(raw, db.DialectSQLite)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	names, err := ParseComponents("live-inventory,live-inventory")
	require.NoError(t, err)
	require.Equal(t, []string{"live-inventory"}, names)
	_, err = liveinventory.OpenStore(t.Context(), d)
	require.ErrorIs(t, err, liveinventory.ErrUnavailable)
	require.NoError(t, MigrateComponents(t.Context(), d, names))
	require.NoError(t, migrateAndVerifyComponents(t.Context(), d, names, LookupPostgresComponent))
	store, err := liveinventory.OpenStore(t.Context(), d)
	require.NoError(t, err)
	p, err := store.Publish(t.Context(), "cli-test", "00000000000000000000000000000001", 1, []byte("{}"))
	require.NoError(t, err)
	require.Equal(t, 1, p.Slot)
}

func TestParseComponents(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr string
	}{
		{
			name: "empty defaults to all",
			want: []string{ComponentBackendOverrides, ComponentConcurrency, ComponentMetering, "admin-blocks", "live-inventory"},
		},
		{
			name: "whitespace defaults to all",
			raw:  "  \t  ",
			want: []string{ComponentBackendOverrides, ComponentConcurrency, ComponentMetering, "admin-blocks", "live-inventory"},
		},
		{
			name: "selected preserves order",
			raw:  "metering,concurrency",
			want: []string{"metering", "concurrency"},
		},
		{
			name: "whitespace around names",
			raw:  " concurrency , metering ",
			want: []string{"concurrency", "metering"},
		},
		{
			name: "dedupe preserves first-seen order",
			raw:  "metering,concurrency,metering,concurrency",
			want: []string{"metering", "concurrency"},
		},
		{
			name:    "unknown",
			raw:     "not-a-component",
			wantErr: `unknown component "not-a-component"`,
		},
		{
			name:    "unknown among valid",
			raw:     "metering,not-a-component",
			wantErr: `unknown component "not-a-component"`,
		},
		{
			// The usage-authority component moved to the Enterprise tree with
			// task 6.1 Slice A. The open-source CLI has no Enterprise branch and
			// therefore fails closed on the retired component name.
			name:    "retired usage-authority component fails closed",
			raw:     "usage-authority",
			wantErr: `unknown component "usage-authority"`,
		},
		{
			name:    "retired usage-authority component among valid",
			raw:     "metering,usage-authority",
			wantErr: `unknown component "usage-authority"`,
		},
		{
			// A component owned by a different composition is not in this
			// catalog, so naming it fails closed.
			name:    "retired billing component fails closed",
			raw:     "billing",
			wantErr: `unknown component "billing"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseComponents(tt.raw)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error=%v want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v want %v", got, tt.want)
				}
			}
		})
	}
}

func TestPostgresComponentCatalogResolves(t *testing.T) {
	t.Parallel()
	for _, component := range postgresComponentCatalog {
		t.Run(component.name, func(t *testing.T) {
			t.Parallel()
			migrate, verify, err := postgresComponent(component.name)
			if err != nil {
				t.Fatal(err)
			}
			if migrate == nil || verify == nil {
				t.Fatalf("component %q has nil lifecycle function", component.name)
			}
		})
	}
}

func TestMigrateAndVerifyComponents_OrderAndErrors(t *testing.T) {
	var calls []string
	migrateOK := func(name string) func(context.Context, *bun.DB) error {
		return func(context.Context, *bun.DB) error {
			calls = append(calls, name+":migrate")
			return nil
		}
	}
	verifyOK := func(name string) func(context.Context, *bun.DB) error {
		return func(context.Context, *bun.DB) error {
			calls = append(calls, name+":verify")
			return nil
		}
	}
	migrateFail := func(name string) func(context.Context, *bun.DB) error {
		return func(context.Context, *bun.DB) error {
			calls = append(calls, name+":migrate")
			return errors.New("migrate boom")
		}
	}
	verifyFail := func(name string) func(context.Context, *bun.DB) error {
		return func(context.Context, *bun.DB) error {
			calls = append(calls, name+":verify")
			return errors.New("verify boom")
		}
	}

	tests := []struct {
		name       string
		components []string
		lookup     func(string) (func(context.Context, *bun.DB) error, func(context.Context, *bun.DB) error, error)
		wantCalls  []string
		wantErr    string
	}{
		{
			name:       "migrate then verify per component",
			components: []string{"a", "b"},
			lookup: func(c string) (func(context.Context, *bun.DB) error, func(context.Context, *bun.DB) error, error) {
				return migrateOK(c), verifyOK(c), nil
			},
			wantCalls: []string{"a:migrate", "a:verify", "b:migrate", "b:verify"},
		},
		{
			name:       "migrate failure wraps and stops",
			components: []string{"a", "b"},
			lookup: func(c string) (func(context.Context, *bun.DB) error, func(context.Context, *bun.DB) error, error) {
				if c == "a" {
					return migrateFail(c), verifyOK(c), nil
				}
				return migrateOK(c), verifyOK(c), nil
			},
			wantCalls: []string{"a:migrate"},
			wantErr:   "a migration failed",
		},
		{
			name:       "verify failure wraps and stops",
			components: []string{"a", "b"},
			lookup: func(c string) (func(context.Context, *bun.DB) error, func(context.Context, *bun.DB) error, error) {
				if c == "a" {
					return migrateOK(c), verifyFail(c), nil
				}
				return migrateOK(c), verifyOK(c), nil
			},
			wantCalls: []string{"a:migrate", "a:verify"},
			wantErr:   "a verification failed",
		},
		{
			name:       "unknown component from lookup",
			components: []string{"nope"},
			lookup: func(string) (func(context.Context, *bun.DB) error, func(context.Context, *bun.DB) error, error) {
				return nil, nil, errors.New(`unknown component "nope"`)
			},
			wantErr: `unknown component "nope"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls = nil
			err := migrateAndVerifyComponents(context.Background(), nil, tt.components, tt.lookup)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error=%v want containing %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(calls) != len(tt.wantCalls) {
				t.Fatalf("calls=%v want %v", calls, tt.wantCalls)
			}
			for i := range tt.wantCalls {
				if calls[i] != tt.wantCalls[i] {
					t.Fatalf("calls=%v want %v", calls, tt.wantCalls)
				}
			}
		})
	}
}
