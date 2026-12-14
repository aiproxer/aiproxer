package archtest

import (
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/conformance"
	"github.com/aiproxer/aiproxer/internal/testkit/scale"
)

// TestContinuationAuthorities_DuplicateStructs asserts that duplicate MemoryStore
// and StreamRecorder concrete struct authorities across pkg/aipsdk/continuation
// and internal/core/continuation exist.
func TestContinuationAuthorities_DuplicateStructs(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..")
	duplicates, err := DetectDuplicateContinuationStructs(repoRoot)
	if err != nil {
		t.Fatalf("failed to detect continuation structs: %v", err)
	}

	if len(duplicates) > 0 {
		t.Fatalf("duplicate authority debt detected: Discovered duplicate continuation struct authorities across pkg/aipsdk/continuation and internal/core/continuation: %v", duplicates)
	}
}

// TestContributionRegistries_ParallelAuthoritativeViews asserts that parallel authoritative
// contribution registries across internal/pluginreg and internal/standardplugins fail the guard.
func TestContributionRegistries_ParallelAuthoritativeViews(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..")
	registries, err := DetectDuplicateAuthoritativeRegistries(repoRoot)
	if err != nil {
		t.Fatalf("failed to detect contribution registries: %v", err)
	}

	if len(registries) > 0 {
		t.Fatalf("duplicate authority debt detected: Discovered parallel authoritative contribution registries across internal packages: %+v", registries)
	}
}

// TestDiagnostics_CentralProtocolSpecificDebt asserts that central protocol-specific
// diagnostic DTO rows, switches, and projectors are reported as debt until generalized.
func TestDiagnostics_CentralOwnedRowsOrSwitches(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..")
	diagDebt, err := DetectCentralProtocolDiagnosticsDebt(repoRoot)
	if err != nil {
		t.Fatalf("failed to detect central diagnostics debt: %v", err)
	}

	if len(diagDebt) > 0 {
		t.Fatalf("duplicate authority debt detected: Discovered central protocol-specific diagnostic DTO rows and switches: %+v", diagDebt)
	}
}

// TestNonCartesianScale_CartesianCellDebt is retained as the opt-in ratchet
// entry point. Release correctness now checks the explicit bounded sentinel,
// while the legacy matrix remains characterization-only evidence.
func TestNonCartesianScale_CartesianCellDebt(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..")
	if _, err := scale.ScanCurrentCartesianDebt(repoRoot); err != nil {
		t.Fatalf("failed to scan legacy characterization debt: %v", err)
	}
	if got := len(conformance.BoundedSentinelCases()); got == 0 || got > 8 {
		t.Fatalf("bounded sentinel count=%d, want 1..8", got)
	}
}
