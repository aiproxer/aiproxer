package dbparity_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/dbparity"
)

func TestRunnerMode_Validation(t *testing.T) {
	for _, mode := range dbparity.ValidRunnerModes() {
		if !mode.IsValid() {
			t.Errorf("expected mode %q to be valid", mode)
		}
	}

	invalidModes := []dbparity.RunnerMode{"", "foo", "SQLITE", "postgres", "direct"}
	for _, mode := range invalidModes {
		if mode.IsValid() {
			t.Errorf("expected mode %q to be invalid", mode)
		}
	}

	parsed, err := dbparity.ParseRunnerMode("sqlite")
	if err != nil || parsed != dbparity.ModeSQLite {
		t.Fatalf("expected ModeSQLite, got %v, err: %v", parsed, err)
	}

	parsed, err = dbparity.ParseRunnerMode("  postgres-direct  ")
	if err != nil || parsed != dbparity.ModePostgresDirect {
		t.Fatalf("expected ModePostgresDirect, got %v, err: %v", parsed, err)
	}

	_, err = dbparity.ParseRunnerMode("unknown-mode")
	if err == nil {
		t.Fatal("expected error for unknown mode")
	}
	if !strings.Contains(err.Error(), "unknown runner mode") || !strings.Contains(err.Error(), "valid modes are") {
		t.Errorf("expected actionable error message listing valid modes, got: %v", err)
	}
}

func expectedCatalogPackages(cat dbparity.Catalog) []string {
	seen := make(map[string]bool)
	var pkgs []string
	for _, comp := range cat.Components {
		for _, tp := range comp.TestPackages {
			if !seen[tp] {
				seen[tp] = true
				pkgs = append(pkgs, tp)
			}
		}
	}
	return pkgs
}

func mustPlan(t *testing.T, mode dbparity.RunnerMode, opts dbparity.PlanOptions) []dbparity.CommandPlan {
	t.Helper()
	plans, err := dbparity.Plan(mode, opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return plans
}

func mustOnePlan(t *testing.T, mode dbparity.RunnerMode, opts dbparity.PlanOptions) dbparity.CommandPlan {
	t.Helper()
	plans := mustPlan(t, mode, opts)
	if len(plans) != 1 {
		t.Fatalf("expected 1 plan, got %d", len(plans))
	}
	return plans[0]
}

// envValues returns the values of every entry whose key matches key
// case-insensitively, in order.
func envValues(env []string, key string) []string {
	var vals []string
	for _, e := range env {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			k, v = e, ""
		}
		if strings.EqualFold(k, key) {
			vals = append(vals, v)
		}
	}
	return vals
}

type planShapeWant struct {
	backend             string
	selector            string
	wantIntegrationTags bool
	forbidSkipArg       bool
}

func assertPlanShape(t *testing.T, plans []dbparity.CommandPlan, expectedPkgs []string, want planShapeWant) {
	t.Helper()
	if len(plans) != len(expectedPkgs) {
		t.Fatalf("expected %d plans, got %d", len(expectedPkgs), len(plans))
	}
	for i, plan := range plans {
		if plan.Backend != want.backend {
			t.Errorf("plan[%d] backend = %q, want %q", i, plan.Backend, want.backend)
		}
		if plan.Package != expectedPkgs[i] {
			t.Errorf("plan[%d] package = %q, want %q", i, plan.Package, expectedPkgs[i])
		}
		if plan.ComponentID == "" {
			t.Errorf("plan[%d] component ID is empty", i)
		}
		argsStr := strings.Join(plan.Args, " ")
		if !strings.HasPrefix(argsStr, "go test") {
			t.Errorf("plan[%d] args do not start with 'go test': %s", i, argsStr)
		}
		if want.wantIntegrationTags && !strings.Contains(argsStr, "-tags=integration") {
			t.Errorf("plan[%d] missing -tags=integration: %s", i, argsStr)
		}
		if !strings.Contains(argsStr, want.selector) {
			t.Errorf("plan[%d] missing run selector %q: %s", i, want.selector, argsStr)
		}
		if want.forbidSkipArg && (slices.Contains(plan.Args, "-skip") || strings.Contains(argsStr, "-skip") || strings.Contains(argsStr, "Pooled")) {
			t.Errorf("plan[%d] should not contain -skip or Pooled flags: %s", i, argsStr)
		}
		if !strings.Contains(argsStr, "-count=1") {
			t.Errorf("plan[%d] missing -count=1 flag: %s", i, argsStr)
		}
		expectedPkgPath := "./" + expectedPkgs[i]
		if !strings.HasSuffix(argsStr, expectedPkgPath) {
			t.Errorf("plan[%d] expected package arg %q, got args: %s", i, expectedPkgPath, argsStr)
		}
	}
}

