package anthropic_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestDecodeMessageRequest_OrderedBreakpointsKeepPositionsAndTTLs(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model":"claude-3-5-haiku-20241022",
  "max_tokens":64,
  "tools":[
    {"name":"first","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}},
    {"name":"second","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}
  ],
  "system":[
    {"type":"text","text":"instruction one"},
    {"type":"text","text":"instruction two","cache_control":{"type":"ephemeral","ttl":"5m"}}
  ],
  "messages":[{"role":"user","content":[
    {"type":"text","text":"first"},
    {"type":"text","text":"second","cache_control":{"type":"ephemeral","ttl":"5m"}}
  ]}]
}`)
	d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
	if err != nil {
		t.Fatal(err)
	}
	anchors, present, err := d.Call.OrderedCacheBreakpoints()
	if err != nil || !present {
		t.Fatalf("breakpoints=(%#v,%t,%v)", anchors, present, err)
	}
	want := []aipapi.OrderedCacheAnchor{
		{Scope: "tool", Index: 0, PartIndex: 0, TTL: aipapi.AutomaticCacheTTL1h},
		{Scope: "tool", Index: 1, PartIndex: 0, TTL: aipapi.AutomaticCacheTTLDefault},
		{Scope: "system", Index: 0, PartIndex: 1, TTL: aipapi.AutomaticCacheTTL5m},
		{Scope: "message", Index: 0, PartIndex: 1, TTL: aipapi.AutomaticCacheTTL5m},
	}
	if len(anchors) != len(want) {
		t.Fatalf("anchors = %#v, want %#v", anchors, want)
	}
	for i := range want {
		if anchors[i].Scope != want[i].Scope || anchors[i].Index != want[i].Index ||
			anchors[i].PartIndex != want[i].PartIndex || anchors[i].TTL != want[i].TTL {
			t.Fatalf("anchor[%d] = %#v, want %#v", i, anchors[i], want[i])
		}
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(*d.Call); err != nil {
		t.Fatalf("decoded anchors do not resolve: %v", err)
	}
	if d.CacheControlBlocks.Applied() {
		t.Fatalf("supported breakpoints were reported as losses: %+v", d.CacheControlBlocks.ClassCounts())
	}
}

func TestDecodeMessageRequest_UnsupportedBreakpointPositionsRemainExplicit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, block, class string
	}{
		{name: "non text message block", block: `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QQ=="},"cache_control":{"type":"ephemeral"}}`, class: "message_content"},
		{name: "nested tool result", block: `{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}}]}`, class: "message_content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":[` + tc.block + `]}]}`)
			d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
			if err != nil {
				t.Fatal(err)
			}
			counts := d.CacheControlBlocks.ClassCounts()
			if len(counts) != 1 || counts[0].Class != tc.class || counts[0].Count != 1 {
				t.Fatalf("counts = %+v, want one %s", counts, tc.class)
			}
			if _, present, _ := d.Call.OrderedCacheBreakpoints(); present {
				t.Fatal("unsupported position was admitted as an ordered breakpoint")
			}
		})
	}
}

func TestDecodeMessageRequest_RejectsMalformedSupportedBreakpoints(t *testing.T) {
	t.Parallel()
	const canary = "CANARY-BREAKPOINT-VALUE"
	for _, tc := range []struct {
		name, marker string
	}{
		{name: "wrong type", marker: `{"type":"persistent"}`},
		{name: "unknown field", marker: `{"type":"ephemeral","scope":"global"}`},
		{name: "invalid ttl", marker: `{"type":"ephemeral","ttl":"` + canary + `"}`},
		{name: "duplicate field", marker: `{"type":"ephemeral","ttl":"5m","ttl":"1h"}`},
		{name: "not object", marker: `"ephemeral"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":` + tc.marker + `}]}]}`)
			_, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
			if err == nil {
				t.Fatal("malformed supported breakpoint was accepted")
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error echoed the offending value: %v", err)
			}
		})
	}
}

func TestDecodeMessageRequest_RejectsInvalidOrderedLayoutBeforeRouting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
	}{
		{
			name: "ttl order",
			body: `{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":[
				{"type":"text","text":"first","cache_control":{"type":"ephemeral","ttl":"5m"}},
				{"type":"text","text":"second","cache_control":{"type":"ephemeral","ttl":"1h"}}
			]}]}`,
		},
		{
			name: "final conflict",
			body: `{"model":"claude-3-5-haiku-20241022","max_tokens":64,"cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":[
				{"type":"text","text":"first","cache_control":{"type":"ephemeral","ttl":"5m"}}
			]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := anthropic.DecodeMessageRequest([]byte(tc.body), anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute}); err == nil {
				t.Fatal("invalid cache layout was accepted")
			}
		})
	}
}

func TestDecodeMessageRequest_OrderedBreakpointAfterDroppedEmptySystem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tail string
	}{
		{name: "two canonical messages"},
		{name: "tail message", tail: `,{"role":"user","content":[{"type":"text","text":"tail"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(fmt.Sprintf(`{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[
				{"role":"system","content":[]},
				{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]}%s
			]}`, tc.tail))
			d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
			if err != nil {
				t.Fatalf("dropped empty-system carrier made the request invalid: %v", err)
			}
			anchors, present, err := d.Call.OrderedCacheBreakpoints()
			if err != nil || !present || len(anchors) != 1 {
				t.Fatalf("anchors=(%#v,%t,%v)", anchors, present, err)
			}
			if anchors[0].Scope != aipapi.OrderedCacheScopeMessage || anchors[0].Index != 0 || anchors[0].PartIndex != 0 ||
				anchors[0].TTL != aipapi.AutomaticCacheTTLDefault || !anchors[0].MatchesContent("marked") {
				t.Fatalf("anchor = %#v, want canonical message 0 bound to marked text", anchors[0])
			}
			if err := aipapi.ResolveOrderedCacheBreakpoints(*d.Call); err != nil {
				t.Fatalf("raw index was used after canonical reduction: %v", err)
			}
		})
	}
}

func TestDecodeMessageRequest_RejectsDuplicateBlockCacheControlKey(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"},"cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
	if _, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute}); err == nil {
		t.Fatal("duplicated block cache_control key was accepted")
	}
}
