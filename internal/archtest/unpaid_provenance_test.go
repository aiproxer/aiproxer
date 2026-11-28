package archtest

// Structural guard for the trusted internal proven-unpaid writer (BF704
// deferred follow-up 5).
//
// The financial seam refuses proven_unpaid unless an approved producer
// positively proved it for exactly one physical send. That guarantee rests on a
// single load-bearing assumption: the opaque claim can only be minted by the one
// owner-approved producer. The approval list below is the whole of the
// enforcement in the source tree - the seam checks the producer label, and this
// guard decides who may set it.
//
// The guard is deliberately a source-tree allowlist, like the no-dispatch
// attestation guard: adding a producer is a reviewed decision, because an unpaid
// decision returns a held allocation to capacity and could un-bill a send the
// provider really charged.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/opensource"
)

// unpaidMintName is the single opaque constructor under guard.
const unpaidMintName = "PreGenerationAuthRejectionProvenance"

// unpaidMintDeclFile is the ONE file that declares the mint: the neutral port
// that carries the claim.
const unpaidMintDeclFile = "internal/core/billingport/unpaid_provenance.go"

// unpaidMintAllow are the exact (repo-relative file, function) pairs permitted
// to call the mint in production code.
//
// The reviewed ordering claim for the single entry:
//
//	openaicred/runner.go:ExecuteWithPreparedSendPool
//	  The only owner-approved unpaid source. It mints the claim inside the
//	  `FailureAuthInvalid` branch that is reached only after
//	  ClassifyOpenAIAPIError normalized an explicit provider
//	  authentication/authorization rejection, and only for a send whose
//	  prepared-send receipt was already issued. No other branch can reach it,
//	  and the disposition is recorded before the next credential send.
var unpaidMintAllow = map[[2]string]struct{}{
	{"internal/plugins/backends/openaicred/runner.go", "ExecuteWithPreparedSendPool"}: {},
}

// unpaidMintScopeSkips mirror the sentinel guard: no production source, or a
// copy of the tree rather than the tree under test.
var unpaidMintScopeSkips = map[string]struct{}{
	".git": {}, "vendor": {}, "testdata": {}, "node_modules": {},
	"worktrees": {}, "branches": {}, "build": {}, "dist": {},
}

// referencesUnpaidMint reports whether the node names the guarded mint.
func referencesUnpaidMint(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(inner ast.Node) bool {
		if found {
			return false
		}
		if sel, ok := inner.(*ast.SelectorExpr); ok && sel.Sel.Name == unpaidMintName {
			found = true
			return false
		}
		return true
	})
	return found
}

// TestUnpaidProvenanceMint_ExactFileAndFunctionAllowlist proves the one opaque
// unpaid claim is minted only by the approved producer.
func TestUnpaidProvenanceMint_ExactFileAndFunctionAllowlist(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)

	var (
		violations []string
		declared   bool
		scanned    int
	)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if _, skip := unpaidMintScopeSkips[info.Name()]; skip {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(info.Name(), ".go") || strings.HasSuffix(info.Name(), "_test.go") {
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
		// The declaration is permitted only in the port file.
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Name.Name != unpaidMintName {
				continue
			}
			if rel != unpaidMintDeclFile {
				violations = append(violations,
					rel+":"+itoa(fset.Position(fn.Pos()).Line)+": declares a second "+unpaidMintName)
				continue
			}
			declared = true
		}
		// Every production reference must be exactly allowlisted.
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if !referencesUnpaidMint(fn.Body) {
				continue
			}
			if _, allowed := unpaidMintAllow[[2]string{rel, fn.Name.Name}]; allowed {
				continue
			}
			violations = append(violations,
				rel+":"+itoa(fset.Position(fn.Pos()).Line)+": func "+fn.Name.Name+
					" mints an unpaid provenance claim (only the reviewed approved producer may)")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan tracked sources: %v", err)
	}
	if scanned == 0 {
		t.Fatal("scanned no production source; the guard would pass vacuously")
	}
	if !declared {
		t.Fatalf("the mint declaration was not found in %s; the scan is not reading the real tree", unpaidMintDeclFile)
	}
	if len(violations) != 0 {
		sort.Strings(violations)
		t.Fatalf("an unpaid provenance claim returns a held allocation to capacity, so a second\n"+
			"mint site could un-bill a send the provider really charged. Adding one is a\n"+
			"reviewed owner decision, not a convention:\n  %s",
			strings.Join(violations, "\n  "))
	}
}

// TestUnpaidProvenanceSeamRefusesUnclaimedKey pins the seam rule this guard
// protects: a proven_unpaid transition without the approved claim is refused,
// and the refusal is a typed, classification-safe identity.
func TestUnpaidProvenanceSeamRefusesUnclaimedKey(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	for rel, want := range map[string][]string{
		"enterprise/internal/core/billing/financial_funding.go": {
			"ErrFinancialUnpaidProvenance",
			"billingport.UnpaidProducerPreGenerationAuthRejection",
			"validateUnpaidProvenance",
		},
	} {
		text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) && opensource.IsOpenSourceTree(root) {
				t.Skip("unpaid provenance seam source is excluded from the public export")
			}
			t.Fatalf("read %s: %v", rel, err)
		}
		for _, marker := range want {
			if !strings.Contains(string(text), marker) {
				t.Fatalf("%s lost the unpaid provenance seam marker %q", rel, marker)
			}
		}
	}
}
