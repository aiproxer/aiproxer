package anthropicmessages

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// orderedParamsCall is the item-authority fixture for the ordered
// cache-breakpoint wire tests.
func orderedParamsCall(t *testing.T) aipapi.Call {
	t.Helper()
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{
			aipapi.TextPart("instruction one"), aipapi.TextPart("instruction two"),
		}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first"}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "second"}}},
		},
		Tools: []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	aipapi.SetMessageEnvelopes(call.Items[0:1], aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("first")}}, aipapi.MessageOriginMessages)
	aipapi.SetMessageEnvelopes(call.Items[1:2], aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("second")}}, aipapi.MessageOriginMessages)
	anchors := []aipapi.OrderedCacheAnchor{
		orderedAnchorFor(t, "tool", 0, 0, aipapi.AutomaticCacheTTLDefault, "lookup"),
		orderedAnchorFor(t, "system", 0, 0, aipapi.AutomaticCacheTTL5m, "instruction one"),
		orderedAnchorFor(t, "message", 0, 0, aipapi.AutomaticCacheTTLDefault, "first"),
		orderedAnchorFor(t, "message", 1, 0, aipapi.AutomaticCacheTTL5m, "second"),
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints(anchors)
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	return call
}

func orderedAnchorFor(t *testing.T, scope string, index, part int, ttl aipapi.AutomaticCacheTTL, content string) aipapi.OrderedCacheAnchor {
	t.Helper()
	anchor, err := aipapi.NewOrderedCacheAnchor(scope, index, part, ttl, content)
	if err != nil {
		t.Fatal(err)
	}
	return anchor
}

func orderedParamsCandidate() routing.AttemptCandidate {
	return routing.AttemptCandidate{Primary: routing.Primary{Model: cacheTestModel}}
}

func marshalParams(t *testing.T, call aipapi.Call, support bool) []byte {
	t.Helper()
	params, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, support)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestParamsForCall_PreservesOrderedBreakpointPositionsAndTTLs(t *testing.T) {
	t.Parallel()
	body := marshalParams(t, orderedParamsCall(t), true)
	want := `{
  "max_tokens":4096,
  "messages":[{"role":"user","content":[
    {"type":"text","text":"first","cache_control":{"type":"ephemeral"}},
    {"type":"text","text":"second","cache_control":{"type":"ephemeral","ttl":"5m"}}
  ]}],
  "tool_choice":{"type":"auto"},
  "model":"claude-3-5-haiku-20241022",
  "system":[
    {"type":"text","text":"instruction one","cache_control":{"type":"ephemeral","ttl":"5m"}},
    {"type":"text","text":"instruction two"}
  ],
  "tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"},"strict":true}]
}`
	assertJSONEqual(t, body, []byte(want))
}

func TestParamsForCall_RefusesUnresolvedAnchorInsteadOfMovingMarker(t *testing.T) {
	t.Parallel()
	call := orderedParamsCall(t)
	for i := range call.Items {
		if call.Items[i].Kind == aipapi.ItemKindMessage && call.Items[i].Role == aipapi.RoleUser {
			call.Items[i].Content[0].Text = "changed by hook"
			break
		}
	}
	if _, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, true); err == nil {
		t.Fatal("unresolved admitted anchor was silently dropped")
	}
}

func TestParamsForCall_RefusesCarrierOnUnsupportedAdapter(t *testing.T) {
	t.Parallel()
	call := orderedParamsCall(t)
	if _, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, false); err == nil {
		t.Fatal("unsupported adapter silently dropped the ordered carrier")
	}
}

func TestParamsForCall_RefusesInvalidFinalLayout(t *testing.T) {
	t.Parallel()
	call := orderedParamsCall(t)
	auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL1h)
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = append(call.SemanticExtensions, auto)
	if _, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, true); err == nil {
		t.Fatal("final-block TTL conflict reached the wire")
	}
}

func TestNewBackend_OrderedSupportIsIndependentAndNativeOnly(t *testing.T) {
	t.Parallel()
	autoOnly := NewBackend(Config{
		BackendID: "anthropic", BaseURL: "https://api.anthropic.com", APIKey: "secret",
		SupportsClientAutomaticCacheControl: true,
	})
	if _, ok := autoOnly.Caps[aipapi.CapabilityOrderedCacheBreakpoints]; ok {
		t.Fatal("automatic-only adapter claimed ordered support")
	}
	if aipapi.SupportsOrderedCacheBreakpoints(autoOnly.Caps, autoOnly.DialectSupport) {
		t.Fatal("automatic-only dialect support claimed ordered support")
	}
	ordered := NewBackend(Config{
		BackendID: "anthropic", BaseURL: "https://api.anthropic.com", APIKey: "secret",
		SupportsClientAutomaticCacheControl: true, SupportsClientOrderedCacheBreakpoints: true,
	})
	if !aipapi.SupportsOrderedCacheBreakpoints(ordered.Caps, ordered.DialectSupport) {
		t.Fatal("native ordered adapter did not declare both support facts")
	}
	resolved := ordered.ResolveCaps(t.Context(), aipapi.Call{}, orderedParamsCandidate())
	if _, ok := resolved[aipapi.CapabilityOrderedCacheBreakpoints]; !ok {
		t.Fatal("model-resolved caps lost ordered support")
	}
}

