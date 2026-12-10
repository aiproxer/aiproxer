package anthropic_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

const cacheControlTestRoute = "stub:claude-3-5-haiku-20241022"

func cacheControlRequest(extra string) []byte {
	return fmt.Appendf(nil, `{"model":"claude-3-5-haiku-20241022","max_tokens":64,"messages":[{"role":"user","content":"ping"}]%s}`, extra)
}

func TestDecodeConfig_CacheControlPolicyIsBounded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw, want string
		wantErr         bool
	}{
		{name: "absent", raw: "", want: ""},
		{name: "serve", raw: "cache_control_policy: serve", want: "serve"},
		{name: "reject", raw: "cache_control_policy: reject", want: "reject"},
		{name: "whitespace", raw: "cache_control_policy: ' reject '", want: "reject"},
		{name: "unknown", raw: "cache_control_policy: strict", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var n yaml.Node
			if err := yaml.Unmarshal([]byte(tc.raw), &n); err != nil {
				t.Fatal(err)
			}
			cfg, err := anthropic.DecodeConfig(n)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("accepted policy %q", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CacheControlPolicy != tc.want {
				t.Fatalf("policy = %q, want %q", cfg.CacheControlPolicy, tc.want)
			}
		})
	}
}

func TestDecodeMessageRequest_AutomaticCacheControlKeepsExactClientState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, extra string
		want        aipapi.AutomaticCacheTTL
		wantPresent bool
	}{
		{name: "absent", extra: ``},
		{name: "null", extra: `,"cache_control":null`},
		{name: "default", extra: `,"cache_control":{"type":"ephemeral"}`, want: aipapi.AutomaticCacheTTLDefault, wantPresent: true},
		{name: "five_minutes", extra: `,"cache_control":{"type":"ephemeral","ttl":"5m"}`, want: aipapi.AutomaticCacheTTL5m, wantPresent: true},
		{name: "one_hour", extra: `,"cache_control":{"type":"ephemeral","ttl":"1h"}`, want: aipapi.AutomaticCacheTTL1h, wantPresent: true},
		{name: "escaped_key", extra: `,"cache\u005fcontrol":{"type":"ephemeral"}`, want: aipapi.AutomaticCacheTTLDefault, wantPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, err := anthropic.DecodeMessageRequest(cacheControlRequest(tc.extra), anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
			if err != nil {
				t.Fatal(err)
			}
			ttl, ok, err := d.Call.AutomaticCacheControl()
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.wantPresent || ttl != tc.want {
				t.Fatalf("automatic cache control = (%q,%v), want (%q,%v)", ttl, ok, tc.want, tc.wantPresent)
			}
			if err := d.Call.Validate(); err != nil {
				t.Fatalf("canonical validation: %v", err)
			}
		})
	}
}

