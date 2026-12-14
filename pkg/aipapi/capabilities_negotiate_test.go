package aipapi_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestNegotiate_lossless(t *testing.T) {
	t.Parallel()

	res := aipapi.Negotiate(
		[]aipapi.Capability{aipapi.CapabilityTools, aipapi.CapabilityStreaming},
		aipapi.NewBackendCaps(aipapi.CapabilityTools, aipapi.CapabilityStreaming, aipapi.CapabilityVision),
	)
	if res.Kind != aipapi.NegotiationLossless {
		t.Fatalf("got %s", res.Kind)
	}
	if res.Err() != nil {
		t.Fatalf("unexpected err: %v", res.Err())
	}
}

func TestNegotiate_downgradeReasoningAndParallelTools(t *testing.T) {
	t.Parallel()

	par := true
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Tools: []aipapi.ToolDef{{Name: "t"}},
		Options: aipapi.GenerationOptions{
			ReasoningEffort:   "high",
			ParallelToolCalls: &par,
		},
	}
	required := aipapi.RequiredCapabilities(call)

	backend := aipapi.NewBackendCaps(aipapi.CapabilityTools, aipapi.CapabilityOrderedItems)
	res := aipapi.Negotiate(required, backend)
	if res.Kind != aipapi.NegotiationDowngrade {
		t.Fatalf("got %s missing=%v down=%v", res.Kind, res.Missing, res.Downgraded)
	}
	if len(res.Missing) != 0 {
		t.Fatalf("downgrade must report no hard missing capabilities, got %v", res.Missing)
	}
	wantDowngraded := []aipapi.Capability{aipapi.CapabilityReasoning, aipapi.CapabilityParallelToolCalls}
	if got := negLatticeSorted(res.Downgraded); !slices.Equal(got, negLatticeSorted(wantDowngraded)) {
		t.Fatalf("Downgraded = %v, want exactly %v (no silent degradation, no extras)", res.Downgraded, wantDowngraded)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("downgrade must not carry a reject error: %v", err)
	}
}

func TestNegotiate_rejectMissingVision(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{
				Kind:     aipapi.ContentPartImageRef,
				ImageRef: "https://example.com/x.png",
			}},
		}},
	}
	required := aipapi.RequiredCapabilities(call)

	res := aipapi.Negotiate(required, aipapi.NewBackendCaps(aipapi.CapabilityTools, aipapi.CapabilityOrderedItems))
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("got %s", res.Kind)
	}
	if len(res.Missing) == 0 {
		t.Fatal("expected missing capabilities")
	}

	err := res.Err()
	if err == nil {
		t.Fatal("expected reject error")
	}
	if !errors.Is(err, aipapi.ErrCapabilityReject) {
		t.Fatalf("expected ErrCapabilityReject wrap: %v", err)
	}
	if !aipapi.IsReject(err) {
		t.Fatal("expected IsReject")
	}
}

func TestRequiredCapabilities_mapsCallShape(t *testing.T) {
	t.Parallel()

	par := true
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{
				Kind:     aipapi.ContentPartImageRef,
				ImageRef: "x",
			}},
		}},
		Tools: []aipapi.ToolDef{{Name: "t"}},
		Options: aipapi.GenerationOptions{
			ResponseMIMEType:  "application/json",
			ReasoningEffort:   "low",
			ParallelToolCalls: &par,
		},
	}

	got := aipapi.RequiredCapabilities(call)
	want := map[aipapi.Capability]struct{}{
		aipapi.CapabilityVision:            {},
		aipapi.CapabilityTools:             {},
		aipapi.CapabilityStructuredOutputs: {},
		aipapi.CapabilityReasoning:         {},
		aipapi.CapabilityParallelToolCalls: {},
		aipapi.CapabilityOrderedItems:      {},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, c := range got {
		if _, ok := want[c]; !ok {
			t.Fatalf("unexpected capability %q", c)
		}
	}
}

func TestNegotiate_nilBackendTreatsAsEmpty(t *testing.T) {
	t.Parallel()

	res := aipapi.Negotiate([]aipapi.Capability{aipapi.CapabilityTools}, nil)
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("got %s", res.Kind)
	}
}

func TestApplyNegotiatedDowngrades_stripsSoftCapabilities(t *testing.T) {
	t.Parallel()
	par := true
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
		Options: aipapi.GenerationOptions{
			ReasoningEffort:   "high",
			ParallelToolCalls: &par,
		},
	}
	res := aipapi.Negotiate(aipapi.RequiredCapabilities(call), aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems))
	if res.Kind != aipapi.NegotiationDowngrade {
		t.Fatalf("got %s", res.Kind)
	}
	aipapi.ApplyNegotiatedDowngrades(&call, res)
	if call.Options.ReasoningEffort != "" {
		t.Fatalf("reasoning: %q", call.Options.ReasoningEffort)
	}
	if call.Options.ParallelToolCalls != nil {
		t.Fatal("expected parallel tool calls cleared")
	}
}