func TestPrepareCacheControl_AdmittedBreakpointsSuppressOperatorEnrollment(t *testing.T) {
	t.Parallel()
	cfg := Config{CacheEnrollment: "automatic", CacheTTL: "1h", SupportsClientOrderedCacheBreakpoints: true}
	call := orderedParamsCall(t)
	params, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareCacheControl(&params, cfg, call); err != nil {
		t.Fatal(err)
	}
	if params.CacheControl.Type != "" {
		t.Fatalf("operator enrollment added a slot: %+v", params.CacheControl)
	}
	stripped := orderedParamsCall(t)
	aipapi.StripOrderedCacheBreakpoints(&stripped)
	strippedParams, err := paramsForCallWithOrdered(&stripped, orderedParamsCandidate(), false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareCacheControl(&strippedParams, cfg, stripped); err != nil {
		t.Fatal(err)
	}
	if strippedParams.CacheControl.TTL != "1h" {
		t.Fatalf("operator fallback lost after strip: %+v", strippedParams.CacheControl)
	}
}

func assertJSONEqual(t *testing.T, got, want []byte) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("invalid got JSON %s: %v", got, err)
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatal(err)
	}
	ga, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	gb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(ga) != string(gb) {
		t.Fatalf("provider params =\n%s\nwant\n%s", ga, gb)
	}
}

func TestRenewalSnapshot_ReproducesForegroundOrderedBreakpoints(t *testing.T) {
	t.Parallel()
	call := orderedParamsCall(t)
	anchors, _, err := call.OrderedCacheBreakpoints()
	if err != nil {
		t.Fatal(err)
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints(anchors[:3])
	if err != nil {
		t.Fatal(err)
	}
	aipapi.StripOrderedCacheBreakpoints(&call)
	call.SemanticExtensions = append(call.SemanticExtensions, ext)
	auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	if err != nil {
		t.Fatal(err)
	}
	call.SemanticExtensions = append(call.SemanticExtensions, auto)
	cfg := Config{SupportsClientOrderedCacheBreakpoints: true, SupportsClientAutomaticCacheControl: true}
	params, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareCacheControl(&params, cfg, call); err != nil {
		t.Fatal(err)
	}
	foreground, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := renewalSnapshotFromParams(params)
	if !bytes.Equal(snapshot.RawRequest, foreground) {
		t.Fatalf("renewal snapshot =\n%s\nforeground =\n%s", snapshot.RawRequest, foreground)
	}
	var wire orderedWireShape
	if err := json.Unmarshal(snapshot.RawRequest, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Tools) != 1 || wire.Tools[0].CacheControl == nil ||
		len(wire.System) != 2 || wire.System[0].CacheControl == nil ||
		len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 2 ||
		wire.Messages[0].Content[0].CacheControl == nil || wire.Messages[0].Content[1].CacheControl != nil {
		t.Fatalf("snapshot dropped an admitted marker: %s", snapshot.RawRequest)
	}
}

type orderedWireShape struct {
	CacheControl json.RawMessage `json:"cache_control"`
	Tools        []struct {
		CacheControl json.RawMessage `json:"cache_control"`
	} `json:"tools"`
	System []struct {
		CacheControl json.RawMessage `json:"cache_control"`
	} `json:"system"`
	Messages []struct {
		Content []struct {
			CacheControl json.RawMessage `json:"cache_control"`
		} `json:"content"`
	} `json:"messages"`
}

func TestCacheRuntime_BlockOnlyRequestDoesNotCreateRenewal(t *testing.T) {
	t.Parallel()
	runtime := &cacheRuntime{hook: func(context.Context, CacheObservation) (promptcache.Observation, error) {
		t.Fatal("renewal hook fired for a block-only request")
		return promptcache.Observation{}, nil
	}}
	call := orderedParamsCall(t)
	params, err := paramsForCallWithOrdered(&call, orderedParamsCandidate(), false, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareCacheControl(&params, Config{SupportsClientOrderedCacheBreakpoints: true}, call); err != nil {
		t.Fatal(err)
	}
	if state := runtime.state(t.Context(), call, params, orderedParamsCandidate(), "anthropic"); state != nil {
		t.Fatalf("block-only request created a renewal target: %+v", state)
	}
}
