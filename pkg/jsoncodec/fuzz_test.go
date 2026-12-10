package jsoncodec_test

import (
	"bytes"
	stdjson "encoding/json"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func FuzzUnmarshalCompatibility(f *testing.F) {
	for _, seed := range []string{
		`{"a":1,"a":2}`, `{"a":[null,true,"x"]}`, `{"N":"bad","N":1}`,
		`{"N":1} false`, `{"N":`, `{"n":1,"N":null}`, `"\uD800"`,
		`{"raw": {"x":1}, "meta":{"a":"1"},"meta":{"b":"2"}}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 65536 {
			t.Skip()
		}
		type record struct {
			N    int
			Raw  stdjson.RawMessage
			Meta map[string]string
		}
		var got, want record
		actual := jsoncodec.UnmarshalValidated(data, &got)
		expected := stdjson.Unmarshal(data, &want)
		if (actual == nil) != (expected == nil) {
			t.Fatalf("acceptance differs: %v / %v", actual, expected)
		}
		if actual != nil && reflect.TypeOf(actual) != reflect.TypeOf(expected) {
			t.Fatalf("error type differs: %T / %T", actual, expected)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("partial decode differs: %#v / %#v", got, want)
		}
		if actual != nil {
			return
		}
		gb, ge := jsoncodec.Marshal(got)
		wb, we := stdjson.Marshal(want)
		if (ge == nil) != (we == nil) || !bytes.Equal(gb, wb) {
			t.Fatalf("marshal differs: %q / %q (%v / %v)", gb, wb, ge, we)
		}
		gib, gie := jsoncodec.MarshalIndent(got, "", "  ")
		wib, wie := stdjson.MarshalIndent(want, "", "  ")
		if (gie == nil) != (wie == nil) || !bytes.Equal(gib, wib) {
			t.Fatalf("marshal indent differs: %q / %q (%v / %v)", gib, wib, gie, wie)
		}
	})
}
