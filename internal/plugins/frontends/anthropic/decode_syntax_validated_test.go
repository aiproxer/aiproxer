package anthropic

import (
	"reflect"
	"testing"
)

// decodeDifferentialBodies feeds both the tables and the fuzz target below so
// the seed corpus stays identical across test styles.
var decodeDifferentialBodies = []struct {
	name string
	body string
}{
	{"valid", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	{"valid full", `{"model":"m","max_tokens":16,"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"tool_result","tool_use_id":"c1","content":"{}"},{"type":"tool_use","id":"c2","name":"f","input":{"a":1}}]}],"tools":[{"name":"f","description":"d","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto"},"stream":true,"temperature":0.5,"top_p":1,"top_k":5,"stop_sequences":["x"],"thinking":{"type":"enabled","budget_tokens":1024},"metadata":{"user_id":"u"},"output_config":{"effort":"low"}}`},
	{"truncated", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}`},
	{"trailing data", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]} x`},
	{"duplicate key", `{"model":"a","model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	{"missing max_tokens", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
	{"negative max_tokens", `{"model":"m","max_tokens":-1,"messages":[{"role":"user","content":"hi"}]}`},
	{"type mismatch", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"temperature":"0.5"}`},
	{"metadata type mismatch", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"metadata":"x"}`},
	{"invalid escape", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"\q"}]}`},
	{"invalid utf8", "{\"model\":\"m\",\"max_tokens\":16,\"messages\":[{\"role\":\"user\",\"content\":\"\xff\"}]}"},
	{"empty", `{}`},
}

// TestSyntaxValidatedDecodeMatchesGeneral keeps the ingress fast path equal to
// the general entry point: the pipeline may skip the second syntax scan only
// while both entries return the same call and the same error for every body.
func TestSyntaxValidatedDecodeMatchesGeneral(t *testing.T) {
	var decoded, failed int
	for _, tc := range decodeDifferentialBodies {
		t.Run(tc.name, func(t *testing.T) {
			general, generalErr := decodeMessageRequest([]byte(tc.body), DecodeOptions{
				RouteSelector: "stub:claude",
			}, func() bool { return true })
			fast, fastErr := decodeMessageRequest([]byte(tc.body), DecodeOptions{
				RouteSelector:   "stub:claude",
				syntaxValidated: true,
			}, func() bool { return true })
			if !reflect.DeepEqual(fast, general) {
				t.Fatalf("decoded call differs\n general=%#v\n fast   =%#v", general, fast)
			}
			if !sameError(generalErr, fastErr) {
				t.Fatalf("error differs: general=%v fast=%v", generalErr, fastErr)
			}
			if generalErr != nil {
				failed++
			} else {
				decoded++
			}
		})
	}
	if decoded == 0 || failed == 0 {
		t.Fatalf("corpus must cover both outcomes: decoded=%d failed=%d", decoded, failed)
	}
}

func sameError(a, b error) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return a.Error() == b.Error() && reflect.TypeOf(a) == reflect.TypeOf(b)
}

// FuzzSyntaxValidatedDecodeMatchesGeneral keeps the ingress fast path's
// fallback contract falsifiable without waiting for external protocol review.
// Any accepted-value or error divergence is a contract failure.
func FuzzSyntaxValidatedDecodeMatchesGeneral(f *testing.F) {
	for _, tc := range decodeDifferentialBodies {
		f.Add([]byte(tc.body))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		general, generalErr := decodeMessageRequest(data, DecodeOptions{
			RouteSelector: "stub:claude",
		}, func() bool { return true })
		fast, fastErr := decodeMessageRequest(data, DecodeOptions{
			RouteSelector:   "stub:claude",
			syntaxValidated: true,
		}, func() bool { return true })
		if !reflect.DeepEqual(fast, general) || !sameError(generalErr, fastErr) {
			t.Fatalf("body=%q\ngeneral=(%#v, %v)\nfast=(%#v, %v)", data, general, generalErr, fast, fastErr)
		}
	})
}