func TestPlan_Modes(t *testing.T) {
	cat := dbparity.DefaultCatalog()
	expectedPkgs := expectedCatalogPackages(cat)
	adminDSN := "postgres://admin:secret@localhost:5432/admin_db"
	tests := []struct {
		name    string
		mode    dbparity.RunnerMode
		baseEnv []string
		check   func(t *testing.T, plans []dbparity.CommandPlan)
	}{
		{
			name: "ListMode",
			mode: dbparity.ModeList,
			check: func(t *testing.T, plans []dbparity.CommandPlan) {
				if len(plans) != 0 {
					t.Fatalf("expected 0 plans for list mode, got %d", len(plans))
				}
			},
		},
		{
			name: "SQLiteMode",
			mode: dbparity.ModeSQLite,
			check: func(t *testing.T, plans []dbparity.CommandPlan) {
				assertPlanShape(t, plans, expectedPkgs, planShapeWant{
					backend:  "sqlite",
					selector: "-run ^TestDBParity_SQLite$",
				})
			},
		},
		{
			name:    "PostgresDirectMode",
			mode:    dbparity.ModePostgresDirect,
			baseEnv: []string{"AIP_TEST_POSTGRES_ADMIN_DSN=" + adminDSN},
			check: func(t *testing.T, plans []dbparity.CommandPlan) {
				assertPlanShape(t, plans, expectedPkgs, planShapeWant{
					backend:             "postgres-direct",
					selector:            "-run ^TestDBParity_PostgresDirect$",
					wantIntegrationTags: true,
					forbidSkipArg:       true,
				})
				for i, plan := range plans {
					if vals := envValues(plan.Env, "AIP_REQUIRE_POSTGRES"); len(vals) == 0 || vals[len(vals)-1] != "1" {
						t.Errorf("plan[%d] missing AIP_REQUIRE_POSTGRES=1 in Env", i)
					}
					vals := envValues(plan.Env, "AIP_TEST_POSTGRES_DSN")
					if len(vals) == 0 {
						t.Errorf("plan[%d] missing AIP_TEST_POSTGRES_DSN fallback in Env", i)
					}
					for _, v := range vals {
						if v != adminDSN {
							t.Errorf("plan[%d] expected AIP_TEST_POSTGRES_DSN fallback to admin DSN, got %q", i, "AIP_TEST_POSTGRES_DSN="+v)
						}
					}
				}
			},
		},
		{
			name: "AllMode",
			mode: dbparity.ModeAll,
			baseEnv: []string{
				"AIP_TEST_POSTGRES_DSN=postgres://user:pass@localhost:5432/db",
			},
			check: func(t *testing.T, plans []dbparity.CommandPlan) {
				if len(plans) != len(expectedPkgs)*2 {
					t.Fatalf("expected %d plans (sqlite + postgres-direct), got %d", len(expectedPkgs)*2, len(plans))
				}
				// First half is SQLite, second half is PostgresDirect
				for i := range expectedPkgs {
					if plans[i].Backend != "sqlite" {
						t.Errorf("plans[%d] backend = %q, want 'sqlite'", i, plans[i].Backend)
					}
				}
				for i := len(expectedPkgs); i < len(plans); i++ {
					if plans[i].Backend != "postgres-direct" {
						t.Errorf("plans[%d] backend = %q, want 'postgres-direct'", i, plans[i].Backend)
					}
				}
			},
		},
		{
			name:    "SQLiteAndList_DoNotRequireDSN",
			mode:    dbparity.ModeSQLite,
			baseEnv: []string{},
			check: func(t *testing.T, plans []dbparity.CommandPlan) {
				if len(plans) == 0 {
					t.Fatal("Plan(ModeSQLite) returned 0 plans")
				}
				listPlans := mustPlan(t, dbparity.ModeList, dbparity.PlanOptions{BaseEnv: []string{}})
				if len(listPlans) != 0 {
					t.Fatalf("Plan(ModeList) should return 0 plans, got %d", len(listPlans))
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plans := mustPlan(t, tc.mode, dbparity.PlanOptions{BaseEnv: tc.baseEnv})
			tc.check(t, plans)
		})
	}
}

func TestPlan_PostgresDirect_DSNPrecedenceAndChildEnv(t *testing.T) {
	testDSN := "postgres://runtime:runpass@localhost:5432/runtime_db"
	legacyDSN := "postgres://legacy:legacypass@localhost:5432/legacy_db"
	adminDSN := "postgres://admin:adminpass@localhost:5432/admin_db"

	tests := []struct {
		name         string
		baseEnv      []string
		wantDSN      string
		expectedDesc string
	}{
		{
			name: "case 1: test DSN only",
			baseEnv: []string{
				"PATH=/usr/bin",
				"AIP_TEST_POSTGRES_DSN=" + testDSN,
			},
			wantDSN:      testDSN,
			expectedDesc: "direct test DSN",
		},
		{
			name: "case 2: managed legacy DSN only",
			baseEnv: []string{
				"PATH=/usr/bin",
				"AIP_MANAGED_POSTGRES_DSN=" + legacyDSN,
			},
			wantDSN:      legacyDSN,
			expectedDesc: "legacy managed DSN promoted to canonical test DSN",
		},
		{
			name: "case 3: admin DSN fallback only",
			baseEnv: []string{
				"PATH=/usr/bin",
				"AIP_TEST_POSTGRES_ADMIN_DSN=" + adminDSN,
			},
			wantDSN:      adminDSN,
			expectedDesc: "admin DSN fallback promoted to canonical test DSN",
		},
		{
			name: "precedence: test DSN beats managed legacy and admin fallback",
			baseEnv: []string{
				"PATH=/usr/bin",
				"AIP_TEST_POSTGRES_ADMIN_DSN=" + adminDSN,
				"AIP_MANAGED_POSTGRES_DSN=" + legacyDSN,
				"AIP_TEST_POSTGRES_DSN=" + testDSN,
			},
			wantDSN:      testDSN,
			expectedDesc: "highest precedence test DSN wins",
		},
		{
			name: "precedence: managed legacy beats admin fallback",
			baseEnv: []string{
				"PATH=/usr/bin",
				"AIP_TEST_POSTGRES_ADMIN_DSN=" + adminDSN,
				"AIP_MANAGED_POSTGRES_DSN=" + legacyDSN,
			},
			wantDSN:      legacyDSN,
			expectedDesc: "legacy managed DSN beats admin fallback",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plans, err := dbparity.Plan(dbparity.ModePostgresDirect, dbparity.PlanOptions{
				BaseEnv: tc.baseEnv,
			})
			if err != nil {
				t.Fatalf("unexpected Plan error for %s: %v", tc.expectedDesc, err)
			}
			if len(plans) == 0 {
				t.Fatalf("expected non-empty plans for %s", tc.expectedDesc)
			}

			for i, plan := range plans {
				// 1. plan.Env must ALWAYS contain AIP_TEST_POSTGRES_DSN=<effective> and AIP_REQUIRE_POSTGRES=1
				planDSNVals := envValues(plan.Env, "AIP_TEST_POSTGRES_DSN")
				if len(planDSNVals) == 0 {
					t.Errorf("plan[%d].Env missing AIP_TEST_POSTGRES_DSN for %s", i, tc.expectedDesc)
				} else if planDSNVals[len(planDSNVals)-1] != tc.wantDSN {
					t.Errorf("plan[%d].Env AIP_TEST_POSTGRES_DSN = %q, want %q for %s", i, planDSNVals[len(planDSNVals)-1], tc.wantDSN, tc.expectedDesc)
				}
				if vals := envValues(plan.Env, "AIP_REQUIRE_POSTGRES"); len(vals) == 0 || vals[len(vals)-1] != "1" {
					t.Errorf("plan[%d].Env missing AIP_REQUIRE_POSTGRES=1 for %s", i, tc.expectedDesc)
				}

				// 2. Cmd(ctx, baseEnv).Env must contain AIP_TEST_POSTGRES_DSN=<effective> exactly once
				cmd := plan.Cmd(context.Background(), tc.baseEnv)
				if cmd == nil {
					t.Fatalf("plan[%d].Cmd returned nil", i)
				}

				dsnVals := envValues(cmd.Env, "AIP_TEST_POSTGRES_DSN")
				dsnCount := len(dsnVals)
				var cmdDSNVal string
				if dsnCount > 0 {
					cmdDSNVal = dsnVals[dsnCount-1]
				}
				requireCount := len(envValues(cmd.Env, "AIP_REQUIRE_POSTGRES"))

				if dsnCount != 1 {
					t.Errorf("plan[%d] cmd.Env expected exactly 1 AIP_TEST_POSTGRES_DSN, got %d for %s", i, dsnCount, tc.expectedDesc)
				}
				if cmdDSNVal != tc.wantDSN {
					t.Errorf("plan[%d] cmd.Env AIP_TEST_POSTGRES_DSN = %q, want %q for %s", i, cmdDSNVal, tc.wantDSN, tc.expectedDesc)
				}
				if requireCount != 1 {
					t.Errorf("plan[%d] cmd.Env expected exactly 1 AIP_REQUIRE_POSTGRES, got %d for %s", i, requireCount, tc.expectedDesc)
				}
			}
		})
	}
}

