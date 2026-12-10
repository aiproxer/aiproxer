package archtest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Requirement 11.5-11.9 shrinkage evidence and machine-checkable gate.
// ADR 0008 connector-architecture overlay is measured and ratcheted separately
// from the legacy convergence delta (main-spec historical ≥800-line target).
// Path-marker feature overlays are driven by a single table.

func TestShrinkage_BaselineInventoryLocked(t *testing.T) {
	t.Parallel()
	// Recorded numbers below are ceilings, not exact pins: constants and tables
	// may shrink freely, but nothing may grow above the recorded value. Content
	// hashes are not pinned here at all.
	if RuntimeConvergenceMinNetLineReduction > 548 {
		t.Fatalf("min reduction %d exceeds recorded ceiling 548", RuntimeConvergenceMinNetLineReduction)
	}
	if ConnectorArchitectureOverlayMax > 3550 {
		t.Fatalf("connector overlay cap %d exceeds recorded ceiling 3550", ConnectorArchitectureOverlayMax)
	}
	if BackendResourcePoolOverlayMax > 381 {
		t.Fatalf("backend resource pool overlay cap %d exceeds recorded ceiling 381", BackendResourcePoolOverlayMax)
	}
	if GenericCompatibleBackendOverlayMax > 946 {
		t.Fatalf("generic compatible overlay cap %d exceeds recorded ceiling 946", GenericCompatibleBackendOverlayMax)
	}
	if BillingHostCompositionOverlayMax > 428 {
		t.Fatalf("billing host composition overlay cap %d exceeds recorded ceiling 428", BillingHostCompositionOverlayMax)
	}
	if AtomicOwnedResourceLifecycleOverlayMax > 92 {
		t.Fatalf("atomic owned resource lifecycle overlay cap %d exceeds recorded ceiling 92", AtomicOwnedResourceLifecycleOverlayMax)
	}
	markerOverlays := 0
	for _, spec := range pathMarkerOverlaySpecs {
		if len(spec.markers) > 0 {
			markerOverlays++
		}
	}
	if markerOverlays > 11 || len(pathMarkerOverlaySpecs) > 12 {
		t.Fatalf("overlay table: got %d substring overlays and %d total, want at most 11 and 12 respectively", markerOverlays, len(pathMarkerOverlaySpecs))
	}
	if UsageEconomicsOverlayMax > 1588 {
		t.Fatalf("usage economics overlay cap %d exceeds recorded ceiling 1588", UsageEconomicsOverlayMax)
	}
	wantGrowth := []growthFile{
		{path: "internal/infra/runtimebundle/accounting_recovery.go", baseline: 0},
		{path: "internal/infra/runtimebundle/external_billing.go", baseline: 0},
		{path: "internal/infra/runtimebundle/observation_economic_bridge.go", baseline: 0},
		{path: "internal/infra/runtimebundle/operator_reports.go", baseline: 0},
		{path: "internal/infra/runtimebundle/shadow_v2_compose.go", baseline: 0},
		{path: "internal/stdhttp/admin/billing/operator.go", baseline: 0},
		{path: "pkg/aipruntime/billing.go", baseline: 0},
		{path: "internal/infra/runtimebundle/production_options.go", baseline: 80},
		{path: "internal/infra/runtimebundle/process_billing.go", baseline: 75},
	}
	usageEconomics := growthSpec(t, "Usage economics")
	if len(usageEconomics.files) > len(wantGrowth) {
		t.Fatalf("usage economics growth table: got %d files, want at most %d", len(usageEconomics.files), len(wantGrowth))
	}
	for i, got := range usageEconomics.files {
		if got.path != wantGrowth[i].path {
			t.Fatalf("usage economics growth file[%d] = %+v, want path %+v", i, got, wantGrowth[i])
		}
		if got.baseline > wantGrowth[i].baseline {
			t.Fatalf("usage economics growth file[%d] baseline %d exceeds recorded ceiling %d", i, got.baseline, wantGrowth[i].baseline)
		}
	}
	if GeoIPIngressOverlayMax > 700 {
		t.Fatalf("GeoIP ingress overlay cap %d exceeds recorded ceiling 700", GeoIPIngressOverlayMax)
	}
	if ReasoningSemanticCompressionOverlayMax > 366 {
		t.Fatalf("reasoning semantic compression overlay cap %d exceeds recorded ceiling 366", ReasoningSemanticCompressionOverlayMax)
	}
	if TerminalDecisionFeatureExtensionOverlayMax > 622 {
		t.Fatalf("terminal decision feature extension overlay cap %d exceeds recorded ceiling 622", TerminalDecisionFeatureExtensionOverlayMax)
	}
	if IngressSelfDefenseOverlayMax > 1610 {
		t.Fatalf("ingress self-defense overlay cap %d exceeds recorded ceiling 1610", IngressSelfDefenseOverlayMax)
	}
	if APIKeyCredentialCompositionOverlayMax > 75 {
		t.Fatalf("api-key credential composition overlay cap %d exceeds recorded ceiling 75", APIKeyCredentialCompositionOverlayMax)
	}
	want := []AffectedSurfaceBaseline{
		{Tree: "internal/infra/runtimebundle", BaselineLines: 10169}, // also includes +26 for native ACP (#2093) and +10 Spec B retained-budget wiring
		{Tree: "internal/infra/runtimehost", BaselineLines: 3056},
		{Tree: "internal/stdhttp", BaselineLines: 4728}, // includes +58 for write deadlines (#2091)
		{Tree: "cmd/aipstd", BaselineLines: 998},        // +13 frontend logger wiring
		{Tree: "pkg/aipruntime", BaselineLines: 1037},
	}
	if len(RuntimeConvergenceAffectedSurfaces) > len(want) {
		t.Fatalf("surface count: got %d want at most %d", len(RuntimeConvergenceAffectedSurfaces), len(want))
	}
	sum := 0
	for i, got := range RuntimeConvergenceAffectedSurfaces {
		if got.Tree != want[i].Tree {
			t.Fatalf("surface[%d]: got %+v want tree %+v", i, got, want[i])
		}
		if got.BaselineLines > want[i].BaselineLines {
			t.Fatalf("surface[%d] baseline %d exceeds recorded ceiling %d", i, got.BaselineLines, want[i].BaselineLines)
		}
		sum += got.BaselineLines
	}
	if sum > 19988 {
		t.Fatalf("baseline total: got %d want at most 19988", sum)
	}
}