func TestRequiredCapabilities_scansInstructionsAndItems(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{
			Role: aipapi.RoleUser,
			Parts: []aipapi.Part{{
				Kind:     aipapi.PartImageRef,
				ImageRef: "https://example.com/x.png",
			}},
		}},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{
				Kind: aipapi.ContentPartFileRef, FileRef: "file-123", FileMIME: "application/pdf", FileName: "doc.pdf",
			}},
		}},
	}
	got := aipapi.RequiredCapabilities(call)
	if !slices.Contains(got, aipapi.CapabilityVision) {
		t.Fatalf("expected vision from instructions: %v", got)
	}
	if !slices.Contains(got, aipapi.CapabilityDocuments) {
		t.Fatalf("expected documents from items: %v", got)
	}
}

func TestRequiredCapabilities_fileRefRequiresDocuments(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "file-123", FileMIME: "application/pdf", FileName: "doc.pdf"}},
		}},
	}
	got := aipapi.RequiredCapabilities(call)
	if !slices.Contains(got, aipapi.CapabilityDocuments) {
		t.Fatalf("expected CapabilityDocuments in %v", got)
	}
}

func TestNegotiate_rejectMissingDocuments(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "file-123", FileMIME: "application/pdf", FileName: "doc.pdf"}},
		}},
	}
	res := aipapi.Negotiate(aipapi.RequiredCapabilities(call), aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems))
	if res.Kind != aipapi.NegotiationReject {
		t.Fatalf("got %s", res.Kind)
	}
}

// negLatticeIsSoft reports the soft classification Negotiate documents:
// reasoning effort and parallel tool calls may be stripped by
// ApplyNegotiatedDowngrades. Every other capability, including
// reasoning_replay, is a hard reject.
func negLatticeIsSoft(c aipapi.Capability) bool {
	return c == aipapi.CapabilityReasoning || c == aipapi.CapabilityParallelToolCalls
}

func negLatticeSorted(caps []aipapi.Capability) []aipapi.Capability {
	out := slices.Clone(caps)
	slices.Sort(out)
	return out
}

func negLatticeAssertExact(t *testing.T, required []aipapi.Capability, backend aipapi.BackendCaps, res aipapi.NegotiationResult) {
	t.Helper()
	var hardMissing, softMissing []aipapi.Capability
	for _, c := range required {
		if _, ok := backend[c]; ok {
			continue
		}
		if negLatticeIsSoft(c) {
			softMissing = append(softMissing, c)
		} else {
			hardMissing = append(hardMissing, c)
		}
	}
	seen := make(map[aipapi.Capability]struct{}, len(res.Missing)+len(res.Downgraded))
	for _, list := range [][]aipapi.Capability{res.Missing, res.Downgraded} {
		for _, c := range list {
			if _, dup := seen[c]; dup {
				t.Fatalf("capability %q listed twice or in both Missing and Downgraded: missing=%v downgraded=%v", c, res.Missing, res.Downgraded)
			}
			seen[c] = struct{}{}
		}
	}
	switch {
	case len(hardMissing) > 0:
		if res.Kind != aipapi.NegotiationReject {
			t.Fatalf("kind=%s missing=%v downgraded=%v, want reject for hard missing %v", res.Kind, res.Missing, res.Downgraded, hardMissing)
		}
		if got := negLatticeSorted(res.Missing); !slices.Equal(got, negLatticeSorted(hardMissing)) {
			t.Fatalf("Missing=%v, want exactly the hard missing %v", res.Missing, hardMissing)
		}
		if len(res.Downgraded) != 0 {
			t.Fatalf("reject must not list soft downgrades (they are masked), got %v", res.Downgraded)
		}
		if err := res.Err(); !errors.Is(err, aipapi.ErrCapabilityReject) {
			t.Fatalf("reject Err()=%v, want ErrCapabilityReject", err)
		}
	case len(softMissing) > 0:
		if res.Kind != aipapi.NegotiationDowngrade {
			t.Fatalf("kind=%s missing=%v downgraded=%v, want downgrade for soft missing %v", res.Kind, res.Missing, res.Downgraded, softMissing)
		}
		if got := negLatticeSorted(res.Downgraded); !slices.Equal(got, negLatticeSorted(softMissing)) {
			t.Fatalf("Downgraded=%v, want exactly the unsupported soft capabilities %v", res.Downgraded, softMissing)
		}
		if len(res.Missing) != 0 {
			t.Fatalf("downgrade must report no hard missing capabilities, got %v", res.Missing)
		}
		if err := res.Err(); err != nil {
			t.Fatalf("downgrade Err()=%v, want nil", err)
		}
	default:
		if res.Kind != aipapi.NegotiationLossless {
			t.Fatalf("kind=%s missing=%v downgraded=%v, want lossless", res.Kind, res.Missing, res.Downgraded)
		}
		if len(res.Missing) != 0 || len(res.Downgraded) != 0 {
			t.Fatalf("lossless must report neither missing nor downgraded, got missing=%v downgraded=%v", res.Missing, res.Downgraded)
		}
		if err := res.Err(); err != nil {
			t.Fatalf("lossless Err()=%v, want nil", err)
		}
	}
}

