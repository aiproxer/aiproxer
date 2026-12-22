package openresponses_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tokenCounterFields are the canonical and wire-shaped token counter names a
// frontend must never accumulate by hand.
var tokenCounterFields = map[string]bool{
	"InputTokens":      true,
	"OutputTokens":     true,
	"TotalTokens":      true,
	"CacheReadTokens":  true,
	"CacheWriteTokens": true,
	"ReasoningTokens":  true,
	"CachedTokens":     true,
	"PromptTokens":     true,
	"CompletionTokens": true,
}

// TestNoAdHocTokenCounterAccumulationInFrontends bans frontends folding
// canonical usage themselves with += on a token counter (the compact bug
// class: hand-summing ev.TotalTokens diverges from Collected semantics on
// split frames and client-visible replacement). Folding is owned by
// pkg/aipapi accumulators and the protocol state machines under
// internal/plugins/protocols/, whose Usage()/Collected results frontends
// read. The guard lives in this package rather than internal/archtest
// because the staged-package pre-commit gate runs only the packages whose
// files are staged, and internal/archtest currently fails on unrelated
// pre-existing baseline ratchets.
func TestNoAdHocTokenCounterAccumulationInFrontends(t *testing.T) {
	t.Parallel()
	root := usageGuardRepoRoot(t)
	frontendsDir := filepath.Join(root, "internal", "plugins", "frontends")
	violations, scanned, err := scanFrontendsForTokenAccumulation(frontendsDir)
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatalf("scanned no non-test Go files under %s; root resolution is wrong", frontendsDir)
	}
	if len(violations) > 0 {
		t.Fatalf("frontends must not accumulate token counters ad hoc; route usage through StateMachine.Usage()/Collected:\n%s", violations)
	}
}

func scanFrontendsForTokenAccumulation(dir string) (string, int, error) {
	var found []string
	scanned := 0
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", path, parseErr)
		}
		scanned++
		ast.Inspect(file, func(node ast.Node) bool {
			assign, ok := node.(*ast.AssignStmt)
			if !ok || assign.Tok != token.ADD_ASSIGN {
				return true
			}
			for _, lhs := range assign.Lhs {
				if name, ok := tokenCounterLHSName(lhs); ok && tokenCounterFields[name] {
					pos := fset.Position(assign.Pos())
					found = append(found, fmt.Sprintf("%s:%d: %s += ...", pos.Filename, pos.Line, name))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		return "", scanned, err
	}
	slices.Sort(found)
	return strings.Join(found, "\n"), scanned, nil
}

// tokenCounterLHSName returns the counter name an += target accumulates:
// the selector field (x.InputTokens, a.b.TotalTokens, items[i].OutputTokens)
// or a bare identifier with a counter name.
func tokenCounterLHSName(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return tokenCounterLHSName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name, true
	case *ast.Ident:
		return e.Name, true
	default:
		return "", false
	}
}

// usageGuardRepoRoot walks upward from the test working directory to the
// module root, the same resolution pattern internal/archtest uses.
func usageGuardRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for range 16 {
		if _, err := os.Stat(filepath.Join(wd, "go.mod")); err == nil {
			return wd
		}
		parent := filepath.Dir(wd)
		if parent == wd {
			break
		}
		wd = parent
	}
	t.Fatal("could not find go.mod above test working directory")
	return ""
}