func TestShrinkage_GenericOverlayIgnoresSiblingWorktrees(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	production := filepath.Join(root, "internal", "core", "compatible_ownership.go")
	sibling := filepath.Join(root, ".worktrees", "other", "internal", "core", "compatible_ownership.go")
	tools := filepath.Join(root, "tools", "compatible_admission.go")
	vendor := filepath.Join(root, "vendor", "compatible_admission.go")
	for _, path := range []string{production, sibling, tools, vendor} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package core\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	overlay := pathOverlayByName(t, root, "Generic compatible")
	want := []string{"internal/core/compatible_ownership.go", "tools/compatible_admission.go", "vendor/compatible_admission.go"}
	if len(overlay.Files) != len(want) || overlay.Files[0] != want[0] || overlay.Files[1] != want[1] || overlay.Files[2] != want[2] {
		t.Fatalf("overlay files = %v, want %v", overlay.Files, want)
	}
	if overlay.Lines != 3 {
		t.Fatalf("overlay lines = %d, want 3", overlay.Lines)
	}
}

func TestShrinkage_AtomicOverlaySelectsPrimitives(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	production := filepath.Join(root, "internal", "infra", "runtimebundle", "process_owner.go")
	unrelated := filepath.Join(root, "internal", "infra", "runtimebundle", "build_persistence.go")
	for _, path := range []string{production, unrelated} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package runtimebundle\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	overlay := pathOverlayByName(t, root, "Atomic owned resource lifecycle")
	want := []string{"internal/infra/runtimebundle/process_owner.go"}
	if len(overlay.Files) != len(want) || overlay.Files[0] != want[0] {
		t.Fatalf("overlay files = %v, want %v", overlay.Files, want)
	}
	if overlay.Lines != 1 {
		t.Fatalf("overlay lines = %d, want 1", overlay.Lines)
	}
}

