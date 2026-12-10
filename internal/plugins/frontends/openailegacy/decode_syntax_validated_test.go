package openailegacy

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
	{"valid", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
	{"valid full", `{"model":"m","messages":[{"role":"assistant","content":"a","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"c1","content":"{}"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"stream":true,"stream_options":{"include_usage":true},"temperature":0.5,"max_tokens":10,"n":1,"stop":["a"],"logprobs":true,"top_logprobs":2,"metadata":{"a":"b"},"prompt_cache_key":"k"}`},
	{"truncated", `{"model":"m","messages":[{"role":"user","content":"hi"}`},
	{"trailing data", `{"model":"m","messages":[{"role":"user","content":"hi"}]} x`},
	{"multiple values", `{"model":"m","messages":[{"role":"user","content":"hi"}]}{}`},
	{"duplicate key", `{"model":"a","model":"m","messages":[{"role":"user","content":"hi"}]}`},
	{"case variant member", `{"Model":"m","messages":[{"role":"user","content":"hi"}]}`},
	{"top-level array", `[{"model":"m"}]`},
	{"empty body", ``},
	{"null body", `null`},
	{"type mismatch", `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":"5"}`},
	{"metadata type mismatch", `{"model":"m","messages":[{"role":"user","content":"hi"}],"metadata":{"a":1}}`},
	{"choices above one", `{"model":"m","messages":[{"role":"user","content":"hi"}],"n":2}`},
	{"invalid escape", `{"model":"m","messages":[{"role":"user","content":"\q"}]}`},
	{"invalid utf8", "{\"model\":\"m\",\"messages\":[{\"role\":\"user\",\"content\":\"\xff\"}]}"},
	{"null model", `{"model":null,"messages":[{"role":"user","content":"hi"}]}`},
	{"missing model", `{"messages":[{"role":"user","content":"hi"}]}`},
	{"refusal not string", `{"model":"m","messages":[{"role":"assistant","content":"x","refusal":1}]}`},
	{"empty", `{}`},
}

// TestSyntaxValidatedDecodeMatchesGeneral keeps the ingress fast path equal to
// the general entry point. The pipeline may skip the second syntax scan only
// while both entries return the same call and the same error for every body.
func TestSyntaxValidatedDecodeMatchesGeneral(t *testing.T) {
	var decoded, failed int
	for _, tc := range decodeDifferentialBodies {
		t.Run(tc.name, func(t *testing.T) {
			general, _, generalErr := decodeChatRequest([]byte(tc.body), DecodeOptions{
				RouteSelector:    "stub:gpt-4o-mini",
				singleChoiceOnly: true,
			}, nil, func() bool { return true })
			fast, _, fastErr := decodeChatRequest([]byte(tc.body), DecodeOptions{
				RouteSelector:    "stub:gpt-4o-mini",
				singleChoiceOnly: true,
				syntaxValidated:  true,
			}, nil, func() bool { return true })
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
		general, _, generalErr := decodeChatRequest(data, DecodeOptions{
			RouteSelector:    "stub:gpt-4o-mini",
			singleChoiceOnly: true,
		}, nil, func() bool { return true })
		fast, _, fastErr := decodeChatRequest(data, DecodeOptions{
			RouteSelector:    "stub:gpt-4o-mini",
			singleChoiceOnly: true,
			syntaxValidated:  true,
		}, nil, func() bool { return true })
		if !reflect.DeepEqual(fast, general) || !sameError(generalErr, fastErr) {
			t.Fatalf("body=%q\ngeneral=(%#v, %v)\nfast=(%#v, %v)", data, general, generalErr, fast, fastErr)
		}
	})
}
