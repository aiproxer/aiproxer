// Items-authoritative invocation gates and major-2-only validation (2601-10 wire break).

package backendplugin

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func wireStrPtr(s string) *string { return &s }

func wireItemsOnlyInvocation() Invocation {
	return Invocation{
		RequestID: "r10a", AttemptID: "a10a", ALegID: "aleg", BLegID: "bleg",
		CanonicalModelID: "model-1",
		Items: []InvocationItem{{
			Kind: "message", ID: "m1", Status: "completed", Role: RoleUser,
			Content: []InvocationContentPart{{Kind: PartKindText, Text: wireStrPtr("hello")}},
		}},
		Options: GenerationOptions{ResponseSchemaJSON: RawJSONAbsentValue()},
	}
}

func TestWireBreak_ItemsOnlyValidateGate(t *testing.T) {
	t.Parallel()
	inv := wireItemsOnlyInvocation()
	if len(inv.Items) == 0 {
		t.Fatalf("fixture must carry Items")
	}
	if err := inv.Validate(); err != nil {
		t.Fatalf("invocation.go: Items-only invocation rejected by Validate: %v", err)
	}
}

func TestWireBreak_ItemsValidationRunsWithoutFlag(t *testing.T) {
	t.Parallel()
	inv := wireItemsOnlyInvocation()
	inv.Items[0].Kind = "bogus_red10a"
	err := validateInvocationWire(inv, nil)
	if !errors.Is(err, ErrInvalidInvocation) {
		t.Fatalf("invocation_items_validate.go: invalid Items-only item not rejected, err=%v", err)
	}
}

func TestWireBreak_ApplyWireMapsItemsWithoutFlag(t *testing.T) {
	t.Parallel()
	var call aipapi.Call
	if err := applyInvocationWireToCall(&call, wireItemsOnlyInvocation()); err != nil {
		t.Fatalf("call_bridge_items.go: applyInvocationWireToCall: %v", err)
	}
	if len(call.Items) != 1 || call.Items[0].ID != "m1" || len(call.Items[0].Content) != 1 ||
		call.Items[0].Content[0].Text != "hello" {
		t.Fatalf("call_bridge_items.go: Items-only invocation not mapped to call items: %#v", call.Items)
	}
}

func TestWireBreak_LegacyOnlyRejected(t *testing.T) {
	t.Parallel()
	inv := wireItemsOnlyInvocation()
	inv.Items = nil
	if err := inv.Validate(); err == nil {
		t.Fatalf("legacy-only invocation (no Items) accepted by Validate at HEAD")
	}
	if _, err := CallFromInvocation(inv); err == nil {
		t.Fatalf("legacy-only invocation (no Items) accepted by CallFromInvocation at HEAD")
	}
}

func TestWireBreak_SupportedMajorIs2Only(t *testing.T) {
	t.Parallel()
	if SupportedProtocolMajor(1) {
		t.Fatalf("SupportedProtocolMajor(1) = true at HEAD, want false (major 2 only)")
	}
	if !SupportedProtocolMajor(ProtocolMajorV2) {
		t.Fatalf("SupportedProtocolMajor(2) = false, want true")
	}
	if SupportedProtocolMajor(0) || SupportedProtocolMajor(3) {
		t.Fatalf("SupportedProtocolMajor must reject 0 and >=3")
	}
}
