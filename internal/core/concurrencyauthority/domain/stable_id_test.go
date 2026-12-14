package domain_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestStableIDsMatchLegacyFormat(t *testing.T) {
	t.Parallel()
	dims := domain.Dimensions{Principal: scope.Known("user-1"), Tenant: scope.Known("t 1")}
	leaseSum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s|%s", "ns", "rule-a", "v1", "req-42", dims.Key()))
	wantLease := "cls_" + hex.EncodeToString(leaseSum[:16])
	if got := domain.StableLeaseID("ns", "rule-a", "v1", "req-42", dims); got != wantLease {
		t.Fatalf("StableLeaseID = %q, want legacy %q", got, wantLease)
	}

	ruleIDs := []string{"rule-b", "rule-a"}
	sorted := append([]string(nil), ruleIDs...)
	slices.Sort(sorted)
	setSum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s", "ns", "req-42", strings.Join(sorted, ",")))
	wantSet := "cset_" + hex.EncodeToString(setSum[:16])
	if got := domain.StableSetID("ns", "req-42", ruleIDs); got != wantSet {
		t.Fatalf("StableSetID = %q, want legacy %q", got, wantSet)
	}
	if ruleIDs[0] != "rule-b" {
		t.Fatalf("StableSetID mutated caller order: %v", ruleIDs)
	}
}