func TestPlan_ComponentFilter(t *testing.T) {
	tests := []struct {
		name             string
		componentID      string
		wantLen          int
		wantFirstComp    string
		wantFirstPkg     string
		wantErrSubstring []string
	}{
		{
			name:          "concurrency-authority",
			componentID:   "concurrency-authority",
			wantLen:       1,
			wantFirstComp: "concurrency-authority",
			wantFirstPkg:  "internal/infra/concurrencyauthority/leasestore",
		},
		{
			name:        "secure-sessions",
			componentID: "secure-sessions",
			wantLen:     2,
		},
		{
			name:             "unknownComponent",
			componentID:      "nonexistent",
			wantErrSubstring: []string{"unknown component", "concurrency-authority"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := dbparity.PlanOptions{ComponentID: tc.componentID}
			if tc.wantErrSubstring != nil {
				_, err := dbparity.Plan(dbparity.ModeSQLite, opts)
				if err == nil {
					t.Fatal("expected error for nonexistent component")
				}
				for _, want := range tc.wantErrSubstring {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("expected actionable error naming valid components, got: %v", err)
					}
				}
				return
			}
			plans := mustPlan(t, dbparity.ModeSQLite, opts)
			if len(plans) != tc.wantLen {
				t.Fatalf("expected %d plans, got %d", tc.wantLen, len(plans))
			}
			if tc.wantFirstComp != "" && (plans[0].ComponentID != tc.wantFirstComp || plans[0].Package != tc.wantFirstPkg) {
				t.Errorf("unexpected plan: %+v", plans[0])
			}
		})
	}
}

func TestPlan_GoTestFlags(t *testing.T) {
	t.Run("passthrough", func(t *testing.T) {
		plan := mustOnePlan(t, dbparity.ModeSQLite, dbparity.PlanOptions{
			GoTestFlags: []string{"-timeout=5m", "-parallel=4"},
			ComponentID: "concurrency-authority",
		})
		argsStr := strings.Join(plan.Args, " ")
		if !strings.Contains(argsStr, "-timeout=5m") || !strings.Contains(argsStr, "-parallel=4") {
			t.Errorf("flags not passed through to args: %s", argsStr)
		}
	})

	t.Run("quotedGroupPreservation", func(t *testing.T) {
		rawFlags := `-run "Test Name" -count=1 -timeout='10m'`
		parsedFlags, err := dbparity.ParseFlagWords(rawFlags)
		if err != nil {
			t.Fatalf("ParseFlagWords failed: %v", err)
		}
		plan := mustOnePlan(t, dbparity.ModeSQLite, dbparity.PlanOptions{
			GoTestFlags: parsedFlags,
			ComponentID: "concurrency-authority",
		})

		foundQuotedGroup := false
		for _, arg := range plan.Args {
			if arg == "Test Name" {
				foundQuotedGroup = true
			}
			if arg == "Test" || arg == "Name" {
				t.Errorf("found split individual argument %q in plan.Args: %#v", arg, plan.Args)
			}
		}
		if !foundQuotedGroup {
			t.Errorf("plan.Args missing preserved grouped argument %q: %#v", "Test Name", plan.Args)
		}
	})
}

func TestPlan_Deduplication(t *testing.T) {
	customCat := dbparity.Catalog{
		Components: []dbparity.Component{
			{
				ID:           "comp-a",
				TestPackages: []string{"pkg/shared", "pkg/a"},
			},
			{
				ID:           "comp-b",
				TestPackages: []string{"pkg/shared", "pkg/b"},
			},
		},
	}

	plans, err := dbparity.Plan(dbparity.ModeSQLite, dbparity.PlanOptions{
		Catalog: customCat,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(plans) != 3 {
		t.Fatalf("expected 3 unique package plans (shared, a, b), got %d", len(plans))
	}
	if plans[0].Package != "pkg/shared" || plans[1].Package != "pkg/a" || plans[2].Package != "pkg/b" {
		t.Errorf("unexpected deduplicated order: %+v", plans)
	}
}

func TestRedactDSN(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "standard postgres URL with user and password",
			input:    "failed connecting to postgres://user:secret123@localhost:5432/dbname",
			expected: "failed connecting to postgres://user:***@localhost:5432/dbname",
		},
		{
			name:     "postgresql URL scheme",
			input:    "connect postgresql://admin:p%40ssw0rd@db.internal:5432/test?sslmode=disable",
			expected: "connect postgresql://admin:***@db.internal:5432/test?sslmode=disable",
		},
		{
			name:     "password only without user",
			input:    "dsn is postgres://:secret@localhost:5432/db",
			expected: "dsn is postgres://:***@localhost:5432/db",
		},
		{
			name:     "URL without password",
			input:    "url postgres://user@localhost:5432/db",
			expected: "url postgres://user@localhost:5432/db",
		},
		{
			name:     "key value DSN with unquoted password",
			input:    "host=localhost port=5432 user=app password=mysecret dbname=appdb",
			expected: "host=localhost port=5432 user=app password=*** dbname=appdb",
		},
		{
			name:     "key value DSN with single-quoted password and spaces",
			input:    "host=localhost password = 'secret value' user=app",
			expected: "host=localhost password = '***' user=app",
		},
		{
			name:     "key value DSN with uppercase double-quoted password",
			input:    `PASSWORD="secret value" dbname=test`,
			expected: `PASSWORD="***" dbname=test`,
		},
		{
			name:     "key value DSN with spaced unquoted password",
			input:    "password = secret",
			expected: "password = ***",
		},
		{
			name:     "key value DSN with mixed casing and quotes",
			input:    "Password = 'secret value'",
			expected: "Password = '***'",
		},
		{
			name:     "key value DSN with empty quotes",
			input:    `password="" password=''`,
			expected: `password="***" password='***'`,
		},
		{
			name:     "avoid over-redacting notpassword",
			input:    "notpassword=secret not_password='secret'",
			expected: "notpassword=secret not_password='secret'",
		},
		{
			name:     "mixed surrounding text with multiple passwords",
			input:    `error connecting: PASSWORD = "another secret" and password=unquoted in logs`,
			expected: `error connecting: PASSWORD = "***" and password=*** in logs`,
		},
		{
			name:     "single-quoted password with escaped quote",
			input:    "password = 'secret\\'quote' dbname=appdb",
			expected: "password = '***' dbname=appdb",
		},
		{
			name:     "double-quoted password with escaped quote",
			input:    `PASSWORD="secret\"quote" dbname=appdb`,
			expected: `PASSWORD="***" dbname=appdb`,
		},
		{
			name:     "single-quoted password with escaped backslash",
			input:    `password='secret\\value' dbname=appdb`,
			expected: `password='***' dbname=appdb`,
		},
		{
			name:     "unterminated single-quoted password redacts to end",
			input:    "failed with password='unterminated secret value",
			expected: "failed with password='***",
		},
		{
			name:     "unterminated double-quoted password redacts to end",
			input:    `failed with PASSWORD="unterminated secret value`,
			expected: `failed with PASSWORD="***`,
		},
		{
			name:     "non-sensitive error message",
			input:    "dbparity: test failed for component \"charging-ledger\" package \"enterprise/internal/charging/ledger\"",
			expected: "dbparity: test failed for component \"charging-ledger\" package \"enterprise/internal/charging/ledger\"",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dbparity.RedactDSN(tc.input)
			if got != tc.expected {
				t.Errorf("RedactDSN(%q)\ngot:  %q\nwant: %q", tc.input, got, tc.expected)
			}
			if !strings.Contains(tc.expected, "secret") && strings.Contains(got, "secret") {
				t.Errorf("RedactDSN(%q) leaked secret: %q", tc.input, got)
			}
		})
	}
}

