package aipapi_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func automaticCacheTestCall(t *testing.T, ext aipapi.SemanticExtension) aipapi.Call {
	t.Helper()
	call := aipapi.Call{
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
	}
	if ext.Namespace != "" {
		call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	}
	return call
}

func TestNewAutomaticCacheControl_RoundTripsClosedTTLs(t *testing.T) {
	t.Parallel()
	for _, ttl := range []aipapi.AutomaticCacheTTL{
		aipapi.AutomaticCacheTTLDefault,
		aipapi.AutomaticCacheTTL5m,
		aipapi.AutomaticCacheTTL1h,
	} {
		t.Run(string(ttl), func(t *testing.T) {
			ext, err := aipapi.NewAutomaticCacheControl(ttl)
			if err != nil {
				t.Fatalf("new: %v", err)
			}
			if ext.Namespace != "aip" || ext.Type != "automatic_cache_control" ||
				ext.Implementor != "anthropic" || ext.Direction != aipapi.SemanticExtensionDirectionRequest ||
				ext.Presence != aipapi.SemanticExtensionValue {
				t.Fatalf("identity=%+v", ext)
			}
			got, ok, err := automaticCacheTestCall(t, ext).AutomaticCacheControl()
			if err != nil || !ok || got != ttl {
				t.Fatalf("got=%q ok=%v err=%v want=%q", got, ok, err, ttl)
			}
		})
	}
	if _, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL("2m")); err == nil {
		t.Fatal("unknown TTL was accepted")
	}
}

func TestCallValidate_RejectsMalformedAutomaticCacheControl(t *testing.T) {
	t.Parallel()
	good, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	null := good
	null.Presence = aipapi.SemanticExtensionNull
	null.Data = nil
	unknown := good
	unknown.Data = json.RawMessage(`"2m"`)
	object := good
	object.Data = json.RawMessage(`{"ttl":"5m"}`)
	duplicate := good
	response := good
	response.Direction = aipapi.SemanticExtensionDirectionResponse

	tests := []struct {
		name string
		exts []aipapi.SemanticExtension
	}{
		{"null", []aipapi.SemanticExtension{null}},
		{"unknown_ttl", []aipapi.SemanticExtension{unknown}},
		{"object_payload", []aipapi.SemanticExtension{object}},
		{"duplicate", []aipapi.SemanticExtension{good, duplicate}},
		{"response_direction", []aipapi.SemanticExtension{response}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			call := aipapi.Call{
				Messages:           []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
				SemanticExtensions: tc.exts,
			}
			err := call.Validate()
			var validation *aipapi.ValidationError
			if !errors.As(err, &validation) || !strings.Contains(validation.Field, "SemanticExtensions") {
				t.Fatalf("err=%v want SemanticExtensions validation error", err)
			}
			if _, _, accessErr := call.AutomaticCacheControl(); accessErr == nil {
				t.Fatal("accessor accepted a carrier rejected by validation")
			}
		})
	}
}

func TestAutomaticCacheControl_AbsentIsDistinctFromDefault(t *testing.T) {
	t.Parallel()
	absent := automaticCacheTestCall(t, aipapi.SemanticExtension{})
	if _, ok, err := absent.AutomaticCacheControl(); err != nil || ok {
		t.Fatalf("absent: ok=%v err=%v", ok, err)
	}
	def, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
	if err != nil {
		t.Fatal(err)
	}
	present := automaticCacheTestCall(t, def)
	ttl, ok, err := present.AutomaticCacheControl()
	if err != nil || !ok || ttl != aipapi.AutomaticCacheTTLDefault {
		t.Fatalf("default: ttl=%q ok=%v err=%v", ttl, ok, err)
	}
}

func TestDeriveProtocolRequirements_AutomaticCacheUsesDedicatedSupport(t *testing.T) {
	t.Parallel()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	req := aipapi.DeriveProtocolRequirements(automaticCacheTestCall(t, ext))
	if !slices.Contains(req.Capabilities, aipapi.CapabilityAutomaticCacheControl) {
		t.Fatalf("caps=%v", req.Capabilities)
	}
	if slices.Contains(req.Capabilities, aipapi.CapabilityOpaqueExtensions) {
		t.Fatalf("opaque capability leaked: %v", req.Capabilities)
	}
	if !slices.Contains(req.ExtensionTypes, aipapi.AutomaticCacheControlRequirement()) {
		t.Fatalf("extensions=%+v", req.ExtensionTypes)
	}
}

func TestAutomaticCacheControl_SupportRequiresCapabilityAndExactExtension(t *testing.T) {
	t.Parallel()
	caps := aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl)
	support := aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}}
	if !aipapi.SupportsAutomaticCacheControl(caps, support) {
		t.Fatal("exact support rejected")
	}
	if aipapi.SupportsAutomaticCacheControl(nil, support) {
		t.Fatal("extension alone accepted")
	}
	if aipapi.SupportsAutomaticCacheControl(caps, aipapi.DialectSupport{}) {
		t.Fatal("capability alone accepted")
	}
	opaque := aipapi.NewBackendCaps(aipapi.CapabilityOpaqueExtensions)
	if aipapi.SupportsAutomaticCacheControl(opaque, support) {
		t.Fatal("opaque wildcard accepted as dedicated capability")
	}
	wrong := support
	wrong.ExtensionTypes = []aipapi.ExtensionRequirement{{Namespace: "aip", Type: "automatic_cache_control", Implementor: "other"}}
	if aipapi.SupportsAutomaticCacheControl(caps, wrong) {
		t.Fatal("wrong implementor accepted")
	}
}

