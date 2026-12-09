package jsoncodec_test

import (
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// globalCallback records invocations outside the destination value, so a call
// made against the facade's isolated candidate is observable too.
type globalCallback struct{}

var globalCallbackInvocations atomic.Int64

func (g *globalCallback) UnmarshalJSON([]byte) error {
	globalCallbackInvocations.Add(1)
	return nil
}

func TestMalformedInputDoesNotInvokeCallbacks(t *testing.T) {
	entries := []struct {
		name string
		call func([]byte, any) error
	}{
		{"unmarshal", jsoncodec.Unmarshal},
		{"validated", jsoncodec.UnmarshalValidated},
	}
	for _, input := range []string{`{"V":{}} false`, `{"V":{},"broken":[}`, `{"V":{}`} {
		for _, entry := range entries {
			globalCallbackInvocations.Store(0)
			var value struct {
				V observedDecode
				G globalCallback
			}
			err := entry.call([]byte(input), &value)
			if err == nil || value.V.calls != 0 || globalCallbackInvocations.Load() != 0 {
				t.Fatalf(
					"%s input=%q error=%v destination calls=%d global calls=%d",
					entry.name, input, err, value.V.calls, globalCallbackInvocations.Load(),
				)
			}
			var syntax *json.SyntaxError
			if reflect.TypeOf(err) != reflect.TypeOf(syntax) {
				t.Fatalf("%s input=%q error type=%T", entry.name, input, err)
			}
		}
	}
}

func FuzzUnmarshalAnyCompatibility(f *testing.F) {
	for _, seed := range []string{`{"a":1,"a":2}`, `[true,null,"\uD800"]`, `1e309`, `{"a":1} false`, `{"a":[1,]}`, `"x\u0000"`, `null`, `{"a":1e309}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 65536 {
			t.Skip()
		}
		var got, want any
		actual := jsoncodec.UnmarshalValidated(data, &got)
		expected := json.Unmarshal(data, &want)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(actual, expected) {
			t.Fatalf("got %#v (%T %v); want %#v (%T %v)", got, actual, actual, want, expected, expected)
		}
	})
}