func TestFormatList(t *testing.T) {
	cat := dbparity.DefaultCatalog()
	textOut := dbparity.FormatList(cat)

	for _, comp := range cat.Components {
		if !strings.Contains(textOut, comp.ID) {
			t.Errorf("FormatList output missing component ID %q", comp.ID)
		}
		for _, tp := range comp.TestPackages {
			if !strings.Contains(textOut, tp) {
				t.Errorf("FormatList output missing test package %q for component %q", tp, comp.ID)
			}
		}
	}

	jsonOut, err := dbparity.FormatListJSON(cat)
	if err != nil {
		t.Fatalf("FormatListJSON failed: %v", err)
	}

	var parsed []map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("FormatListJSON returned invalid JSON: %v", err)
	}
	if len(parsed) != len(cat.Components) {
		t.Errorf("expected %d entries in JSON list, got %d", len(cat.Components), len(parsed))
	}
}

func TestCommandPlan_Cmd(t *testing.T) {
	plan := dbparity.CommandPlan{
		ComponentID: "charging-ledger",
		Package:     "enterprise/internal/charging/ledger",
		Backend:     "postgres-direct",
		Args:        []string{"go", "test", "-tags=integration", "./enterprise/internal/charging/ledger"},
		Env:         []string{"AIP_REQUIRE_POSTGRES=1"},
	}

	baseEnv := []string{"PATH=/usr/bin"}
	cmd := plan.Cmd(context.Background(), baseEnv)
	if cmd == nil {
		t.Fatal("expected non-nil *exec.Cmd")
	}

	if vals := envValues(cmd.Env, "AIP_REQUIRE_POSTGRES"); len(vals) == 0 || vals[len(vals)-1] != "1" {
		t.Errorf("cmd.Env missing expected vars: %v", cmd.Env)
	}
	if vals := envValues(cmd.Env, "PATH"); len(vals) == 0 || vals[len(vals)-1] != "/usr/bin" {
		t.Errorf("cmd.Env missing expected vars: %v", cmd.Env)
	}
}

func TestCommandPlan_Cmd_NormalizesEnvironmentWithoutDuplicates(t *testing.T) {
	plan := dbparity.CommandPlan{
		ComponentID: "charging-ledger",
		Package:     "enterprise/internal/charging/ledger",
		Backend:     "postgres-direct",
		Args:        []string{"go", "test", "-tags=integration", "./enterprise/internal/charging/ledger"},
		Env: []string{
			"AIP_REQUIRE_POSTGRES=1",
			"AIP_TEST_POSTGRES_DSN=postgres://admin:secret@localhost:5432/admin_db",
		},
	}

	baseEnv := []string{
		"PATH=/usr/bin",
		"AIP_REQUIRE_POSTGRES=0",
		"AIP_TEST_POSTGRES_DSN=",
		"OTHER_VAR=value",
	}

	cmd := plan.Cmd(context.Background(), baseEnv)
	if cmd == nil {
		t.Fatal("expected non-nil *exec.Cmd")
	}

	requireVals := envValues(cmd.Env, "AIP_REQUIRE_POSTGRES")
	if len(requireVals) != 1 {
		t.Errorf("expected exactly 1 AIP_REQUIRE_POSTGRES in cmd.Env, got %d (all env: %v)", len(requireVals), cmd.Env)
	} else if requireVals[0] != "1" {
		t.Errorf("expected AIP_REQUIRE_POSTGRES=1 in cmd.Env, got %q", requireVals[0])
	}

	dsnVals := envValues(cmd.Env, "AIP_TEST_POSTGRES_DSN")
	if len(dsnVals) != 1 {
		t.Errorf("expected exactly 1 AIP_TEST_POSTGRES_DSN in cmd.Env, got %d (all env: %v)", len(dsnVals), cmd.Env)
	} else if dsnVals[0] != "postgres://admin:secret@localhost:5432/admin_db" {
		t.Errorf("expected AIP_TEST_POSTGRES_DSN to be overridden with admin DSN fallback, got %q", dsnVals[0])
	}

	if n := len(envValues(cmd.Env, "PATH")); n != 1 {
		t.Errorf("expected PATH to be preserved, got count %d", n)
	}
	if n := len(envValues(cmd.Env, "OTHER_VAR")); n != 1 {
		t.Errorf("expected OTHER_VAR to be preserved, got count %d", n)
	}
}

func TestCommandPlan_Cmd_WindowsPseudoEnvVars(t *testing.T) {
	t.Run("preserves distinct pseudo-vars with latest-wins and deterministic overrides", func(t *testing.T) {
		plan := dbparity.CommandPlan{
			ComponentID: "charging-ledger",
			Package:     "enterprise/internal/charging/ledger",
			Backend:     "postgres-direct",
			Args:        []string{"go", "test", "-tags=integration", "./enterprise/internal/charging/ledger"},
			Env: []string{
				"OVERRIDE_VAR=overridden_value",
				"INJECTED_VAR_A=injected_val_a",
				"INJECTED_VAR_B=injected_val_b",
			},
		}

		baseEnv := []string{
			"=C:=C:\\repo_old",
			"=D:=D:\\work",
			"FOO=first",
			"BAR=bar_val",
			"foo=second",
			"=C:=C:\\repo",
			"OVERRIDE_VAR=original_value",
			"PATH=C:\\Windows\\System32",
		}

		cmd := plan.Cmd(context.Background(), baseEnv)
		if cmd == nil {
			t.Fatal("expected non-nil *exec.Cmd")
		}

		expected := []string{
			"=C:=C:\\repo",
			"=D:=D:\\work",
			"foo=second",
			"BAR=bar_val",
			"OVERRIDE_VAR=overridden_value",
			"PATH=C:\\Windows\\System32",
			"INJECTED_VAR_A=injected_val_a",
			"INJECTED_VAR_B=injected_val_b",
		}

		if !slices.Equal(cmd.Env, expected) {
			t.Errorf("cmd.Env mismatch:\ngot:  %#v\nwant: %#v", cmd.Env, expected)
		}
	})

	t.Run("pseudo-vars with preflight and plan inspection", func(t *testing.T) {
		baseEnv := []string{
			"=C:=C:\\repo",
			"=D:=D:\\work",
			"aip_test_postgres_dsn=postgres://user:pass@localhost:5432/db",
		}
		opts := dbparity.PlanOptions{
			BaseEnv: baseEnv,
		}
		plans, err := dbparity.Plan(dbparity.ModePostgresDirect, opts)
		if err != nil {
			t.Fatalf("unexpected Plan error: %v", err)
		}
		if len(plans) == 0 {
			t.Fatal("expected non-empty plans")
		}
		cmd := plans[0].Cmd(context.Background(), baseEnv)
		foundC := false
		foundD := false
		for _, e := range cmd.Env {
			if e == "=C:=C:\\repo" {
				foundC = true
			}
			if e == "=D:=D:\\work" {
				foundD = true
			}
		}
		if !foundC || !foundD {
			t.Errorf("cmd.Env missing pseudo vars: %v", cmd.Env)
		}
	})
}