func TestShrinkage_BackendResourcePoolOverlaySelectsOnlyPoolFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	selected := filepath.Join(root, "internal", "infra", "runtimebundle", "backend_resource_pool.go")
	testFile := filepath.Join(root, "internal", "infra", "runtimebundle", "backend_resource_pool_test.go")
	unrelated := filepath.Join(root, "internal", "infra", "runtimebundle", "backend_resource_pool_helper.go")
	for _, path := range []string{selected, testFile, unrelated} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package runtimebundle\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	overlay := pathOverlayByName(t, root, "Backend resource pool")
	if overlay.Max > 381 {
		t.Fatalf("overlay max = %d, want at most 381", overlay.Max)
	}
	want := []string{"internal/infra/runtimebundle/backend_resource_pool.go"}
	if len(overlay.Files) != len(want) || overlay.Files[0] != want[0] {
		t.Fatalf("overlay files = %v, want %v", overlay.Files, want)
	}
	if overlay.Lines != 1 {
		t.Fatalf("overlay lines = %d, want 1", overlay.Lines)
	}
}

func TestShrinkage_NativePlanningOverlayOwnsOnlyItsNewFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	want := []string{
		"internal/infra/runtimebundle/native_enrollment.go",
		"internal/infra/runtimebundle/native_plan.go",
		"internal/infra/runtimebundle/native_requester.go",
		"internal/infra/runtimebundle/native_responses_seam.go",
		"internal/infra/runtimebundle/native_signer.go",
		"pkg/aipruntime/native_responses.go",
	}
	for _, path := range append(slices.Clone(want), "internal/infra/runtimebundle/native_plan_extra.go",
		"tools/fixture/internal/infra/runtimebundle/native_plan.go", "internal/infra/runtimebundle/native_plan_test.go",
		"pkg/aipruntime/native_responses_test.go") {
		file := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	overlay := pathOverlayByName(t, root, "Native planning and credential binding")
	if overlay.Max != NativePlanningOverlayMax || !overlay.Pass || overlay.Lines != len(want) || !slices.Equal(overlay.Files, want) {
		t.Fatalf("native overlay = %+v; want only %v, at most %d lines", overlay, want, NativePlanningOverlayMax)
	}
	if err := os.WriteFile(filepath.Join(root, want[0]), []byte("package p\n"+strings.Repeat("\n", NativePlanningOverlayMax)), 0o600); err != nil {
		t.Fatal(err)
	}
	if grown := pathOverlayByName(t, root, overlay.Name); grown.Pass {
		t.Fatalf("native overlay accepted growth outside its cap: %+v", grown)
	}
}

func TestShrinkage_ConnectorOverlayExactMeasured(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	overlay, err := MeasureConnectorArchitectureOverlay(root)
	if err != nil {
		t.Fatal(err)
	}
	if overlay.Lines > ConnectorArchitectureOverlayMax {
		t.Fatalf("connector overlay: measured %d exceeds cap %d (files=%v)", overlay.Lines, ConnectorArchitectureOverlayMax, overlay.Files)
	}
	if !overlay.Pass {
		t.Fatal("overlay Pass must be true when lines <= Max")
	}
	if len(overlay.Files) == 0 {
		t.Fatal("overlay must select at least one production file")
	}
	for _, f := range overlay.Files {
		if !strings.HasPrefix(f, "internal/infra/runtimebundle/") {
			t.Fatalf("overlay file outside expected host/discovery surface: %s", f)
		}
		if strings.HasSuffix(f, "_test.go") {
			t.Fatalf("overlay must not include tests: %s", f)
		}
	}
}