func TestDecodeMessageRequest_RejectsMalformedAutomaticCacheControlWithoutEchoingValues(t *testing.T) {
	t.Parallel()
	const canary = "CANARY-DIRECTIVE-VALUE"
	for _, tc := range []struct {
		name, body string
	}{
		{name: "duplicate_null", body: `,"cache_control":null,"cache_control":null`},
		{name: "null_then_object", body: `,"cache_control":null,"cache_control":{"type":"ephemeral"}`},
		{name: "object_then_null", body: `,"cache_control":{"type":"ephemeral"},"cache_control":null`},
		{name: "not_object", body: `,"cache_control":"ephemeral"`},
		{name: "missing_type", body: `,"cache_control":{}`},
		{name: "wrong_type", body: `,"cache_control":{"type":"persistent"}`},
		{name: "unknown_field", body: `,"cache_control":{"type":"ephemeral","scope":"global"}`},
		{name: "invalid_ttl", body: `,"cache_control":{"type":"ephemeral","ttl":"` + canary + `"}`},
		{name: "null_ttl", body: `,"cache_control":{"type":"ephemeral","ttl":null}`},
		{name: "duplicate_ttl", body: `,"cache_control":{"type":"ephemeral","ttl":"5m","ttl":"1h"}`},
		{name: "duplicate_directive", body: `,"cache_control":{"type":"ephemeral"},"cache_control":{"type":"ephemeral"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := anthropic.DecodeMessageRequest(cacheControlRequest(tc.body), anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute})
			if err == nil {
				t.Fatal("malformed directive was accepted")
			}
			if !strings.Contains(err.Error(), "cache_control") {
				t.Fatalf("error does not name the field: %v", err)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error echoed a directive value: %v", err)
			}
		})
	}
}

func cacheControlBlockBody(location, nested string) []byte {
	var system, tools string
	messages := `,"messages":[{"role":"user","content":"ping"}]`
	switch location {
	case "tool":
		tools = `,"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}]`
	case "system":
		system = `,"system":[{"type":"text","text":"instruction","cache_control":{"type":"ephemeral"}}]`
	case "message_content":
		messages = `,"messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":"second","cache_control":{"type":"ephemeral"}}]}]`
	case "nested_tool_result":
		messages = `,"messages":[{"role":"user","content":[{"type":"` + nested + `","tool_use_id":"call-1","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}}]}]}]`
	}
	return fmt.Appendf(nil, `{"model":"claude-3-5-haiku-20241022","max_tokens":64%s%s%s}`, system, tools, messages)
}

func TestDecodeMessageRequest_ClassifiesOnlyStructuralCacheControlBreakpoints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		location, class, nested string
	}{
		{location: "tool"},
		{location: "system"},
		{location: "message_content"},
		{location: "nested_tool_result", class: "message_content", nested: "tool_result"},
	} {
		t.Run(tc.location, func(t *testing.T) {
			t.Parallel()
			d, err := anthropic.DecodeMessageRequest(cacheControlBlockBody(tc.location, tc.nested), anthropic.DecodeOptions{
				RouteSelector:      cacheControlTestRoute,
				CacheControlPolicy: "serve",
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.class == "" {
				if d.CacheControlBlocks.Applied() {
					t.Fatalf("supported breakpoint was reported as a loss: %+v", d.CacheControlBlocks.ClassCounts())
				}
				if _, present, err := d.Call.OrderedCacheBreakpoints(); err != nil || !present {
					t.Fatalf("supported breakpoint was not carried: %v, %v", present, err)
				}
			} else {
				counts := d.CacheControlBlocks.ClassCounts()
				if len(counts) != 1 || counts[0].Class != tc.class || counts[0].Count != 1 {
					t.Fatalf("block classes = %+v, want one %s", counts, tc.class)
				}
			}
			if _, ok, err := d.Call.AutomaticCacheControl(); err != nil || ok {
				t.Fatalf("block marker was promoted to an automatic directive: (%v,%v)", ok, err)
			}
		})
	}
}

func TestDecodeMessageRequest_IgnoresSameNamedKeysOutsideRecognizedStructures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, extra string
	}{
		{name: "tool_schema", extra: `,"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"cache_control":{"type":"object"}}}}]`},
		{name: "tool_arguments", extra: `,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"lookup","input":{"cache_control":{"type":"ephemeral"}}}]}]`},
		{name: "document_source", extra: `,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"BBB","cache_control":{"type":"ephemeral"}}}]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, policy := range []string{"serve", "reject"} {
				d, err := anthropic.DecodeMessageRequest(cacheControlRequest(tc.extra), anthropic.DecodeOptions{
					RouteSelector:      cacheControlTestRoute,
					CacheControlPolicy: policy,
				})
				if err != nil {
					t.Fatalf("policy=%s: %v", policy, err)
				}
				if d.CacheControlBlocks.Applied() {
					t.Fatalf("policy=%s: counted an unrecognized cache_control key: %+v", policy, d.CacheControlBlocks.ClassCounts())
				}
			}
		})
	}
}

func TestDecodeMessageRequest_NullControlsAreNotBreakpoints(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"tool", "system", "message_content", "nested_tool_result"} {
		t.Run(location, func(t *testing.T) {
			t.Parallel()
			body := []byte(strings.Replace(string(cacheControlBlockBody(location, "tool_result")), `"cache_control":{"type":"ephemeral"}`, `"cache_control":null`, 1))
			for _, policy := range []string{"serve", "reject"} {
				d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{
					RouteSelector: cacheControlTestRoute, CacheControlPolicy: policy,
				})
				if err != nil {
					t.Errorf("policy=%s: %v", policy, err)
				} else if d.CacheControlBlocks.Applied() {
					t.Errorf("policy=%s: null control reported as a breakpoint", policy)
				}
			}
		})
	}
}

func TestDecodeMessageRequest_RejectsUnsupportedBreakpointsInStrictPolicy(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"tool", "system", "message_content", "nested_tool_result"} {
		t.Run(location, func(t *testing.T) {
			t.Parallel()
			d, err := anthropic.DecodeMessageRequest(cacheControlBlockBody(location, "tool_result"), anthropic.DecodeOptions{
				RouteSelector:      cacheControlTestRoute,
				CacheControlPolicy: "reject",
			})
			if location != "nested_tool_result" {
				if err != nil {
					t.Fatalf("strict policy refused a supported breakpoint: %v", err)
				}
				if _, present, err := d.Call.OrderedCacheBreakpoints(); err != nil || !present {
					t.Fatalf("supported breakpoint was not carried: %v, %v", present, err)
				}
				return
			}
			if err == nil {
				t.Fatal("strict policy accepted an unsupported breakpoint")
			}
			if !strings.Contains(err.Error(), "cache_control") {
				t.Fatalf("error does not name the field: %v", err)
			}
		})
	}
}

func TestDecodeMessageRequest_ServeKeepsTopLevelDirectiveAndBlockBreakpoints(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model":"claude-3-5-haiku-20241022",
  "max_tokens":64,
  "cache_control":{"type":"ephemeral","ttl":"5m"},
  "system":[{"type":"text","text":"instruction","cache_control":{"type":"ephemeral"}}],
  "messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"text","text":"second","cache_control":{"type":"ephemeral"}}]}]
}`)
	d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: cacheControlTestRoute, CacheControlPolicy: "serve"})
	if err != nil {
		t.Fatal(err)
	}
	ttl, ok, err := d.Call.AutomaticCacheControl()
	if err != nil || !ok || ttl != aipapi.AutomaticCacheTTL5m {
		t.Fatalf("automatic directive = (%q,%v,%v), want five minutes", ttl, ok, err)
	}
	if len(projectAnthropicHistory(t, d.Call)) != 1 || len(projectAnthropicHistory(t, d.Call)[0].Parts) != 2 {
		t.Fatalf("message content changed: %+v", projectAnthropicHistory(t, d.Call))
	}
	if projectAnthropicHistory(t, d.Call)[0].Parts[0].Text != "first" || projectAnthropicHistory(t, d.Call)[0].Parts[1].Text != "second" {
		t.Fatalf("content order changed: %+v", projectAnthropicHistory(t, d.Call)[0].Parts)
	}
	anchors, present, err := d.Call.OrderedCacheBreakpoints()
	if err != nil || !present || len(anchors) != 2 {
		t.Fatalf("block breakpoints = (%#v,%v,%v)", anchors, present, err)
	}
	if d.CacheControlBlocks.Applied() {
		t.Fatalf("supported breakpoints were reported as losses: %+v", d.CacheControlBlocks.ClassCounts())
	}
}