func TestRun_ListMode(t *testing.T) {
	var stdout, stderr strings.Builder
	err := dbparity.Run(context.Background(), dbparity.ModeList, dbparity.PlanOptions{}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("unexpected error running list mode: %v", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got: %s", stderr.String())
	}
	out := stdout.String()
	for _, comp := range dbparity.DefaultCatalog().Components {
		if !strings.Contains(out, comp.ID) {
			t.Errorf("expected stdout to contain component %q", comp.ID)
		}
	}
}

func TestRun_Errors(t *testing.T) {
	tests := []struct {
		name          string
		mode          dbparity.RunnerMode
		opts          dbparity.PlanOptions
		wantErrMsg    string
		wantErrSubstr string
	}{
		{
			name:          "invalidMode",
			mode:          "invalid-mode",
			wantErrMsg:    "expected error for invalid mode",
			wantErrSubstr: "unknown runner mode",
		},
		{
			name:          "componentFilterError",
			mode:          dbparity.ModeSQLite,
			opts:          dbparity.PlanOptions{ComponentID: "invalid-comp"},
			wantErrMsg:    "expected error for invalid component",
			wantErrSubstr: "unknown component",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := dbparity.Run(context.Background(), tc.mode, tc.opts, &stdout, &stderr)
			if err == nil {
				t.Fatal(tc.wantErrMsg)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Errorf("expected %s error, got: %v", tc.wantErrSubstr, err)
			}
		})
	}
}

type stubExitError struct {
	code int
	msg  string
}

func (s *stubExitError) Error() string {
	if s.msg != "" {
		return s.msg
	}
	return fmt.Sprintf("exit status %d", s.code)
}

func (s *stubExitError) ExitCode() int {
	return s.code
}

func TestRunStepError_UnwrapAndRedaction(t *testing.T) {
	inner := &stubExitError{
		code: 42,
		msg:  "failed connecting to postgres://user:secret@localhost:5432/db: exit status 42",
	}

	stepErr := &dbparity.RunStepError{
		Component: "charging-ledger",
		Package:   "enterprise/internal/charging/ledger",
		Backend:   "postgres-direct",
		Err:       inner,
	}

	// Verify Unwrap preserves cause
	if !errors.Is(stepErr, inner) {
		t.Errorf("expected errors.Is(stepErr, inner) to be true")
	}

	var exitCoder dbparity.ExitCoder
	if !errors.As(stepErr, &exitCoder) {
		t.Fatalf("expected errors.As(stepErr, &exitCoder) to match")
	}
	if exitCoder.ExitCode() != 42 {
		t.Errorf("exitCoder.ExitCode() = %d, want 42", exitCoder.ExitCode())
	}

	// Verify Error() redacts credentials
	errStr := stepErr.Error()
	if strings.Contains(errStr, "secret") {
		t.Errorf("stepErr.Error() leaked credentials: %s", errStr)
	}
	if !strings.Contains(errStr, "postgres://user:***@localhost:5432/db") {
		t.Errorf("stepErr.Error() missing redacted DSN: %s", errStr)
	}
}

func TestMapExitStatus(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected int
	}{
		{
			name:     "nil error returns 0",
			err:      nil,
			expected: 0,
		},
		{
			name:     "direct context.Canceled returns 130",
			err:      context.Canceled,
			expected: 130,
		},
		{
			name: "wrapped context.Canceled in RunStepError returns 130",
			err: &dbparity.RunStepError{
				Component: "charging-ledger",
				Package:   "enterprise/internal/charging/ledger",
				Backend:   "sqlite",
				Err:       context.Canceled,
			},
			expected: 130,
		},
		{
			name:     "direct ExitCoder returns its code",
			err:      &stubExitError{code: 42},
			expected: 42,
		},
		{
			name: "wrapped ExitCoder in RunStepError returns its code",
			err: &dbparity.RunStepError{
				Component: "charging-ledger",
				Package:   "enterprise/internal/charging/ledger",
				Backend:   "sqlite",
				Err:       &stubExitError{code: 77},
			},
			expected: 77,
		},
		{
			name:     "generic error returns 1",
			err:      errors.New("generic execution failure"),
			expected: 1,
		},
		{
			name: "wrapped generic error in RunStepError returns 1",
			err: &dbparity.RunStepError{
				Component: "charging-ledger",
				Package:   "enterprise/internal/charging/ledger",
				Backend:   "sqlite",
				Err:       errors.New("generic execution failure"),
			},
			expected: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dbparity.MapExitStatus(tc.err)
			if got != tc.expected {
				t.Errorf("MapExitStatus(%v) = %d, want %d", tc.err, got, tc.expected)
			}
		})
	}
}

func TestRun_ErrorPropagation(t *testing.T) {
	tests := []struct {
		name                string
		setup               func() (context.Context, func(cmd *exec.Cmd) error)
		wantStepErr         bool
		checkCanceled       bool
		wantCanceled        bool
		wantStepErrCanceled bool
		wantExit            int
	}{
		{
			name: "preservesExitCode",
			setup: func() (context.Context, func(cmd *exec.Cmd) error) {
				stubErr := &stubExitError{code: 42}
				return context.Background(), func(cmd *exec.Cmd) error { return stubErr }
			},
			wantStepErr: true,
			wantExit:    42,
		},
		{
			name: "preservesContextCanceled",
			setup: func() (context.Context, func(cmd *exec.Cmd) error) {
				return context.Background(), func(cmd *exec.Cmd) error { return context.Canceled }
			},
			checkCanceled: true,
			wantCanceled:  true,
			wantExit:      130,
		},
		{
			name: "canceledContextWithExitCoder",
			setup: func() (context.Context, func(cmd *exec.Cmd) error) {
				ctx, cancel := context.WithCancel(context.Background())
				stubErr := &stubExitError{code: 1, msg: "signal: killed"}
				return ctx, func(cmd *exec.Cmd) error {
					cancel()
					<-ctx.Done()
					return stubErr
				}
			},
			wantStepErr:         true,
			checkCanceled:       true,
			wantCanceled:        true,
			wantStepErrCanceled: true,
			wantExit:            130,
		},
		{
			name: "aliveContextWithExitCoder",
			setup: func() (context.Context, func(cmd *exec.Cmd) error) {
				stubErr := &stubExitError{code: 42, msg: "exit status 42"}
				return context.Background(), func(cmd *exec.Cmd) error { return stubErr }
			},
			wantStepErr:   true,
			checkCanceled: true,
			wantCanceled:  false,
			wantExit:      42,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			ctx, runner := tc.setup()
			opts := dbparity.PlanOptions{
				ComponentID: "concurrency-authority",
				CmdRunner:   runner,
			}
			err := dbparity.Run(ctx, dbparity.ModeSQLite, opts, &stdout, &stderr)
			if err == nil {
				t.Fatal("expected Run to return an error")
			}
			if tc.wantStepErr {
				var stepErr *dbparity.RunStepError
				if !errors.As(err, &stepErr) {
					t.Fatalf("expected Run to return *RunStepError, got: %T (%v)", err, err)
				}
				if stepErr.Component != "concurrency-authority" {
					t.Errorf("stepErr.Component = %q, want 'concurrency-authority'", stepErr.Component)
				}
				if stepErr.Backend != "sqlite" {
					t.Errorf("stepErr.Backend = %q, want 'sqlite'", stepErr.Backend)
				}
				if tc.wantStepErrCanceled && stepErr.Err != context.Canceled {
					t.Errorf("stepErr.Err = %v, want context.Canceled", stepErr.Err)
				}
			}
			if tc.checkCanceled {
				isCanceled := errors.Is(err, context.Canceled)
				if tc.wantCanceled && !isCanceled {
					t.Fatalf("expected errors.Is(err, context.Canceled) to be true, got: %v", err)
				}
				if !tc.wantCanceled && isCanceled {
					t.Errorf("expected errors.Is(err, context.Canceled) to be false")
				}
			}
			if exitCode := dbparity.MapExitStatus(err); exitCode != tc.wantExit {
				t.Errorf("dbparity.MapExitStatus(err) = %d, want %d", exitCode, tc.wantExit)
			}
		})
	}
}

