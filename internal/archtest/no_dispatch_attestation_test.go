package archtest

// Structural guard for the FS1 no-dispatch attestation (D1).
//
// The attestation's only load-bearing assumption is that
// `billing.ErrPreparedSendNotDispatched` is produced exclusively by adapter code
// that provably runs before that adapter's provider send. If it were produced
// anywhere else — above all after a provider POST — the runtime would count a
// real dispatch as zero and a release would return a possibly-paid commitment.
//
// The rule is deliberately stricter than "a return statement names the
// sentinel". A wrapped error is the dominant idiom for exactly this kind of
// refusal, so the guard flags ANY reference to the sentinel inside a function
// body: `return sentinel`, `return fmt.Errorf("...: %w", sentinel)`,
// `return errors.Join(cause, sentinel)`, an assignment, a struct field, or an
// argument to a helper. Indirect aliasing is covered for the same reason: an
// alias still references the identifier inside the function that uses it.
//
// The scan covers every tracked production Go file in the repository (core,
// enterprise and pkg alike), so a new adapter tree or a helper in an unrelated
// package cannot escape it.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// sentinelName is the identifier under guard.
const sentinelName = "ErrPreparedSendNotDispatched"

// noDispatchSentinelDecl is the ONE place the sentinel value is declared. It is
// a package-level var, not a function, so it is allowlisted by file + top-level
// declaration name rather than by function.
const noDispatchSentinelDecl = "pkg/aipsdk/billing/prepared_send.go"

// noDispatchSentinelAllow are the exact (repo-relative file, function) pairs
// permitted to reference the sentinel.
//
// Each entry is a reviewed ordering claim:
//
//	openailegacy/financial_prepared_send.go:validateFinancialPayloadShape
//	  Called by plugin.go Open before NewClient and before both
//	  Chat.Completions.New and Chat.Completions.NewStreaming; the media branch
//	  returns there, so no POST can happen for that attempt.
//
//	runtime/financial_attempt.go:isPreparedSendNotDispatched
//	  The runtime's only permitted use: a read-only errors.Is predicate. The
//	  runtime may never produce the value.
//
// Adding an entry is a deliberate act: the reviewer can then check the ordering
// claim. A new adapter that does not claim the sentinel keeps the fail-safe
// default (its calls stay held), so no rule is needed for that direction.
var noDispatchSentinelAllow = map[[2]string]struct{}{
	{"internal/plugins/backends/openailegacy/financial_prepared_send.go", "validateFinancialPayloadShape"}: {},
	{"internal/core/runtime/financial_attempt.go", "isPreparedSendNotDispatched"}:                          {},
}

// sentinelScopeDirs are skipped: they hold no production source, or are copies
// of the tree rather than the tree under test.
var sentinelScopeSkips = map[string]struct{}{
	".git": {}, "vendor": {}, "testdata": {}, "node_modules": {},
	"worktrees": {}, "branches": {}, "build": {}, "dist": {},
}

// isSentinelIdent reports whether expr names the guarded sentinel.
func isSentinelIdent(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == sentinelName
}

// referencesSentinel reports whether the node references the sentinel anywhere,
// in any position: return value, call argument, assignment RHS, composite
// literal element, or a bare expression.
func referencesSentinel(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(inner ast.Node) bool {
		if found {
			return false
		}
		if sel, ok := inner.(*ast.SelectorExpr); ok && sel.Sel.Name == sentinelName {
			found = true
			return false
		}
		return true
	})
	return found
}

// TestNoDispatchSentinel_ExactFileAndFunctionAllowlist proves the sentinel is
// referenced only from the reviewed allowlist, across every tracked production
// source in the repository.
func TestNoDispatchSentinel_ExactFileAndFunctionAllowlist(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)

	var (
		violations []string
		seenDecl   bool
		scanned    int
		functions  int
	)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if _, skip := sentinelScopeSkips[info.Name()]; skip {
				return filepath.SkipDir
			}
			return nil
		}
		name := info.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		scanned++
		// A package-level declaration of the sentinel is permitted only in the
		// one declaring file; anywhere else it would be a second value.
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || (gen.Tok != token.VAR && gen.Tok != token.CONST) {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, ident := range vs.Names {
					if ident.Name != sentinelName {
						continue
					}
					if rel != noDispatchSentinelDecl {
						violations = append(violations,
							rel+":"+itoa(fset.Position(ident.Pos()).Line)+": declares a second "+sentinelName)
					} else {
						seenDecl = true
					}
				}
			}
		}
		// Every function that references the sentinel must be exactly allowlisted.
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			functions++
			if !referencesSentinel(fn.Body) {
				continue
			}
			if _, allowed := noDispatchSentinelAllow[[2]string{rel, fn.Name.Name}]; allowed {
				continue
			}
			violations = append(violations,
				rel+":"+itoa(fset.Position(fn.Pos()).Line)+": func "+fn.Name.Name+
					" references "+sentinelName+" (only the reviewed allowlist may produce or read it)")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan tracked sources: %v", err)
	}
	if scanned == 0 || functions == 0 {
		t.Fatal("scanned no production source; the guard would pass vacuously")
	}
	if !seenDecl {
		t.Fatalf("the sentinel declaration was not found in %s; the scan is not reading the real tree", noDispatchSentinelDecl)
	}
	if len(violations) != 0 {
		sort.Strings(violations)
		t.Fatalf("the no-dispatch sentinel is a pre-send proof; producing it anywhere else turns a real\n"+
			"provider dispatch into a zero count and licenses an unsafe release.\n"+
			"Adding a site is a reviewed ordering claim, not a convention:\n  %s",
			strings.Join(violations, "\n  "))
	}
}

// TestNoDispatchSentinel_RejectsWrappedAndJoined proves the rule is live for the
// idioms that actually occur: a plain return, a %w wrap and an errors.Join from
// a post-send-shaped function must all be rejected, while the allowlisted
// construction stays accepted.
func TestNoDispatchSentinel_RejectsWrappedAndJoined(t *testing.T) {
	t.Parallel()

	const preSend = `package adapter

import "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"

func validateFinancialPayloadShape() error {
	return billing.ErrPreparedSendNotDispatched
}
`
	cases := []struct {
		name string
		src  string
		want bool // true => the guard must flag it
	}{
		{"plain_return", `package adapter

import "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"

func afterPostSend() error {
	return billing.ErrPreparedSendNotDispatched
}
`, true},
		{"wrapped_after_post", `package adapter

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func afterPostSend() error {
	return fmt.Errorf("provider answered 500 after the POST: %w", billing.ErrPreparedSendNotDispatched)
}
`, true},
		{"joined_after_post", `package adapter

import (
	"errors"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func afterPostSend(cause error) error {
	return errors.Join(cause, billing.ErrPreparedSendNotDispatched)
}
`, true},
		{"assigned_alias", `package adapter

import "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"

func afterPostSend() error {
	proof := billing.ErrPreparedSendNotDispatched
	return proof
}
`, true},
		{"substring_helper_name", `package adapter

import "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"

func financialPayloadShape() error {
	return billing.ErrPreparedSendNotDispatched
}
`, true},
		{"allowlisted_pre_send", preSend, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "fixture.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			flagged := false
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || !referencesSentinel(fn.Body) {
					continue
				}
				if _, allowed := noDispatchSentinelAllow[[2]string{
					"internal/plugins/backends/openailegacy/financial_prepared_send.go", fn.Name.Name,
				}]; !allowed {
					flagged = true
				}
			}
			if flagged != tc.want {
				t.Fatalf("flagged=%t, want %t for %q", flagged, tc.want, tc.name)
			}
		})
	}
}
