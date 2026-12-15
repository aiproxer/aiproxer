package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/contracttest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/contract"
)

// TestArch_CancellationHandshake_ABIPolicy validates the ABI policy for cancellation handshake constants and modes.
func TestArch_CancellationHandshake_ABIPolicy(t *testing.T) {
	t.Parallel()

	// 1. Validate exact minor version and feature name
	if backendplugin.ProtocolMinorCancellationHandshake != 8 {
		t.Fatalf("ProtocolMinorCancellationHandshake = %d, want 8", backendplugin.ProtocolMinorCancellationHandshake)
	}
	if backendplugin.FeatureCancellationHandshake != "cancellation_handshake_v1" {
		t.Fatalf("FeatureCancellationHandshake = %q, want %q", backendplugin.FeatureCancellationHandshake, "cancellation_handshake_v1")
	}

	// 2. Validate ABI mutation policy allows the exact constants
	validMinorSymbol := PublicABISymbol{
		Category: "const",
		Name:     "ProtocolMinorCancellationHandshake",
		Detail:   "ProtocolMinorCancellationHandshake uint32 = 8",
	}
	if err := ValidatePublicBackendPluginABIMutation([]PublicABISymbol{validMinorSymbol}); err != nil {
		t.Fatalf("expected valid ProtocolMinorCancellationHandshake to pass ABI mutation validation: %v", err)
	}

	// 3. Validate ABI mutation policy rejects mutated/near-miss values
	mutatedMinorSymbol := PublicABISymbol{
		Category: "const",
		Name:     "ProtocolMinorCancellationHandshake",
		Detail:   "ProtocolMinorCancellationHandshake uint32 = 99",
	}
	if err := ValidatePublicBackendPluginABIMutation([]PublicABISymbol{mutatedMinorSymbol}); err == nil {
		t.Fatal("expected mutated ProtocolMinorCancellationHandshake to be rejected by ABI mutation validation")
	}

	// 4. Validate known cancellation modes
	validModes := []backendplugin.CancelMode{
		backendplugin.CancelModeNone,
		backendplugin.CancelModeProvider,
		backendplugin.CancelModeTransport,
		backendplugin.CancelModeCloseOnly,
	}
	for _, mode := range validModes {
		if err := backendplugin.ValidateCancelMode(mode); err != nil {
			t.Errorf("ValidateCancelMode(%q) failed: %v", mode, err)
		}
	}
}

func TestArch_ContractTCK_ActiveCancellationCertified(t *testing.T) {
	t.Parallel()

	corpus := contract.BaselineScenarioCorpus()
	var foundCancellation bool
	for _, sc := range corpus {
		if sc.Feature == contract.FeatureCancellation {
			foundCancellation = true
			break
		}
	}
	if !foundCancellation {
		t.Fatal("contract.BaselineScenarioCorpus() must include FeatureCancellation scenario")
	}

	result := contracttest.CertificationResult{
		PluginID: "test-plugin",
		Version:  "1.0.0",
		Negotiated: backendplugin.Negotiation{
			Compatible:      true,
			NegotiatedMinor: backendplugin.ProtocolMinorCancellationHandshake,
			EnabledFeatures: []string{backendplugin.FeatureCancellationHandshake},
		},
		ScenarioResults: make([]contracttest.ScenarioResult, len(corpus)),
	}
	for i, sc := range corpus {
		result.ScenarioResults[i] = contracttest.ScenarioResult{
			ID:              string(sc.ID),
			Positive:        true,
			Executed:        true,
			FramesValidated: 1,
			Terminal:        true,
			Cancelled:       sc.Feature == contract.FeatureCancellation,
		}
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("expected valid certification result to pass: %v", err)
	}
}

var evidenceAttributionFunctions = map[string]bool{
	"prepareRecvEvent":                      true,
	"emitUsage":                             true,
	"emitUsageEvidence":                     true,
	"emitUsageTerminal":                     true,
	"consumeBackendUsageEvidenceForAttempt": true,
}

func TestArch_ResponsePipelineEvidenceUsesExplicitAttempt(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	path := filepath.Join(repoRoot(t), "internal", "core", "runtime", "response_pipeline_observations.go")
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse response_pipeline_observations.go: %v", err)
	}

	var found int
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !evidenceAttributionFunctions[fn.Name.Name] {
			continue
		}
		found++
		if !hasAttemptParameter(fn) {
			t.Errorf("%s must receive an explicit *attemptSession", fn.Name.Name)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "attempt" {
				pos := fset.Position(sel.Pos())
				t.Errorf("%s:%d: mutable current-attempt slot used for evidence attribution", path, pos.Line)
			}
			return true
		})
	}
	if found != len(evidenceAttributionFunctions) {
		t.Fatalf("found %d/%d evidence attribution functions", found, len(evidenceAttributionFunctions))
	}
}

func TestArch_ResponsePipelineSidebandIsSwallowedBeforeClientTransform(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	path := filepath.Join(repoRoot(t), "internal", "core", "runtime", "response_pipeline_observations.go")
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse response_pipeline_observations.go: %v", err)
	}

	var prepare, transform *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		switch fn.Name.Name {
		case "prepareRecvEvent":
			prepare = fn
		case "transformClientEvent":
			transform = fn
		}
	}
	if prepare == nil || transform == nil {
		t.Fatal("response pipeline must expose prepareRecvEvent and transformClientEvent")
	}
	if !hasSwallowedAssignment(prepare) {
		t.Fatal("prepareRecvEvent must mark duplicate/internal evidence swallowed")
	}
	if !hasSwallowedGuard(transform) {
		t.Fatal("transformClientEvent must stop before client emission when swallowed")
	}
}

func hasAttemptParameter(fn *ast.FuncDecl) bool {
	if fn.Type == nil || fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		if !isEvidenceAttemptSessionType(field.Type) {
			continue
		}
		for _, name := range field.Names {
			if name.Name == "attempt" {
				return true
			}
		}
	}
	return false
}

func isEvidenceAttemptSessionType(expr ast.Expr) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "attemptSession"
}

func hasSwallowedAssignment(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range assign.Lhs {
			if i >= len(assign.Rhs) || !isField(lhs, "swallowed") {
				continue
			}
			if id, ok := assign.Rhs[i].(*ast.Ident); ok && id.Name == "true" {
				found = true
				return false
			}
		}
		return !found
	})
	return found
}

func hasSwallowedGuard(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		ast.Inspect(ifStmt.Cond, func(child ast.Node) bool {
			if isField(child, "swallowed") {
				found = true
				return false
			}
			return !found
		})
		return !found
	})
	return found
}

func isField(expr ast.Node, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == name
}