func TestMissingDSN(t *testing.T) {
	dsnVars := []string{"AIP_TEST_POSTGRES_DSN", "AIP_TEST_POSTGRES_ADMIN_DSN", "AIP_MANAGED_POSTGRES_DSN"}
	tests := []struct {
		name             string
		mode             dbparity.RunnerMode
		useRun           bool
		baseEnv          []string
		wantErrSubstring []string
		checkNoLeak      bool
	}{
		{
			name:             "planPostgresDirect_scrubbedEmpty",
			mode:             dbparity.ModePostgresDirect,
			baseEnv:          []string{},
			wantErrSubstring: dsnVars,
			checkNoLeak:      true,
		},
		{
			name:             "planPostgresDirect_unrelatedEnv",
			mode:             dbparity.ModePostgresDirect,
			baseEnv:          []string{"PATH=/usr/bin", "FOO=BAR", "USER=tester"},
			wantErrSubstring: dsnVars,
			checkNoLeak:      true,
		},
		{
			name: "planPostgresDirect_whitespaceDSNs",
			mode: dbparity.ModePostgresDirect,
			baseEnv: []string{
				"AIP_TEST_POSTGRES_DSN=   ",
				"AIP_TEST_POSTGRES_ADMIN_DSN=\t \n",
				"AIP_MANAGED_POSTGRES_DSN=  ",
			},
			wantErrSubstring: dsnVars,
			checkNoLeak:      true,
		},
		{
			name:             "planAll",
			mode:             dbparity.ModeAll,
			baseEnv:          []string{},
			wantErrSubstring: []string{"AIP_TEST_POSTGRES_DSN"},
		},
		{
			name:             "runPostgresDirect_noCommandInvocation",
			mode:             dbparity.ModePostgresDirect,
			useRun:           true,
			baseEnv:          []string{},
			wantErrSubstring: []string{"AIP_TEST_POSTGRES_DSN"},
		},
		{
			name:             "runAll_noCommandInvocation",
			mode:             dbparity.ModeAll,
			useRun:           true,
			baseEnv:          []string{},
			wantErrSubstring: []string{"AIP_TEST_POSTGRES_DSN"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.useRun {
				var stdout, stderr strings.Builder
				cmdInvocationCount := 0
				opts := dbparity.PlanOptions{
					BaseEnv: tc.baseEnv,
					CmdRunner: func(cmd *exec.Cmd) error {
						cmdInvocationCount++
						return nil
					},
				}
				err = dbparity.Run(context.Background(), tc.mode, opts, &stdout, &stderr)
				if err == nil {
					t.Fatal("expected Run to fail without DSN")
				}
				if cmdInvocationCount != 0 {
					t.Fatalf("expected 0 commands invoked when DSN is missing, got %d", cmdInvocationCount)
				}
			} else {
				var plans []dbparity.CommandPlan
				plans, err = dbparity.Plan(tc.mode, dbparity.PlanOptions{BaseEnv: tc.baseEnv})
				if err == nil {
					t.Fatalf("expected Plan to fail without DSN, got plans: %+v", plans)
				}
				if len(plans) != 0 {
					t.Errorf("expected 0 plans on error, got %d", len(plans))
				}
			}
			errMsg := err.Error()
			for _, want := range tc.wantErrSubstring {
				if !strings.Contains(errMsg, want) {
					t.Errorf("error message %q should name %s", errMsg, want)
				}
			}
			if tc.checkNoLeak && (strings.Contains(errMsg, "password=") || strings.Contains(errMsg, "postgres://")) {
				t.Errorf("error message leaked secret or DSN: %q", errMsg)
			}
		})
	}
}

func TestPlan_PostgresDirect_Aliases(t *testing.T) {
	tests := []struct {
		name            string
		baseEnv         []string
		wantInjectedDSN string
	}{
		{
			name:    "runtime DSN alias",
			baseEnv: []string{"AIP_TEST_POSTGRES_DSN=postgres://app:secret@localhost:5432/appdb"},
		},
		{
			name:    "legacy managed DSN alias",
			baseEnv: []string{"AIP_MANAGED_POSTGRES_DSN=postgres://legacy:secret@localhost:5432/legacydb"},
		},
		{
			name:            "admin DSN fallback alias injects runtime DSN",
			baseEnv:         []string{"AIP_TEST_POSTGRES_ADMIN_DSN=postgres://admin:secret@localhost:5432/admindb"},
			wantInjectedDSN: "postgres://admin:secret@localhost:5432/admindb",
		},
		{
			name:    "lowercase_runtime_dsn",
			baseEnv: []string{"aip_test_postgres_dsn=postgres://user:pass@localhost:5432/db"},
		},
		{
			name:            "mixed_case_admin_dsn_injects_runtime",
			baseEnv:         []string{"Aip_Test_Postgres_Admin_Dsn=postgres://admin:pass@localhost:5432/admin"},
			wantInjectedDSN: "postgres://admin:pass@localhost:5432/admin",
		},
		{
			name:    "mixed_case_legacy_managed_dsn",
			baseEnv: []string{"aip_managed_postgres_dsn=postgres://legacy:pass@localhost:5432/legacy"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plans, err := dbparity.Plan(dbparity.ModePostgresDirect, dbparity.PlanOptions{BaseEnv: tc.baseEnv})
			if err != nil {
				t.Fatalf("unexpected Plan error: %v", err)
			}
			if len(plans) == 0 {
				t.Fatal("expected non-empty plans")
			}
			if tc.wantInjectedDSN != "" && !slices.Contains(plans[0].Env, "AIP_TEST_POSTGRES_DSN="+tc.wantInjectedDSN) {
				t.Errorf("expected plan.Env to contain AIP_TEST_POSTGRES_DSN fallback to %q, got: %v", tc.wantInjectedDSN, plans[0].Env)
			}
		})
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found from %s", dir)
		}
		dir = parent
	}
}

