package canonicaljson

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestJSONStringMatchesMarshal(t *testing.T) {
	var all []byte
	for i := range 256 {
		all = append(all, byte(i))
	}
	cases := [][]byte{all, []byte("ascii\x7f <>&\"\\\t\r\n\u2028\u2029日本語😀\ufffd"), bytes.Repeat(all, 40)}
	for i := range 256 {
		cases = append(cases, []byte{byte(i)})
	}
	for _, input := range cases {
		want, err := json.Marshal(string(input))
		if err != nil {
			t.Fatal(err)
		}
		for _, asString := range []bool{false, true} {
			var out bytes.Buffer
			w := identityJSON{out: &out}
			w.byte('"')
			if asString {
				writeJSONString(&w, string(input))
			} else {
				writeJSONString(&w, input)
			}
			w.byte('"')
			w.flush()
			if w.err != nil || !bytes.Equal(out.Bytes(), want) {
				t.Fatalf("string=%t input=%q: got %q, want %q, err=%v", asString, input, out.Bytes(), want, w.err)
			}
		}
	}
}