func TestWithoutAutomaticCacheControl_RemovesOnlyOwnFrozenObligation(t *testing.T) {
	t.Parallel()
	otherCap := aipapi.Capability("unrelated_capability")
	otherExt := aipapi.ExtensionRequirement{Namespace: "call", Type: "unrelated"}
	in := aipapi.ProtocolRequirements{
		Capabilities:   []aipapi.Capability{aipapi.CapabilityAutomaticCacheControl, otherCap},
		ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), otherExt},
	}
	out := aipapi.WithoutAutomaticCacheControl(in)
	if slices.Contains(out.Capabilities, aipapi.CapabilityAutomaticCacheControl) ||
		slices.Contains(out.ExtensionTypes, aipapi.AutomaticCacheControlRequirement()) {
		t.Fatalf("waiver left own obligation: %+v", out)
	}
	if !slices.Contains(out.Capabilities, otherCap) || !slices.Contains(out.ExtensionTypes, otherExt) {
		t.Fatalf("waiver removed unrelated obligation: %+v", out)
	}
	if len(in.Capabilities) != 2 || len(in.ExtensionTypes) != 2 {
		t.Fatalf("waiver mutated input: %+v", in)
	}
	out.Capabilities[0] = aipapi.Capability("changed")
	if in.Capabilities[0] == aipapi.Capability("changed") {
		t.Fatal("waiver aliases frozen capability slice")
	}
}

func TestStripAutomaticCacheControl_PreservesOtherExtensions(t *testing.T) {
	t.Parallel()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	other := aipapi.SemanticExtension{
		Namespace: "aip", Type: "prompt_cache_key", Implementor: "proxy",
		Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
		Data: json.RawMessage(`"key"`),
	}
	call := automaticCacheTestCall(t, ext)
	call.SemanticExtensions = append(call.SemanticExtensions, other)
	if !aipapi.StripAutomaticCacheControl(&call) {
		t.Fatal("existing carrier was not stripped")
	}
	if aipapi.StripAutomaticCacheControl(&call) {
		t.Fatal("second strip reported a change")
	}
	if len(call.SemanticExtensions) != 1 || call.SemanticExtensions[0].Type != "prompt_cache_key" {
		t.Fatalf("extensions=%+v", call.SemanticExtensions)
	}
}

func TestAdmitCandidate_AutomaticCacheControlSurvivesAuthorityProjection(t *testing.T) {
	t.Parallel()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	legacy := automaticCacheTestCall(t, ext)
	items := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
	for _, tc := range []struct {
		name    string
		call    aipapi.Call
		ordered bool
	}{
		{"items to messages", items, false},
		{"messages to items", legacy, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl)
			if tc.ordered {
				caps = aipapi.NewBackendCaps(aipapi.CapabilityAutomaticCacheControl, aipapi.CapabilityOrderedItems)
			}
			target := aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{})
			target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}
			res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
				Call: tc.call, BackendCaps: caps, ProjectionTarget: target,
				DialectSupport: aipapi.DialectSupport{ExtensionTypes: target.SupportedExtensions},
			})
			if res.Kind != aipapi.NegotiationLossless {
				t.Fatalf("admission = %s, want lossless: %v", res.Kind, res.Err())
			}
			adapted, err := aipapi.AdaptCallForCandidate(tc.call, target)
			if err != nil || adapted.HasItemAuthority() != tc.ordered {
				t.Fatalf("authority projection failed: %v", err)
			}
			ttl, present, err := adapted.AutomaticCacheControl()
			if err != nil || !present || ttl != aipapi.AutomaticCacheTTL1h {
				t.Fatalf("admitted cache control = (%q, %t, %v), want 1h", ttl, present, err)
			}
		})
	}
}

func TestAutomaticCacheControl_ProjectionRequiresExactTargetSupport(t *testing.T) {
	t.Parallel()
	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
	target := aipapi.LegacyProjectionTarget{Caps: aipapi.NewBackendCaps()}
	if _, err := aipapi.ProjectItemsToLegacyView(call, target); err == nil {
		t.Fatal("projection accepted carrier without declared support")
	}
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}
	if _, err := aipapi.ProjectItemsToLegacyView(call, target); err == nil {
		t.Error("standalone legacy projection cannot retain the TTL")
	}
	legacy, err := aipapi.AdaptCallForCandidate(call, target)
	if err != nil || legacy.HasItemAuthority() {
		t.Fatalf("adapt to legacy authority: %v", err)
	}
	ordered := aipapi.OrderedItemProjectionTarget{SupportedExtensions: target.SupportedExtensions}
	if _, _, err := aipapi.ProjectLegacyToOrderedItems(legacy, ordered); err == nil {
		t.Error("standalone ordered projection cannot retain the TTL")
	}
	target.Caps = aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
	restored, err := aipapi.AdaptCallForCandidate(legacy, target)
	if err != nil || !restored.HasItemAuthority() {
		t.Fatalf("adapt to ordered authority: %v", err)
	}
	for _, adapted := range []aipapi.Call{legacy, restored} {
		ttl, present, err := adapted.AutomaticCacheControl()
		if err != nil || !present || ttl != aipapi.AutomaticCacheTTL5m {
			t.Fatalf("adapted cache control=(%q, %t, %v)", ttl, present, err)
		}
	}
}
