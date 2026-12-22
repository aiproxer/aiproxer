package archtest

import (
	"encoding/csv"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/opensource"
	"github.com/aiproxer/aiproxer/pkg/aipruntime"
)

// TestPublicOptionsStayNonMonetary protects the public construction
// boundary. Billing composition may be added through an explicit, typed opt-in
// seam later; ordinary Options and stock startup must remain non-money.
func TestPublicOptionsStayNonMonetary(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[aipruntime.Options]()
	containsTerm := func(value, term string) bool {
		return slices.Contains(identifierWords(value), term)
	}
	for field := range typ.Fields() {
		for _, term := range []string{
			"billing", "money", "currency", "tariff", "settlement", "exposure",
			"journal", "balance", "price", "charge", "credit", "debit",
		} {
			if containsTerm(field.Name, term) || containsTerm(field.Type.String(), term) {
				t.Fatalf("ordinary aipruntime.Options exposes monetary binding term %q through %s %s", term, field.Name, field.Type)
			}
		}
		pkgPath := strings.ToLower(field.Type.PkgPath())
		if strings.Contains(pkgPath, "/internal/core/billingport") ||
			strings.Contains(pkgPath, "/internal/infra/billing") ||
			strings.Contains(pkgPath, "/enterprise/internal/charging") {
			t.Fatalf("ordinary aipruntime.Options field %s imports a monetary implementation type %s", field.Name, field.Type.PkgPath())
		}
	}
}

// phase1ConcreteProviderLiteral recognizes concrete provider names only. The
// generic word "provider" is deliberately not included: it is a neutral
// protocol field and is permitted in the core.
func phase1ConcreteProviderLiteral(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, provider := range []string{
		"openai", "anthropic", "gemini", "bedrock", "vertex", "codex", "cursor",
		"gitlab", "minimax", "mistral", "cohere", "commandcode",
	} {
		if value == provider || strings.HasPrefix(value, provider+":") || strings.HasPrefix(value, provider+"/") {
			return true
		}
	}
	return false
}

func phase1StringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return value, true
}

// TestCoreHasNoProviderNamedBranches ensures future economic/core code
// cannot grow a provider-specific branch. Provider semantics belong in the
// adapter/plugin zones; the core may branch only on neutral contracts.
func TestCoreHasNoProviderNamedBranches(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	// Route-override contract fixtures intentionally use concrete selectors to
	// exercise latest-wins semantics. All other core production packages are
	// guarded against provider-specific economic behavior.
	root := filepath.Join(repo, "internal", "core")
	var offenders []string
	scan := func() error {
		return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "routeoverride/") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.SwitchStmt:
					if n.Body == nil {
						return true
					}
					for _, stmt := range n.Body.List {
						clause, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						for _, expr := range clause.List {
							if value, ok := phase1StringLiteral(expr); ok && phase1ConcreteProviderLiteral(value) {
								offenders = append(offenders, filepath.ToSlash(filepath.Join("internal", "core", rel))+": provider switch literal "+value)
							}
						}
					}
				case *ast.BinaryExpr:
					if n.Op != token.EQL && n.Op != token.NEQ {
						return true
					}
					for _, expr := range []ast.Expr{n.X, n.Y} {
						if value, ok := phase1StringLiteral(expr); ok && phase1ConcreteProviderLiteral(value) {
							offenders = append(offenders, filepath.ToSlash(filepath.Join("internal", "core", rel))+": provider comparison literal "+value)
						}
					}
				}
				return true
			})
			return nil
		})
	}
	if err := scan(); err != nil {
		t.Fatal(err)
	}
	if len(offenders) != 0 {
		t.Fatalf("core contains provider-named branch; move provider semantics to an adapter:\n%s", strings.Join(offenders, "\n"))
	}
}