func TestNegotiate_classifiesEveryCapability(t *testing.T) {
	t.Parallel()

	all := []aipapi.Capability{
		aipapi.CapabilityDecisions,
		aipapi.CapabilityStreaming,
		aipapi.CapabilityTools,
		aipapi.CapabilityCustomTools,
		aipapi.CapabilityCustomToolProjection,
		aipapi.CapabilityAssistantRefusal,
		aipapi.CapabilityVision,
		aipapi.CapabilityDocuments,
		aipapi.CapabilityStructuredOutputs,
		aipapi.CapabilityReasoning,
		aipapi.CapabilityReasoningReplay,
		aipapi.CapabilityParallelToolCalls,
		aipapi.CapabilityOrderedItems,
		aipapi.CapabilityAssistantPhase,
		aipapi.CapabilityVideoInput,
		aipapi.CapabilityItemReferences,
		aipapi.CapabilityCompaction,
		aipapi.CapabilityOpaqueExtensions,
		aipapi.CapabilityAutomaticCacheControl,
		aipapi.CapabilityOrderedCacheBreakpoints,
		aipapi.CapabilityAnnotations,
		aipapi.CapabilityAssistantMediaRefs,
	}
	for _, capability := range all {
		t.Run(string(capability), func(t *testing.T) {
			t.Parallel()
			required := []aipapi.Capability{capability}
			empty := aipapi.NewBackendCaps()
			resEmpty := aipapi.Negotiate(required, empty)
			negLatticeAssertExact(t, required, empty, resEmpty)
			resNil := aipapi.Negotiate(required, nil)
			negLatticeAssertExact(t, required, nil, resNil)
			present := aipapi.NewBackendCaps(capability)
			negLatticeAssertExact(t, required, present, aipapi.Negotiate(required, present))
		})
	}
}

