package aipapi_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOutputCommitted_reasoningSignatureDelta(t *testing.T) {
	t.Parallel()
	if aipapi.OutputCommitted(aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"}) {
		t.Fatal("reasoning_signature_delta must not commit for failover")
	}
}

func TestValidateEventSequence_acceptsReasoningSignatureDeltaAfterMessageStarted(t *testing.T) {
	t.Parallel()
	err := aipapi.ValidateEventSequence([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
		{Kind: aipapi.EventResponseFinished},
	})
	if err != nil {
		t.Fatalf("expected accept, got %v", err)
	}
}

func TestValidateEventSequence_rejectsReasoningSignatureDeltaBeforeMessageStarted(t *testing.T) {
	t.Parallel()
	err := aipapi.ValidateEventSequence([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
		{Kind: aipapi.EventResponseFinished},
	})
	if err == nil {
		t.Fatal("expected reject before message_started")
	}
}

func TestValidateEventEnvelope_reasoningSignatureDeltaOversized(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: strings.Repeat("s", aipapi.MaxReasoningSignatureBytes+1)}
	if err := aipapi.ValidateEventEnvelope(ev); err == nil {
		t.Fatal("expected oversized signature to be rejected")
	}
}

func TestValidateEventEnvelope_reasoningSignatureDeltaWithinBound(t *testing.T) {
	// Sizes above MaxRefStringBytes pin the raised bound's value: shrinking
	// MaxReasoningSignatureBytes back to MaxRefStringBytes, or reverting
	// this validator's cap to it, must fail here. The literal 8<<20 size
	// pins the exact aligned bound (MaxPartJSONBytes), not just >8 KiB.
	for _, size := range []int{aipapi.MaxRefStringBytes + 1, 8 << 20} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			ev := &aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: strings.Repeat("s", size)}
			if err := aipapi.ValidateEventEnvelope(ev); err != nil {
				t.Fatalf("signature size %d: expected accept, got %v", size, err)
			}
		})
	}
}

func TestCallValidate_reasoningSignatureWithinBound(t *testing.T) {
	// Call.Validate (content-part carrier) and the instructions
	// message-parts carrier must accept a reasoning signature above the old
	// MaxRefStringBytes bound, up to the literal aligned bound. Reverting either
	// production cap (limits.go validatePartSizes, parts.go
	// validateReasoningPart) or shrinking the constant fails here; the
	// oversized counterparts live in reasoning_contract_test.go.
	for _, size := range []int{aipapi.MaxRefStringBytes + 1, 8 << 20} {
		sig := strings.Repeat("s", size)
		t.Run("content_part", func(t *testing.T) {
			t.Parallel()
			call := assistantReasoningCall(reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "", sig, nil))
			if err := call.Validate(); err != nil {
				t.Fatalf("signature size %d: expected accept, got %v", size, err)
			}
		})
		t.Run("instructions_parts", func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{
				Items: []aipapi.Item{{
					Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}},
				}},
				Instructions: []aipapi.Message{{
					Role:  aipapi.RoleAssistant,
					Parts: []aipapi.Part{reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "", sig, nil)},
				}},
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("signature size %d: expected accept, got %v", size, err)
			}
		})
	}
}

func TestCollect_ignoresReasoningSignatureDelta(t *testing.T) {
	t.Parallel()
	stream := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
		{Kind: aipapi.EventResponseFinished},
	})
	col, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if col.Reasoning.String() != "think" {
		t.Fatalf("reasoning = %q, want %q", col.Reasoning.String(), "think")
	}
}

func TestOutputCommitted_reasoningOpaqueDelta(t *testing.T) {
	t.Parallel()
	if !aipapi.OutputCommitted(aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"redacted_thinking","data":"x"}`)}) {
		t.Fatal("reasoning_opaque_delta must commit for failover")
	}
}

func TestValidateEventSequence_acceptsReasoningOpaqueDeltaAfterMessageStarted(t *testing.T) {
	t.Parallel()
	err := aipapi.ValidateEventSequence([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"redacted_thinking","data":"opaque"}`)},
		{Kind: aipapi.EventResponseFinished},
	})
	if err != nil {
		t.Fatalf("expected accept, got %v", err)
	}
}

func TestValidateEventEnvelope_reasoningOpaqueDeltaOversized(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(strings.Repeat("o", aipapi.MaxReasoningOpaqueBytes+1))}
	if err := aipapi.ValidateEventEnvelope(ev); err == nil {
		t.Fatal("expected oversized opaque to be rejected")
	}
}

func TestCollect_ignoresReasoningOpaqueDelta(t *testing.T) {
	t.Parallel()
	stream := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think"},
		{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"redacted_thinking","data":"opaque"}`)},
		{Kind: aipapi.EventResponseFinished},
	})
	col, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if col.Reasoning.String() != "think" {
		t.Fatalf("reasoning = %q, want %q", col.Reasoning.String(), "think")
	}
}