// validatePostgresDirectWrapperAST inspects parsed AST files of a test package to ensure:
// 1. Exactly one canonical TestDBParity_PostgresDirect test function is declared.
// 2. TestDBParity_PostgresDirect (or its local helper call graph) invokes SkipUnlessPostgres.
// 3. TestDBParity_PostgresDirect (or its local helper call graph) NEVER invokes SkipUnlessPostgresPooled.
func validatePostgresDirectWrapperAST(files []*ast.File) error {
	localFuncs := make(map[string]*ast.FuncDecl)
	var directDecls []*ast.FuncDecl

	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			localFuncs[fn.Name.Name] = fn
			if fn.Name.Name == "TestDBParity_PostgresDirect" {
				directDecls = append(directDecls, fn)
			}
		}
	}

	if len(directDecls) == 0 {
		return errors.New("missing canonical TestDBParity_PostgresDirect function declaration")
	}
	if len(directDecls) > 1 {
		return fmt.Errorf("multiple (%d) declarations of TestDBParity_PostgresDirect found", len(directDecls))
	}

	fn := directDecls[0]
	if fn.Body == nil {
		return errors.New("TestDBParity_PostgresDirect has empty function body")
	}

	visitedFuncs := make(map[string]bool)
	callsDirectGate := false
	callsPooledGate := false

	var inspectBody func(body *ast.BlockStmt)
	inspectBody = func(body *ast.BlockStmt) {
		if body == nil {
			return
		}
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				selName := fun.Sel.Name
				if selName == "SkipUnlessPostgresPooled" {
					callsPooledGate = true
				}
				if selName == "SkipUnlessPostgres" {
					callsDirectGate = true
				}
			case *ast.Ident:
				identName := fun.Name
				if identName == "SkipUnlessPostgresPooled" {
					callsPooledGate = true
				}
				if identName == "SkipUnlessPostgres" {
					callsDirectGate = true
				}
				if helper, exists := localFuncs[identName]; exists && !visitedFuncs[identName] {
					visitedFuncs[identName] = true
					inspectBody(helper.Body)
				}
			}
			return true
		})
	}

	inspectBody(fn.Body)

	if callsPooledGate {
		return errors.New("TestDBParity_PostgresDirect invokes SkipUnlessPostgresPooled (direct parity must never use pooler gate)")
	}
	if !callsDirectGate {
		return errors.New("TestDBParity_PostgresDirect does not invoke SkipUnlessPostgres")
	}

	return nil
}

func TestValidatePostgresDirectWrapper(t *testing.T) {
	tests := []struct {
		name             string
		filename         string
		src              string
		wantErrMsg       string
		wantErrSubstring string
	}{
		{
			name:     "direct_pooled_gate_call_rejected",
			filename: "dbparity_postgres_test.go",
			src: `package testpkg_test
import (
	"testing"
	"github.com/aiproxer/aiproxer/internal/testkit"
)
func TestDBParity_PostgresDirect(t *testing.T) {
	adminDSN, runtimeDSN := testkit.SkipUnlessPostgresPooled(t)
	_ = adminDSN
	_ = runtimeDSN
}
`,
			wantErrMsg:       "expected validation to reject wrapper calling SkipUnlessPostgresPooled directly",
			wantErrSubstring: "SkipUnlessPostgresPooled",
		},
		{
			name:     "helper_pooled_gate_call_rejected",
			filename: "dbparity_postgres_test.go",
			src: `package testpkg_test
import (
	"testing"
	"github.com/aiproxer/aiproxer/internal/testkit"
)
func setupPooled(t *testing.T) {
	testkit.SkipUnlessPostgresPooled(t)
}
func TestDBParity_PostgresDirect(t *testing.T) {
	setupPooled(t)
}
`,
			wantErrMsg:       "expected validation to reject wrapper delegating to helper calling SkipUnlessPostgresPooled",
			wantErrSubstring: "SkipUnlessPostgresPooled",
		},
		{
			name:     "missing_wrapper_rejected",
			filename: "other_test.go",
			src: `package testpkg_test
import "testing"
func TestOtherThing(t *testing.T) {}
`,
			wantErrMsg:       "expected validation to fail when TestDBParity_PostgresDirect is missing",
			wantErrSubstring: "missing canonical",
		},
		{
			name:     "no_gate_call_rejected",
			filename: "dbparity_postgres_test.go",
			src: `package testpkg_test
import "testing"
func TestDBParity_PostgresDirect(t *testing.T) {
	t.Log("no gate call here")
}
`,
			wantErrMsg:       "expected validation to fail when TestDBParity_PostgresDirect does not call SkipUnlessPostgres",
			wantErrSubstring: "does not invoke SkipUnlessPostgres",
		},
		{
			name:     "direct_call_accepted",
			filename: "dbparity_postgres_test.go",
			src: `package testpkg_test
import (
	"testing"
	"github.com/aiproxer/aiproxer/internal/testkit"
)
func TestDBParity_PostgresDirect(t *testing.T) {
	dsn := testkit.SkipUnlessPostgres(t)
	_ = dsn
}
`,
		},
		{
			name:     "helper_delegation_accepted",
			filename: "dbparity_postgres_test.go",
			src: `package testpkg_test
import (
	"testing"
	"github.com/aiproxer/aiproxer/internal/testkit"
)
func setupDirect(t *testing.T) string {
	return testkit.SkipUnlessPostgres(t)
}
func TestDBParity_PostgresDirect(t *testing.T) {
	dsn := setupDirect(t)
	_ = dsn
}
`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, tc.filename, tc.src, 0)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			err = validatePostgresDirectWrapperAST([]*ast.File{f})
			if tc.wantErrSubstring != "" {
				if err == nil {
					t.Fatal(tc.wantErrMsg)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstring) {
					t.Errorf("expected error mentioning %q, got: %v", tc.wantErrSubstring, err)
				}
				return
			}
			if err != nil {
				t.Errorf("expected valid direct wrapper to pass, got: %v", err)
			}
		})
	}
}

func TestPostgresDirect_AllCatalogPackagesUseDirectGate(t *testing.T) {
	root := repoRoot(t)
	cat := dbparity.DefaultCatalog()

	for _, comp := range cat.Components {
		for _, pkg := range comp.TestPackages {
			absPkg := filepath.Join(root, filepath.FromSlash(pkg))
			entries, err := os.ReadDir(absPkg)
			if err != nil {
				t.Fatalf("read dir %s: %v", absPkg, err)
			}
			fset := token.NewFileSet()
			var files []*ast.File
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
					continue
				}
				fpath := filepath.Join(absPkg, entry.Name())
				f, err := parser.ParseFile(fset, fpath, nil, 0)
				if err != nil {
					t.Fatalf("parse %s: %v", fpath, err)
				}
				files = append(files, f)
			}
			if err := validatePostgresDirectWrapperAST(files); err != nil {
				t.Errorf("component %q package %q direct wrapper AST validation failed: %v", comp.ID, pkg, err)
			}
		}
	}
}