func TestShrinkage_MeasureDeterministicTotals(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	if m.BaselineTotal > 19988 {
		t.Fatalf("baseline total: got %d want at most 19988", m.BaselineTotal)
	}
	if m.RequiredMax > -548 {
		t.Fatalf("required max delta: got %d want at most -548", m.RequiredMax)
	}
	if len(m.Surfaces) > 5 {
		t.Fatalf("surfaces: got %d want at most 5", len(m.Surfaces))
	}
	recomputed := 0
	for _, s := range m.Surfaces {
		n, err := CountNonTestGoLines(filepath.Join(root, filepath.FromSlash(s.Tree)))
		if err != nil {
			t.Fatal(err)
		}
		if s.CurrentLines != n {
			t.Fatalf("%s: measurement %d != recount %d", s.Tree, s.CurrentLines, n)
		}
		if s.Delta != s.CurrentLines-s.BaselineLines {
			t.Fatalf("%s: delta inconsistency %d", s.Tree, s.Delta)
		}
		recomputed += s.CurrentLines
	}
	if m.CurrentTotal != recomputed {
		t.Fatalf("current total: got %d want %d", m.CurrentTotal, recomputed)
	}
	if m.Delta != m.CurrentTotal-m.BaselineTotal {
		t.Fatalf("aggregate delta inconsistency: %d", m.Delta)
	}
	overlayLines := 0
	wantPass := m.ConvergenceDelta <= m.RequiredMax
	for _, o := range m.Overlays {
		overlayLines += o.Lines
		wantPass = wantPass && o.Pass
	}
	if m.ConvergenceDelta != m.Delta-overlayLines {
		t.Fatalf("convergence delta inconsistency: got %d want %d-%d", m.ConvergenceDelta, m.Delta, overlayLines)
	}
	if m.Pass != wantPass {
		t.Fatalf("pass flag inconsistency: pass=%v convergence=%+d", m.Pass, m.ConvergenceDelta)
	}
}

func TestShrinkage_ReportSectionIncludesVerdict(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	section, m, err := FormatRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"## Runtime-convergence net shrinkage (Req 11.5)",
		"Baseline SHA: `" + RuntimeConvergenceShrinkageBaselineSHA + "`",
		"| **TOTAL** |",
		"ADR 0008 connector-architecture overlay",
		"Billing host composition overlay lines:",
		"Atomic owned resource lifecycle overlay lines:",
		"Keep-warm orchestration overlay lines:",
		"Backend resource pool overlay lines:",
		"GeoIP ingress overlay lines:",
		"Terminal decision feature extension overlay lines:",
		"Usage economics overlay lines:",
		"Config-source ownership overlay lines:",
		"API-key credential composition overlay lines:",
		"Open-core seam growth overlay lines:",
		"Open-core admin seam growth overlay lines:",
		"Open-core serve growth overlay lines:",
		"Host admission seam growth overlay lines:",
		"Ingress admission seam growth overlay lines: `115` (cap `115`;",
		"Tenant tier authority composition growth overlay lines: `10` (cap `10`;",
		"Runtime policy seam growth overlay lines: `259` (cap `259`;",
		"locked pre-#2476 per-file baselines at `" + RuntimePolicyGrowthBaselineSHA + "`",
		"locked pre-#2474 baseline at `" + TenantTierAuthorityGrowthBaselineSHA + "`",
		"locked pre-#2473 per-file baselines at `" + IngressAdmissionGrowthBaselineSHA + "`",
		"locked per-file baselines at `" + SourceOwnershipGrowthBaselineSHA + "`",
		"locked pre-task-4.1 per-file baselines at `" + OpenCoreSeamGrowthBaselineSHA + "`",
		"locked pre-task-4.2 per-file baselines at `" + OpenCoreAdminGrowthBaselineSHA + "`",
		"locked pre-C4 per-file baselines at `" + OpenCoreServeGrowthBaselineSHA + "`",
		"locked pre-#2470 per-file baselines at `" + HostAdmissionGrowthBaselineSHA + "`",
		"Convergence delta (raw − overlays):",
		"Required: convergence delta ≤ -548",
	} {
		if !strings.Contains(section, needle) {
			t.Fatalf("report missing %q\n%s", needle, section)
		}
	}
	if m.Pass {
		if !strings.Contains(section, "Verdict: **PASS**") {
			t.Fatalf("expected PASS verdict in report:\n%s", section)
		}
	} else if !strings.Contains(section, "Verdict: **FAIL**") {
		t.Fatalf("expected FAIL verdict in report:\n%s", section)
	}
}