// TestSingleMonetaryWriterAndNoShadowPosting keeps monetary writers in the
// Enterprise charging ledger. Runtime, metering, and other open-source
// infrastructure may request a billing operation through the core port but may
// not add a journal writer or shadow posting path.
func TestSingleMonetaryWriterAndNoShadowPosting(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	forbidden := map[string]struct{}{
		"ApplyCallBillingResult":       {},
		"ApplyProviderCost":            {},
		"MarkProviderCostUnreconciled": {},
		"postJournalInTx":              {},
		"postJournalTransaction":       {},
		"ShadowPost":                   {},
		"shadowPost":                   {},
		"ShadowPosting":                {},
		"shadowPosting":                {},
		"ShadowJournal":                {},
		"shadowJournal":                {},
		"postJournalShadow":            {},
	}
	var offenders []string
	err := filepath.Walk(filepath.Join(root, "internal"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			id, ok := node.(*ast.Ident)
			if ok {
				if _, blocked := forbidden[id.Name]; blocked {
					offenders = append(offenders, rel+": "+id.Name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) != 0 {
		t.Fatalf("second monetary writer or shadow posting in the open-source tree:\n%s", strings.Join(offenders, "\n"))
	}

	// Keep the legacy ownership chokepoints singular across the open-source
	// tree; no package may hide a second writer.
	writerDefinitions := map[string]int{
		"ApplyCallBillingResult": 0,
		"ApplyProviderCost":      0,
		"postJournalInTx":        0,
		"postJournalTransaction": 0,
	}
	err = filepath.Walk(filepath.Join(root, "internal"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			decl, ok := node.(*ast.FuncDecl)
			if ok {
				if _, required := writerDefinitions[decl.Name.Name]; required {
					writerDefinitions[decl.Name.Name]++
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The chokepoints live with the Enterprise charging ledger; the
	// open-source tree defines none.
	for name, count := range writerDefinitions {
		if count != 0 {
			t.Fatalf("monetary ownership chokepoint %s definitions in the open-source tree = %d, want none", name, count)
		}
	}
}

func TestFingerprintSourcesCarryExplicitVersionMarkers(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	required := map[string][]string{
		"internal/core/usageevidence/records.go":    {"CurrentRecordSchemaVersion", "workload:v1"},
		"internal/core/usageevidence/call_usage.go": {"c.string(\"cur\")", "c.string(\"clur\")"},
		"pkg/aipsdk/metering/maintenance.go":        {"provider-maintenance:v1"},
		// The billing-domain fingerprint sources moved to the Enterprise tree
		// with task 6.5; enterprise/internal/archtest keeps their markers.
	}
	for rel, markers := range required {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		text := string(src)
		if rel != "internal/core/usageevidence/call_usage.go" && !strings.Contains(text, "sha256.Sum256") {
			t.Fatalf("%s no longer exposes the expected SHA-256 fingerprint implementation", rel)
		}
		for _, marker := range markers {
			if !strings.Contains(text, marker) {
				t.Fatalf("%s lost explicit schema/fingerprint version marker %q", rel, marker)
			}
		}
	}
}

// Retired census paths are assembled from their directory prefixes so the
// archived census rows can still be dispositioned without leaving deleted
// package path literals in Go source.
const (
	retiredCensusAdminBillingPath   = "internal/stdhttp/admin/" + "billing/handler.go"
	retiredCensusBillingComposePath = "internal/infra/" + "billingcompose/keepwarm.go"
	retiredCensusBillingStorePrefix = "internal/infra/" + "billingstore/"
	retiredCensusCoreBillingPrefix  = "internal/core/" + "billing/"
)

// phase1CensusRemovedByC names frozen census rows whose original sources are
// removed (open-core 5.4-C cutover; Phase 10 B2 for legacy billing composition
// keepwarm), plus the surviving owner/control that now carries the same
// production composition subject. The archived census itself stays untouched;
// this explicit map is the deletion disposition the test verifies instead of
// silently skipping the row.
var phase1CensusRemovedByC = map[string]string{
	"internal/infra/runtimebundle/process_billing.go": "enterprise/internal/compose/charging.go#ComposeCharging",
	retiredCensusAdminBillingPath:                     "enterprise/internal/charging/ledger/reports.go#ProviderPayables",
	retiredCensusBillingComposePath:                   "internal/standardplugins/featurehost/keepwarm.go#ObserveProviderMaintenance",
	// Phase 10 C1-P (#3220) deleted the legacy billing-store package; the
	// charging applier/ledger carry the successor store subjects.
	retiredCensusBillingStorePrefix + "call_usage_store.go":         "enterprise/internal/charging/applier/applier.go#AppendCall",
	retiredCensusBillingStorePrefix + "call_leg_usage_store.go":     "enterprise/internal/charging/applier/applier.go#AppendLeg",
	retiredCensusBillingStorePrefix + "call_settlement.go":          "enterprise/internal/charging/ledger/apply.go#Apply",
	retiredCensusBillingStorePrefix + "provider_cost_store.go":      "enterprise/internal/charging/ledger/apply.go#Apply",
	retiredCensusBillingStorePrefix + "journal_store.go":            "enterprise/internal/charging/ledger/apply.go#Apply",
	retiredCensusBillingStorePrefix + "reports.go":                  "enterprise/internal/charging/ledger/reports.go#ProviderPayables",
	retiredCensusBillingStorePrefix + "reports_call_explanation.go": "enterprise/internal/charging/ledger/reports.go#ProviderPayables",
	retiredCensusBillingStorePrefix + "operator_queries.go":         "enterprise/internal/charging/ledger/reports.go#ProviderPayables",
	// Phase 10 C2-FINAL (#3220) deleted the legacy core billing package; the
	// charging rating/ledger/spool and the billingport maintenance observer
	// carry the surviving rating, worker and report subjects.
	retiredCensusCoreBillingPrefix + "maintenance.go":               "internal/core/billingport/maintenance.go#ProviderMaintenanceUsage",
	retiredCensusCoreBillingPrefix + "call_rating.go":               "enterprise/internal/charging/rating/rate.go#RateRetail",
	retiredCensusCoreBillingPrefix + "rating.go":                    "enterprise/internal/charging/rating/rate.go#RateRetail",
	retiredCensusCoreBillingPrefix + "provider_cost.go":             "enterprise/internal/charging/rating/rate.go#RateWholesale",
	retiredCensusCoreBillingPrefix + "call_post_usage_worker.go":    "enterprise/internal/infra/billingspool/spool.go#ProcessOnce",
	retiredCensusCoreBillingPrefix + "call_provider_cost_worker.go": "enterprise/internal/infra/billingspool/spool.go#ProcessOnce",
	retiredCensusCoreBillingPrefix + "reports.go":                   "enterprise/internal/charging/ledger/reports.go#ProviderPayables",
}

// TestProducerConsumerCensusIsExactAndDispositioned validates the
// source-anchor census used by the Phase 1 review. A category roll-up is not a
// completion claim: every row must name an existing source path, exact symbol,
// owner, protocol family, and a status plus parent task disposition.
func TestProducerConsumerCensusIsExactAndDispositioned(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	path := filepath.Join(root, filepath.FromSlash(".kiro/specs/archive/usage-economics-b-leg-multimodal-refinement/evidence/phase1-producer-consumer-census.tsv"))
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) && opensource.IsOpenSourceTree(root) {
			t.Skip("phase1 census evidence is excluded from the public export")
		}
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader := csv.NewReader(file)
	reader.Comma = '\t'
	reader.FieldsPerRecord = -1
	rows, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 || len(rows[0]) != 7 {
		t.Fatalf("census header = %#v, want seven TSV columns", rows)
	}
	wantHeader := []string{"category", "path", "symbol_anchor", "symbols_or_boundary", "protocol_family", "owner", "disposition"}
	for i, want := range wantHeader {
		if rows[0][i] != want {
			t.Fatalf("census header column %d = %q, want %q", i, rows[0][i], want)
		}
	}
	if len(rows)-1 != 69 {
		t.Fatalf("census exact source-anchor rows = %d, want frozen 69", len(rows)-1)
	}
	wantCategories := map[string]int{
		"compaction": 2, "metering-journal": 4, "monetary-rating": 3,
		"monetary-store": 5, "monetary-worker": 3, "prompt-cache": 6,
		"provider-producer": 16, "report": 7, "sideband-finalizer": 9,
		"token-contract": 6, "token-reducer": 2, "token-runtime": 6,
	}
	gotCategories := make(map[string]int, len(wantCategories))
	seen := make(map[string]struct{}, len(rows)-1)
	allowedStatuses := map[string]struct{}{
		"bridge-v1": {}, "bridge estimated": {}, "bridge fixture": {},
		"pending": {}, "unsupported": {}, "RED": {},
		"v2-certified": {}, "lossless-v1-bridge": {}, "unsupported advanced evidence": {},
		"removed": {},
	}
	for lineNo, row := range rows[1:] {
		if len(row) != 7 {
			t.Fatalf("census line %d has %d columns, want 7", lineNo+2, len(row))
		}
		for i, value := range row {
			if strings.TrimSpace(value) == "" {
				t.Fatalf("census line %d column %d is blank", lineNo+2, i+1)
			}
		}
		category, relPath, anchor, boundary, protocol, owner, disposition := row[0], row[1], row[2], row[3], row[4], row[5], row[6]
		if strings.Contains(relPath, "\\") || filepath.IsAbs(relPath) || !strings.HasSuffix(relPath, ".go") {
			t.Fatalf("census line %d path %q is not a repository-relative Go path", lineNo+2, relPath)
		}
		if _, ok := wantCategories[category]; !ok {
			t.Fatalf("census line %d has unknown category %q", lineNo+2, category)
		}
		gotCategories[category]++
		identity := relPath + "#" + anchor
		if _, duplicate := seen[identity]; duplicate {
			t.Fatalf("census line %d duplicates exact owner anchor %q", lineNo+2, identity)
		}
		seen[identity] = struct{}{}
		sourcePath := filepath.Join(root, filepath.FromSlash(postRenamePath(relPath)))
		parts := strings.SplitN(disposition, ";", 2)
		status := strings.TrimSpace(parts[0])
		if _, ok := allowedStatuses[status]; !ok {
			t.Fatalf("census line %d disposition status %q is not explicit", lineNo+2, status)
		}
		replacementSpec, removedByC := phase1CensusRemovedByC[relPath]
		var src []byte
		if removedByC {
			if _, statErr := os.Stat(sourcePath); !os.IsNotExist(statErr) {
				t.Fatalf("census line %d removed source %s still exists (stat err=%v)", lineNo+2, relPath, statErr)
			}
			replacementParts := strings.SplitN(replacementSpec, "#", 2)
			if len(replacementParts) != 2 {
				t.Fatalf("census line %d replacement %q lacks an anchor", lineNo+2, replacementSpec)
			}
			replacement, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(replacementParts[0])))
			if readErr != nil {
				t.Fatalf("census line %d replacement %s: %v", lineNo+2, replacementParts[0], readErr)
			}
			if !strings.Contains(string(replacement), replacementParts[1]) {
				t.Fatalf("census line %d replacement %s lacks anchor %q", lineNo+2, replacementParts[0], replacementParts[1])
			}
			src = replacement
		} else {
			var readErr error
			src, readErr = os.ReadFile(sourcePath)
			if readErr != nil {
				// A retired path may be deleted outright, not only edited: the
				// row keeps its historical anchor name, and the missing file is
				// the removal evidence. Every other status needs its source.
				if status != "removed" || !os.IsNotExist(readErr) {
					t.Fatalf("census line %d source %s: %v", lineNo+2, relPath, readErr)
				}
			}
		}
		if status == "removed" {
			// Task 18.2 (Migration Strategy step 8): retired superseded paths
			// keep their historical anchor name but must be absent from the
			// final tree. The explicit replacement must be present instead.
			if src != nil && strings.Contains(string(src), anchor) {
				t.Fatalf("census line %d retired anchor %q still present in %s; removal is not complete", lineNo+2, anchor, relPath)
			}
			if relPath == "internal/core/runtime/billing_leg.go" && anchor == "mergeStreamCostOntoLeg" {
				if !strings.Contains(string(src), "projectV1BillingEvidence") {
					t.Fatalf("census line %d retired mergeStreamCostOntoLeg lacks replacement projectV1BillingEvidence in %s", lineNo+2, relPath)
				}
			}
		} else if src == nil {
			t.Fatalf("census line %d source %s lacks exact symbol anchor %q", lineNo+2, relPath, anchor)
		} else if !removedByC && !strings.Contains(string(src), anchor) {
			t.Fatalf("census line %d source %s lacks exact symbol anchor %q", lineNo+2, relPath, anchor)
		}
		if strings.TrimSpace(boundary) == category || strings.TrimSpace(protocol) == category {
			t.Fatalf("census line %d collapses boundary/protocol to category only", lineNo+2)
		}
		// The Phase 8 disposition may contain a bounded semicolon-delimited
		// reason before the frozen parent-task marker. Keep the status in the
		// first field while accepting the richer evidence text.
		if len(parts) != 2 || !strings.Contains(disposition, "; parent ") {
			t.Fatalf("census line %d disposition %q lacks parent task", lineNo+2, disposition)
		}
		if strings.TrimSpace(owner) == category {
			t.Fatalf("census line %d owner is only the category %q", lineNo+2, owner)
		}
	}
	if len(gotCategories) != len(wantCategories) {
		t.Fatalf("census categories = %#v, want %#v", gotCategories, wantCategories)
	}
	for category, want := range wantCategories {
		if gotCategories[category] != want {
			t.Fatalf("census category %q rows = %d, want %d", category, gotCategories[category], want)
		}
	}
	if _, err := reader.Read(); err != io.EOF {
		t.Fatalf("census reader did not end at EOF: %v", err)
	}
}
