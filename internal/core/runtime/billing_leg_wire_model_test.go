package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// The wire-model carrier (Phase 9, #3219) seals Primary.WireModel() at
// finalization: the bound native id when a registry mapped the leaf,
// else the logical model. ModelID stays the logical Primary.Model.
func TestBillingLegRecord_SealsWireModel(t *testing.T) {
	t.Parallel()
	event := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 10, OutputTokens: 5,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
	}

	bound := disjointTestDraft(event, nil)
	bound.primary = routing.Primary{
		Backend: "bedrock", Model: "claude-sonnet-logical",
		NativeModel: "anthropic.claude-3-5-sonnet-20241022-v2:0",
	}
	record := billingLegRecord(bound)
	if record.ModelID != "claude-sonnet-logical" {
		t.Fatalf("ModelID = %q, want logical model", record.ModelID)
	}
	if record.WireModel == nil || *record.WireModel != "anthropic.claude-3-5-sonnet-20241022-v2:0" {
		t.Fatalf("WireModel = %v, want sealed native id", record.WireModel)
	}
	// The carrier participates in the fingerprint: clearing it changes the seal.
	cleared := record
	cleared.WireModel = nil
	clearedFP, err := cleared.SemanticFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	sealedFP, err := record.SemanticFingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if clearedFP == sealedFP {
		t.Fatal("wire-model carrier must change the fingerprint when present")
	}
	// Clone deep-copies the carrier.
	clone := record.Clone()
	if clone.WireModel == nil || clone.WireModel == record.WireModel {
		t.Fatal("Clone must deep-copy WireModel")
	}

	passThrough := disjointTestDraft(event, nil)
	passThrough.primary = routing.Primary{Backend: "openai", Model: "gpt-4o-mini"}
	record = billingLegRecord(passThrough)
	if record.WireModel == nil || *record.WireModel != "gpt-4o-mini" {
		t.Fatalf("WireModel = %v, want logical model pass-through", record.WireModel)
	}
}

// The independent-leg fallback path (post-open failure, never-started,
// attempt-session fallback) seals the same carrier: Primary.WireModel()
// when a registry mapped the leaf, else the logical model.
func TestAppendIndependentTerminalLeg_SealsWireModel(t *testing.T) {
	t.Parallel()
	capture := &abortJoinCapture{}
	ex := TestExecutor()
	wireAbortBilling(ex, capture)
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	state := &billingCallState{callID: callID}
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bleg := b2bua.BLegRecord{BLegID: "b-leg-wire", ALegID: "a-leg-wire", Seq: 1}

	ex.appendIndependentTerminalLegWithObservations(context.Background(), state, "a-leg-wire", bleg,
		routing.Primary{Backend: "bedrock", Model: "claude-sonnet-logical", NativeModel: "anthropic.claude-3-5-sonnet-20241022-v2:0"},
		started, started.Add(time.Second), usageevidence.LegOutcomeFailed, nil)
	ex.appendIndependentTerminalLegWithObservations(context.Background(), state, "a-leg-wire", bleg,
		routing.Primary{Backend: "openai", Model: "gpt-4o-mini"},
		started, started.Add(time.Second), usageevidence.LegOutcomeNeverStarted, nil)

	_, legs := capture.snapshot()
	if len(legs) != 2 {
		t.Fatalf("captured legs = %d, want 2", len(legs))
	}
	if legs[0].ModelID != "claude-sonnet-logical" {
		t.Fatalf("leg[0].ModelID = %q, want logical model", legs[0].ModelID)
	}
	if legs[0].WireModel == nil || *legs[0].WireModel != "anthropic.claude-3-5-sonnet-20241022-v2:0" {
		t.Fatalf("leg[0].WireModel = %v, want sealed native id", legs[0].WireModel)
	}
	if legs[1].WireModel == nil || *legs[1].WireModel != "gpt-4o-mini" {
		t.Fatalf("leg[1].WireModel = %v, want logical model pass-through", legs[1].WireModel)
	}
	if !strings.Contains(legs[0].BLegID, "b-leg-wire") {
		t.Fatalf("leg[0].BLegID = %q", legs[0].BLegID)
	}
}
