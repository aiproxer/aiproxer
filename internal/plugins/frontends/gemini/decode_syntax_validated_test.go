package gemini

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
	{"valid", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{"valid full", `{"systemInstruction":{"parts":[{"text":"s"}]},"contents":[{"role":"user","parts":[{"text":"hi"},{"functionCall":{"id":"c1","name":"f","args":{"a":1}}},{"functionResponse":{"id":"c2","name":"f","response":{"b":2}}},{"inlineData":{"mimeType":"text/plain","data":"aGk="}}]}],"generationConfig":{"temperature":0.5,"topP":1,"maxOutputTokens":16,"stopSequences":["x"]},"tools":[{"functionDeclarations":[{"name":"f","description":"d","parameters":{"type":"object"}}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`},
	{"truncated", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}`},
	{"trailing data", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]} x`},
	{"duplicate key", `{"contents":[{"role":"user","parts":[{"text":"a"}]}],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	{"missing contents", `{}`},
	{"null contents", `{"contents":null}`},
	{"type mismatch", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"temperature":"0.5"}}`},
	{"invalid escape", `{"contents":[{"role":"user","parts":[{"text":"\q"}]}]}`},
	{"invalid utf8", "{\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"\xff\"}]}]}"},
	{"empty", `{}`},
}

// TestSyntaxValidatedDecodeMatchesGeneral keeps the ingress fast path equal to
// the general entry point: the pipeline may skip the second syntax scan only
// while both entries return the same call and the same error for every body.
func TestSyntaxValidatedDecodeMatchesGeneral(t *testing.T) {
	var decoded, failed int
	for _, tc := range decodeDifferentialBodies {
		t.Run(tc.name, func(t *testing.T) {
			opts := DecodeOptions{RouteSelector: "stub:gemini", Model: "gemini"}
			general, generalErr := DecodeGenerateContentRequest([]byte(tc.body), opts)
			opts.syntaxValidated = true
			fast, fastErr := DecodeGenerateContentRequest([]byte(tc.body), opts)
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
		opts := DecodeOptions{RouteSelector: "stub:gemini", Model: "gemini"}
		general, generalErr := DecodeGenerateContentRequest(data, opts)
		opts.syntaxValidated = true
		fast, fastErr := DecodeGenerateContentRequest(data, opts)
		if !reflect.DeepEqual(fast, general) || !sameError(generalErr, fastErr) {
			t.Fatalf("body=%q\ngeneral=(%#v, %v)\nfast=(%#v, %v)", data, general, generalErr, fast, fastErr)
		}
	})
}
