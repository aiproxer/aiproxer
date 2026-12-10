package openairesponses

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
	{"valid", `{"model":"m","input":"hi"}`},
	{"valid full", `{"model":"m","instructions":"s","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"function_call","call_id":"c1","name":"f","arguments":"{\"a\":1}"},{"type":"function_call_output","call_id":"c1","output":"{}"}],"tools":[{"type":"function","name":"f","description":"d","parameters":{"type":"object"}}],"tool_choice":"auto","parallel_tool_calls":true,"temperature":0.5,"top_p":1,"max_output_tokens":16,"text":{"verbosity":"low"},"stream":true,"store":false,"metadata":{"a":"b"},"reasoning":{"effort":"low"}}`},
	{"truncated", `{"model":"m","input":"hi"`},
	{"trailing data", `{"model":"m","input":"hi"} x`},
	{"duplicate key", `{"model":"a","model":"m","input":"hi"}`},
	{"missing model", `{"input":"hi"}`},
	{"type mismatch", `{"model":"m","input":"hi","max_output_tokens":"5"}`},
	{"input type mismatch", `{"model":"m","input":1}`},
	{"background", `{"model":"m","input":"hi","background":true}`},
	{"invalid escape", `{"model":"m","input":"\q"}`},
	{"invalid utf8", "{\"model\":\"m\",\"input\":\"\xff\"}"},
	{"empty", `{}`},
}

// TestSyntaxValidatedDecodeMatchesGeneral keeps the ingress fast path equal to
// the general entry point: the pipeline may skip the second syntax scan only
// while both entries return the same call and the same error for every body.
func TestSyntaxValidatedDecodeMatchesGeneral(t *testing.T) {
	var decoded, failed int
	for _, tc := range decodeDifferentialBodies {
		t.Run(tc.name, func(t *testing.T) {
			general, _, generalErr := decodeCreateRequest([]byte(tc.body), DecodeOptions{
				RouteSelector: "stub:responses",
			}, nil, func() bool { return true })
			fast, _, fastErr := decodeCreateRequest([]byte(tc.body), DecodeOptions{
				RouteSelector:   "stub:responses",
				syntaxValidated: true,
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
		general, _, generalErr := decodeCreateRequest(data, DecodeOptions{
			RouteSelector: "stub:responses",
		}, nil, func() bool { return true })
		fast, _, fastErr := decodeCreateRequest(data, DecodeOptions{
			RouteSelector:   "stub:responses",
			syntaxValidated: true,
		}, nil, func() bool { return true })
		if !reflect.DeepEqual(fast, general) || !sameError(generalErr, fastErr) {
			t.Fatalf("body=%q\ngeneral=(%#v, %v)\nfast=(%#v, %v)", data, general, generalErr, fast, fastErr)
		}
	})
}