func TestPlan_PostgresDirect_DuplicateAliasesAndPrecedence(t *testing.T) {
	tests := []struct {
		name        string
		baseEnv     []string
		wantErr     bool
		wantDSN     string
		forbidInErr string
	}{
		{
			name: "duplicate_aliases_latest_wins",
			baseEnv: []string{
				"AIP_TEST_POSTGRES_DSN=postgres://first:pass@localhost:5432/first",
				"aip_test_postgres_dsn=postgres://second:pass@localhost:5432/second",
			},
			wantDSN: "AIP_TEST_POSTGRES_DSN=postgres://second:pass@localhost:5432/second",
		},
		{
			name: "duplicate_aliases_latest_cleared_fails_preflight",
			baseEnv: []string{
				"aip_test_postgres_dsn=postgres://first:secret_password@localhost:5432/first",
				"AIP_TEST_POSTGRES_DSN=",
			},
			wantErr:     true,
			forbidInErr: "secret_password",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := dbparity.PlanOptions{BaseEnv: tc.baseEnv}
			plans, err := dbparity.Plan(dbparity.ModePostgresDirect, opts)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected Plan to fail when latest duplicate alias is empty")
				}
				if strings.Contains(err.Error(), tc.forbidInErr) {
					t.Errorf("preflight error leaked DSN credentials: %s", err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected Plan error: %v", err)
			}
			cmd := plans[0].Cmd(context.Background(), opts.BaseEnv)
			vals := envValues(cmd.Env, "AIP_TEST_POSTGRES_DSN")
			for _, v := range vals {
				if "AIP_TEST_POSTGRES_DSN="+v != tc.wantDSN {
					t.Errorf("expected effective value to be second DSN with canonical key, got: %s", "AIP_TEST_POSTGRES_DSN="+v)
				}
			}
			if len(vals) != 1 {
				t.Errorf("expected exactly 1 AIP_TEST_POSTGRES_DSN in cmd.Env, got %d", len(vals))
			}
		})
	}
}

func allModeOpts(runner func(*exec.Cmd) error) dbparity.PlanOptions {
	return dbparity.PlanOptions{
		BaseEnv:   []string{dbparity.EnvTestPostgresDSN + "=postgres://u:p@localhost/db"},
		CmdRunner: runner,
	}
}

func cmdBackend(cmd *exec.Cmd) string {
	if slices.Contains(cmd.Args, "-tags=integration") {
		return "postgres-direct"
	}
	return "sqlite"
}

func TestRun_AllMode_RunsBackendsConcurrently(t *testing.T) {
	var stdout, stderr strings.Builder
	started := map[string]chan struct{}{"sqlite": make(chan struct{}), "postgres-direct": make(chan struct{})}
	var once sync.Map

	err := dbparity.Run(context.Background(), dbparity.ModeAll, allModeOpts(func(cmd *exec.Cmd) error {
		self := cmdBackend(cmd)
		if _, loaded := once.LoadOrStore(self, true); !loaded {
			close(started[self])
		}
		other := "sqlite"
		if self == other {
			other = "postgres-direct"
		}
		select {
		case <-started[other]:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the other backend never started: backends ran sequentially")
		}
	}), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run(ModeAll) = %v, want both backends running at the same time", err)
	}
}

func TestRun_AllMode_KeepsPerBackendOrderAndCoversEveryPlan(t *testing.T) {
	var stdout, stderr strings.Builder
	var mu sync.Mutex
	got := map[string][]string{}

	err := dbparity.Run(context.Background(), dbparity.ModeAll, allModeOpts(func(cmd *exec.Cmd) error {
		mu.Lock()
		defer mu.Unlock()
		backend := cmdBackend(cmd)
		got[backend] = append(got[backend], cmd.Args[len(cmd.Args)-1])
		return nil
	}), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run(ModeAll) = %v", err)
	}

	plans, err := dbparity.Plan(dbparity.ModeAll, allModeOpts(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{}
	for _, p := range plans {
		want[p.Backend] = append(want[p.Backend], p.Args[len(p.Args)-1])
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("executed commands per backend = %v, want %v", got, want)
	}
}

func TestRun_AllMode_FailureStopsTheOtherBackendAndIsReported(t *testing.T) {
	var stdout, stderr strings.Builder
	stubErr := &stubExitError{code: 7}
	failed := make(chan struct{})
	sqliteStarted := make(chan struct{})
	var startOnce sync.Once
	var sqliteRuns atomic.Int32

	err := dbparity.Run(context.Background(), dbparity.ModeAll, allModeOpts(func(cmd *exec.Cmd) error {
		if cmdBackend(cmd) == "postgres-direct" {
			<-sqliteStarted
			close(failed)
			return stubErr
		}
		sqliteRuns.Add(1)
		startOnce.Do(func() { close(sqliteStarted) })
		select {
		case <-failed:
			// Give the failure time to cancel the group before this command
			// returns, so the next sqlite command must not start.
			time.Sleep(100 * time.Millisecond)
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("postgres never ran")
		}
	}), &stdout, &stderr)

	var stepErr *dbparity.RunStepError
	if !errors.As(err, &stepErr) {
		t.Fatalf("Run(ModeAll) = %T (%v), want *RunStepError", err, err)
	}
	if stepErr.Backend != "postgres-direct" {
		t.Errorf("reported backend = %q, want the failing postgres-direct", stepErr.Backend)
	}
	if got := dbparity.MapExitStatus(err); got != 7 {
		t.Errorf("exit status = %d, want 7", got)
	}
	if n := sqliteRuns.Load(); n != 1 {
		t.Errorf("sqlite commands started = %d, want 1: the failure must stop the other backend", n)
	}
}

func TestRun_AllMode_CallerCancellationIsReported(t *testing.T) {
	var stdout, stderr strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := dbparity.Run(ctx, dbparity.ModeAll, allModeOpts(func(*exec.Cmd) error { return nil }), &stdout, &stderr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(ModeAll) with a canceled context = %v, want context.Canceled", err)
	}
}

func TestRun_AllMode_CommandOutputIsNotInterleaved(t *testing.T) {
	var stdout, stderr strings.Builder
	const perCommand = 50
	line := strings.Repeat("x", 1000)

	err := dbparity.Run(context.Background(), dbparity.ModeAll, allModeOpts(func(cmd *exec.Cmd) error {
		marker := cmdBackend(cmd)[:1]
		for range perCommand {
			_, _ = fmt.Fprintln(cmd.Stdout, marker+line)
		}
		return nil
	}), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines)%perCommand != 0 {
		t.Fatalf("got %d lines, want a multiple of %d", len(lines), perCommand)
	}
	for i := 0; i < len(lines); i += perCommand {
		for _, l := range lines[i : i+perCommand] {
			if l[0] != lines[i][0] {
				t.Fatalf("one command's output was interleaved with another's at line %d", i)
			}
		}
	}
}
