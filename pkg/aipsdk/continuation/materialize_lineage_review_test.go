package continuation_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestMaterialize_CoalescesLegacyProviderBoundLineageWithBackfilledCandidateKey(t *testing.T) {
	ctx := context.Background()
	scope := aipcont.Scope{TenantID: "tenant", PrincipalID: "principal", SessionID: "session"}
	store := aipcont.NewMemoryStore()
	policy := aipcont.StoragePolicy{TTL: time.Hour}
	input := []aipapi.Item{provenanceItem("input", aipapi.RoleUser)}
	output := []aipapi.Item{provenanceItem("output", aipapi.RoleAssistant)}

	parentID, err := store.Reserve(ctx, scope, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutTerminal(ctx, aipcont.ContinuationRecord{
		ID: parentID, Scope: scope, ProfileID: "openresponses", Terminal: true, Policy: policy,
		Lineage: aipcont.Lineage{
			ProfileID: "openresponses", ProviderBound: true,
			ProviderID: "provider-a", Model: "m",
		},
		InputItems: input, OutputItems: output,
	}); err != nil {
		t.Fatal(err)
	}

	childID, err := store.Reserve(ctx, scope, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutTerminal(ctx, aipcont.ContinuationRecord{
		ID: childID, Scope: scope, PreviousID: parentID, ProfileID: "openresponses", Terminal: true, Policy: policy,
		Lineage: aipcont.Lineage{
			ProfileID: "openresponses", ProviderBound: true,
			ProviderID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
		},
		InputItems: input, OutputItems: output,
	}); err != nil {
		t.Fatal(err)
	}

	trajectory, err := aipcont.Materialize(ctx, aipcont.MaterializeInput{
		Store: store, Scope: scope, StartID: childID,
	})
	if err != nil {
		t.Fatalf("Materialize legacy provider-bound chain: %v", err)
	}
	if !trajectory.Lineage.ProviderBound || trajectory.Lineage.ProviderID != "provider-a" || trajectory.Lineage.CandidateKey != "provider-a:m" {
		t.Fatalf("lineage = %+v, want coalesced provider-a:m pin", trajectory.Lineage)
	}
}