func TestShrinkage_NetReductionMeetsRequirement115(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	m, err := MeasureRuntimeConvergenceShrinkage(root)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Pass {
		var b strings.Builder
		for _, s := range m.Surfaces {
			fmt.Fprintf(&b, "  %s: %d -> %d (%+d)\n", s.Tree, s.BaselineLines, s.CurrentLines, s.Delta)
		}
		connector := overlayByName(t, m, "Connector")
		for _, o := range m.Overlays {
			if !o.Pass {
				fmt.Fprintf(&b, "  %s: measured %d exceeds cap %d\n", o.Name, o.Lines, o.Max)
			}
		}
		t.Fatalf("Req 11.5 FAIL: raw delta %+d; connector overlay %d/%d; convergence delta %+d (need ≤ %+d)\n%sbaseline_total=%d current_total=%d connector_files=%v",
			m.Delta, connector.Lines, connector.Max, m.ConvergenceDelta, m.RequiredMax,
			b.String(), m.BaselineTotal, m.CurrentTotal, connector.Files)
	}
}

// TestShrinkage_OverlaysArePairwiseDisjoint proves no production file is counted
// by two overlays: connector files seed the exclusion set, each path overlay
// claims only unclaimed files, and the growth allowance skips claimed files, so
// the convergence subtraction never double counts.
func TestShrinkage_OverlaysArePairwiseDisjoint(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	connector, err := MeasureConnectorArchitectureOverlay(root)
	if err != nil {
		t.Fatal(err)
	}
	overlays, err := measurePathMarkerOverlays(root, connector.Files)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]string, len(connector.Files))
	claim := func(path, name string) {
		t.Helper()
		if owner, dup := seen[path]; dup {
			t.Fatalf("file %s counted by both %s and %s", path, owner, name)
		}
		seen[path] = name
	}
	for _, f := range connector.Files {
		claim(f, "Connector")
	}
	for _, o := range overlays {
		for _, f := range o.Files {
			claim(f, o.Name)
		}
	}
	// Compare every full growth allowlist before defensive exclusions or zero
	// growth could conceal overlapping ownership.
	for _, spec := range growthOverlaySpecs {
		for _, f := range spec.files {
			claim(f.path, spec.name)
		}
	}
}

// TestShrinkage_UsageEconomicsOverlayStaysInScannedSurfaces ties the economics
// allowance to the historical scan: every allowlisted file must live under a Req
// 11.5 affected-surface tree, so unscanned areas can never inflate the subtraction.
func TestShrinkage_UsageEconomicsOverlayStaysInScannedSurfaces(t *testing.T) {
	t.Parallel()
	for _, f := range growthSpec(t, "Usage economics").files {
		ok := false
		for _, s := range RuntimeConvergenceAffectedSurfaces {
			if f.path == s.Tree || strings.HasPrefix(f.path, s.Tree+"/") {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("usage economics allowlist file outside scanned surfaces: %s", f.path)
		}
	}
}
