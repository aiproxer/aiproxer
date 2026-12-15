package capabilities_test

import (
	"context"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func orderedCacheCall(t *testing.T) aipapi.Call {
	t.Helper()
	anchor, err := aipapi.NewOrderedCacheAnchor("message", 0, 0, aipapi.AutomaticCacheTTL5m, "hello")
	if err != nil {
		t.Fatal(err)
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	msg := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}
	items := []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}
	aipapi.SetMessageEnvelopes(items, msg, aipapi.MessageOriginMessages)
	return aipapi.Call{
		Items:              items,
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
}

func orderedCacheFacts(caps aipapi.BackendCaps, support aipapi.DialectSupport) capabilities.CandidateFacts {
	facts := automaticCacheFacts(caps, support)
	facts.ProjectionTarget.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), support.ExtensionTypes...)
	return facts
}

func TestAdmitCandidate_OrderedCacheExactSupportIsLossless(t *testing.T) {
	t.Parallel()
	call := orderedCacheCall(t)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityOrderedCacheBreakpoints)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement()}}
	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, orderedCacheFacts(caps, support))
	if res.Kind != aipapi.NegotiationLossless {
		t.Fatalf("kind=%s err=%v", res.Kind, res.Err())
	}
}

func TestAdmitCandidate_AutomaticOnlyCandidateIsExplicitlyDowngraded(t *testing.T) {
	t.Parallel()
	autoExt, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	auto := orderedCacheCall(t)
	auto.SemanticExtensions = append(auto.SemanticExtensions, autoExt)
	frozen := aipapi.DeriveProtocolRequirements(auto)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}}
	facts := orderedCacheFacts(caps, support)
	facts.FrozenRequirements = &frozen
	res := capabilities.AdmitCandidate(context.Background(), auto, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationDowngrade || !slices.Contains(res.Capability.Downgraded, aipapi.CapabilityOrderedCacheBreakpoints) {
		t.Fatalf("kind=%s downgraded=%v err=%v", res.Kind, res.Capability.Downgraded, res.Err())
	}
	if _, present, _ := auto.AutomaticCacheControl(); !present {
		t.Fatal("automatic carrier was stripped with the ordered carrier")
	}
	if !slices.Contains(frozen.ExtensionTypes, aipapi.AutomaticCacheControlRequirement()) {
		t.Fatal("automatic frozen obligation was waived")
	}
	if len(auto.SemanticExtensions) != 2 {
		t.Fatalf("caller call was mutated: %#v", auto.SemanticExtensions)
	}
}

func TestAdmitCandidate_StrictOrderedExclusionBeforeUpstream(t *testing.T) {
	t.Parallel()
	call := orderedCacheCall(t)
	frozen := aipapi.DeriveProtocolRequirements(call)
	facts := orderedCacheFacts(aipapi.NewBackendCaps(), aipapi.DialectSupport{})
	facts.FrozenRequirements = &frozen
	facts.StrictCacheControl = true
	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if res.Kind != aipapi.NegotiationReject || !slices.Contains(res.Capability.Missing, aipapi.CapabilityOrderedCacheBreakpoints) {
		t.Fatalf("kind=%s missing=%v err=%v", res.Kind, res.Capability.Missing, res.Err())
	}
}

func TestAdmitCandidate_AnchorMismatchUsesExplicitPolicy(t *testing.T) {
	t.Parallel()
	call := orderedCacheCall(t)
	call.Items[0].Content[0].Text = "changed by hook"
	capable := aipapi.NewBackendCaps(aipapi.CapabilityOrderedCacheBreakpoints)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement()}}
	serve := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, orderedCacheFacts(capable, support))
	if serve.Kind != aipapi.NegotiationDowngrade || !slices.Contains(serve.Capability.Downgraded, aipapi.CapabilityOrderedCacheBreakpoints) {
		t.Fatalf("serve kind=%s downgraded=%v", serve.Kind, serve.Capability.Downgraded)
	}
	facts := orderedCacheFacts(capable, support)
	facts.StrictCacheControl = true
	strict := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
	if strict.Kind != aipapi.NegotiationReject {
		t.Fatalf("strict kind=%s", strict.Kind)
	}
}