// TestNegotiateLattice_ExactnessAndDowngradeIdempotence enumerates
// representative call shapes against every backend subset of their
// capability universe and proves, deterministically and without
// randomness: exact hard/soft reporting (no silent degradation; exactness
// over every subset also implies the outcome never worsens as the backend
// gains a capability), and downgrade idempotence (the whole call after
// applying downgrades is exactly the stripped expectation, applying twice
// and re-negotiating is a fixed point, and a downgraded call
// re-negotiates lossless). Historical reasoning replay parts are part of
// that whole-call expectation and must survive every application.
func TestNegotiateLattice_ExactnessAndDowngradeIdempotence(t *testing.T) {
	t.Parallel()

	shapes := []struct {
		name     string
		makeCall func() aipapi.Call
	}{
		{
			name: "plainText",
			makeCall: func() aipapi.Call {
				return aipapi.Call{Items: []aipapi.Item{{
					Kind:    aipapi.ItemKindMessage,
					Role:    aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
				}}}
			},
		},
		{
			name: "reasoningAndParallelSoftOnly",
			makeCall: func() aipapi.Call {
				par := true
				return aipapi.Call{
					Items: []aipapi.Item{{
						Kind:    aipapi.ItemKindMessage,
						Role:    aipapi.RoleUser,
						Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
					}},
					Tools:   []aipapi.ToolDef{{Name: "t"}},
					Options: aipapi.GenerationOptions{ReasoningEffort: "high", ParallelToolCalls: &par},
				}
			},
		},
		{
			name: "visionAndStructuredHard",
			makeCall: func() aipapi.Call {
				return aipapi.Call{
					Items: []aipapi.Item{{
						Kind:    aipapi.ItemKindMessage,
						Role:    aipapi.RoleUser,
						Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.com/x.png"}},
					}},
					Options: aipapi.GenerationOptions{ResponseMIMEType: "application/json"},
				}
			},
		},
		{
			name: "documentsHard",
			makeCall: func() aipapi.Call {
				return aipapi.Call{Items: []aipapi.Item{{
					Kind:    aipapi.ItemKindMessage,
					Role:    aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "file-123", FileMIME: "application/pdf", FileName: "doc.pdf"}},
				}}}
			},
		},
		{
			name: "reasoningReplayHardPlusSoft",
			makeCall: func() aipapi.Call {
				par := true
				return aipapi.Call{
					Items: []aipapi.Item{
						{
							Kind:    aipapi.ItemKindMessage,
							Role:    aipapi.RoleUser,
							Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "q"}},
						},
						{
							Kind: aipapi.ItemKindMessage,
							Role: aipapi.RoleAssistant,
							Content: []aipapi.ContentPart{
								{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "keep-me"}},
								{Kind: aipapi.ContentPartText, Text: "a"},
							},
						},
					},
					Options: aipapi.GenerationOptions{ReasoningEffort: "high", ParallelToolCalls: &par},
				}
			},
		},
	}

	universe := []aipapi.Capability{
		aipapi.CapabilityTools,
		aipapi.CapabilityOrderedItems,
		aipapi.CapabilityVision,
		aipapi.CapabilityDocuments,
		aipapi.CapabilityStructuredOutputs,
		aipapi.CapabilityReasoning,
		aipapi.CapabilityParallelToolCalls,
		aipapi.CapabilityReasoningReplay,
	}
	covered := make(map[aipapi.Capability]struct{})
	for _, shape := range shapes {
		for _, c := range aipapi.RequiredCapabilities(shape.makeCall()) {
			if !slices.Contains(universe, c) {
				t.Fatalf("shape %q requires %q outside the lattice universe %v; enumeration would never vary it", shape.name, c, universe)
			}
			covered[c] = struct{}{}
		}
	}
	for _, c := range universe {
		if _, ok := covered[c]; !ok {
			t.Fatalf("lattice universe capability %q is required by no shape; enumeration would never vary it", c)
		}
	}

	capsOfMask := func(mask int) []aipapi.Capability {
		var caps []aipapi.Capability
		for i, c := range universe {
			if mask&(1<<i) != 0 {
				caps = append(caps, c)
			}
		}
		return caps
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()

			for mask := 0; mask < 1<<len(universe); mask++ {
				backend := aipapi.NewBackendCaps(capsOfMask(mask)...)
				call := shape.makeCall()
				required := aipapi.RequiredCapabilities(call)
				res := aipapi.Negotiate(required, backend)
				negLatticeAssertExact(t, required, backend, res)

				// want is the only call ApplyNegotiatedDowngrades may
				// produce: the original call with exactly the downgraded
				// soft capabilities stripped, and nothing else touched
				// (tools, items, historical reasoning, other options).
				want := shape.makeCall()
				if res.Kind == aipapi.NegotiationDowngrade {
					for _, dc := range res.Downgraded {
						switch dc {
						case aipapi.CapabilityReasoning:
							want.Options.ReasoningEffort = ""
						case aipapi.CapabilityParallelToolCalls:
							want.Options.ParallelToolCalls = nil
						default:
							t.Fatalf("backend=%v: downgraded %q is not a soft capability ApplyNegotiatedDowngrades strips here", capsOfMask(mask), dc)
						}
					}
				}

				aipapi.ApplyNegotiatedDowngrades(&call, res)
				if !reflect.DeepEqual(call, want) {
					t.Fatalf("backend=%v kind=%s: after ApplyNegotiatedDowngrades the call differs from the stripped expectation", capsOfMask(mask), res.Kind)
				}

				aipapi.ApplyNegotiatedDowngrades(&call, res)
				if !reflect.DeepEqual(call, want) {
					t.Fatalf("backend=%v kind=%s: second ApplyNegotiatedDowngrades changed the call (not idempotent)", capsOfMask(mask), res.Kind)
				}

				requiredAfter := aipapi.RequiredCapabilities(call)
				res2 := aipapi.Negotiate(requiredAfter, backend)
				negLatticeAssertExact(t, requiredAfter, backend, res2)
				if res.Kind == aipapi.NegotiationDowngrade && res2.Kind != aipapi.NegotiationLossless {
					t.Fatalf("backend=%v: re-negotiation after downgrade = %s missing=%v downgraded=%v, want lossless", capsOfMask(mask), res2.Kind, res2.Missing, res2.Downgraded)
				}
				if (res.Kind == aipapi.NegotiationLossless || res.Kind == aipapi.NegotiationReject) && res2.Kind != res.Kind {
					t.Fatalf("backend=%v: re-negotiation changed kind %s -> %s", capsOfMask(mask), res.Kind, res2.Kind)
				}

				aipapi.ApplyNegotiatedDowngrades(&call, res2)
				if !reflect.DeepEqual(call, want) {
					t.Fatalf("backend=%v: applying the re-negotiated result changed the call (not a fixed point)", capsOfMask(mask))
				}
			}
		})
	}
}
