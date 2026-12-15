package app

import (
	"bytes"
	stdjson "encoding/json"
	"fmt"
	"testing"
)

func TestJSONEnvelopeFieldRawMatchesStdlibRawMessage(t *testing.T) {
	t.Parallel()
	cases := [][]byte{
		nil,
		{},
		[]byte(`{"delta":"hi"}`),
		[]byte(`{ "spaced" : [ 1, 2 ] }`),
		[]byte(`"just a string"`),
		[]byte(`123`),
		[]byte(` {"a":1} `),
		[]byte(`{invalid`),
		[]byte(`{"a":}`),
		[]byte(`   `),
		[]byte(`{"delta":"<b>&x"}`),
		[]byte(`"<>&"`),
		[]byte("\"x\u2028y\u2029z\""),
		[]byte(`"already \u003c\u003e\u0026\u2028\u2029"`),
		[]byte(`{"nested":{"arr":[true,null,{"x":"<tag>&"}]}}`),
		[]byte(`{ "spaced" : "<b>&" }`),
		[]byte(`"a\"<b>"`),
		[]byte(`"\\<"`),
		[]byte(`{"<k>":"v"}`),
		[]byte("\"\xffbad\xe2\x80\xa8\""),
		[]byte(`{} {}`),
		[]byte(`{"a":1} garbage`),
		[]byte(`123abc`),
		[]byte(`{"a":{"b":}}`),
		[]byte(`"unterminated`),
		[]byte(`[1,2`),
	}
	for _, raw := range cases {
		want, wantErr := stdjson.Marshal(stdjson.RawMessage(raw))
		env := &jsonEnvelope{buf: []byte{'{'}}
		before := string(env.buf)
		err := env.fieldRaw("event", raw)
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("fieldRaw(%q) err=%v, stdlib err=%v", raw, err, wantErr)
		}
		if err != nil {
			if fmt.Sprintf("%T", err) != fmt.Sprintf("%T", wantErr) || err.Error() != wantErr.Error() {
				t.Fatalf("fieldRaw(%q) err=%T %q, want %T %q", raw, err, err, wantErr, wantErr)
			}
			if string(env.buf) != before {
				t.Fatalf("fieldRaw(%q) mutated buffer on error: got %q, want %q", raw, env.buf, before)
			}
			continue
		}
		got := string(env.buf) + "}"
		wantFull := `{"event":` + string(want) + `}`
		if got != wantFull {
			t.Fatalf("fieldRaw(%q) = %s, want %s", raw, got, wantFull)
		}
	}
}

func TestJSONEnvelopeFieldRawEscapesExactBytes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  []byte
		want string
	}{
		{[]byte(`{"delta":"<b>&x"}`), `{"event":{"delta":"\u003cb\u003e\u0026x"}}`},
		{[]byte(`"<>&"`), `{"event":"\u003c\u003e\u0026"}`},
		{[]byte("\"x\u2028y\u2029z\""), `{"event":"x\u2028y\u2029z"}`},
		{[]byte(`"already \u003c\u003e\u0026\u2028"`), `{"event":"already \u003c\u003e\u0026\u2028"}`},
		{nil, `{"event":null}`},
	}
	for _, tc := range cases {
		env := &jsonEnvelope{buf: []byte{'{'}}
		if err := env.fieldRaw("event", tc.raw); err != nil {
			t.Fatalf("fieldRaw(%q) err=%v", tc.raw, err)
		}
		if got := string(env.buf) + "}"; got != tc.want {
			t.Fatalf("fieldRaw(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

func TestJSONEnvelopeFieldRawInvalidLeavesBufferUntouched(t *testing.T) {
	t.Parallel()
	cases := [][]byte{
		{},
		[]byte(`   `),
		[]byte(`{} {}`),
		[]byte(`{"a":1} garbage`),
		[]byte(`{"good":1, "bad": }`),
		[]byte(`{"a":{"b":}}`),
		[]byte(`{"a":`),
		[]byte(`"unterminated`),
	}
	for _, raw := range cases {
		_, wantErr := stdjson.Marshal(stdjson.RawMessage(raw))
		if wantErr == nil {
			t.Fatalf("oracle Marshal(%q) unexpectedly succeeded", raw)
		}
		full := make([]byte, 64)
		full[0] = '{'
		for i := 1; i < len(full); i++ {
			full[i] = '?'
		}
		beforeCap := append([]byte(nil), full...)
		env := &jsonEnvelope{buf: full[:1]}
		err := env.fieldRaw("event", raw)
		if err == nil {
			t.Fatalf("fieldRaw(%q) err=nil, want %v", raw, wantErr)
		}
		if fmt.Sprintf("%T", err) != fmt.Sprintf("%T", wantErr) || err.Error() != wantErr.Error() {
			t.Fatalf("fieldRaw(%q) err=%T %q, want %T %q", raw, err, err, wantErr, wantErr)
		}
		if string(env.buf) != "{" {
			t.Fatalf("fieldRaw(%q) mutated buffer on error: got %q", raw, env.buf)
		}
		if !bytes.Equal(env.buf[:cap(env.buf)], beforeCap) {
			t.Fatalf("fieldRaw(%q) mutated spare capacity on error", raw)
		}
	}
}
