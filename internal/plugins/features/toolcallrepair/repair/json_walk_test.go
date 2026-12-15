package repair_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// The walker's preflight, ordered, and trusted-parse modes must agree: same
// success/failure, same mapped SchemaError, same tree, and the same tree an
// independent encoding/json decode produces. ReasonCodes feed downstream
// outcomes, so a walk that reclassifies any failure is a behavioural change.
func TestJSONWalk_PreflightAndOrderedModesAgree(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload []byte
		maxArgs int
	}{
		{name: "empty", payload: []byte(``)},
		{name: "whitespace_only", payload: []byte("  \n\t ")},
		{name: "null_root", payload: []byte(`null`)},
		{name: "true_root", payload: []byte(`true`)},
		{name: "false_root", payload: []byte(`false`)},
		{name: "number_root", payload: []byte(`-123.456e-7`)},
		{name: "zero_root", payload: []byte(`0`)},
		{name: "string_root", payload: []byte(`"hi"`)},
		{name: "empty_containers", payload: []byte(`{"a":{},"b":[],"c":[[]]}`)},
		{name: "basic_object", payload: []byte(`{"a":1,"b":"val","c":[1,2,3],"d":{"nested":true}}`)},
		{name: "escapes", payload: []byte(`{"s":"a\nb\t\"q\"\\\/\b\f\r"}`)},
		{name: "unicode_escape", payload: []byte(`{"s":"\u0048\u0065\u006c\u006c\u006f"}`)},
		{name: "surrogate_pair", payload: []byte(`{"s":"\ud83d\ude00"}`)},
		{name: "lone_high_surrogate", payload: []byte(`{"s":"\ud800"}`)},
		{name: "lone_low_surrogate", payload: []byte(`{"s":"\udc00"}`)},
		{name: "high_surrogate_then_ascii_escape", payload: []byte(`{"s":"\ud800x\t"}`)},
		{name: "high_surrogate_then_non_low_escape", payload: []byte(`{"s":"\ud800\u0041"}`)},
		{name: "high_surrogate_then_high_then_low", payload: []byte(`{"s":"\ud800\ud800\udc00"}`)},
		{name: "nul_escape", payload: []byte(`{"s":"a\u0000b"}`)},
		{name: "invalid_hex_escape", payload: []byte(`{"s":"\u00zz"}`)},
		{name: "invalid_escape", payload: []byte(`{"s":"\x"}`)},
		{name: "raw_control_in_string", payload: []byte("{\"s\":\"a\x01b\"}")},
		{name: "emoji", payload: []byte(`{"🍎":"🍏"}`)},
		{name: "duplicate_key", payload: []byte(`{"a":1,"a":2}`)},
		{name: "duplicate_key_escaped", payload: []byte(`{"a":1,"\u0061":2}`)},
		{name: "duplicate_key_nested", payload: []byte(`{"outer":{"inner":{"x":1,"x":2}}}`)},
		{name: "number_leading_zero_root", payload: []byte(`01`)},
		{name: "number_leading_zero_array", payload: []byte(`[01]`)},
		{name: "number_leading_zero_object", payload: []byte(`{"a":01}`)},
		{name: "number_trailing_dot", payload: []byte(`{"a":1.}`)},
		{name: "number_bare_minus", payload: []byte(`[-]`)},
		{name: "number_bare_exponent", payload: []byte(`[1e]`)},
		{name: "number_bare_exponent_sign", payload: []byte(`[1e+]`)},
		{name: "number_plus_sign", payload: []byte(`[+1]`)},
		{name: "number_leading_dot", payload: []byte(`[.5]`)},
		{name: "literal_partial", payload: []byte(`tru`)},
		{name: "literal_truex_root", payload: []byte(`truex`)},
		{name: "literal_truex_array", payload: []byte(`[truex]`)},
		{name: "literal_null_suffix", payload: []byte(`nullx`)},
		{name: "incomplete_object_value", payload: []byte(`{"a":`)},
		{name: "incomplete_object", payload: syntaxTruncatedObject()},
		{name: "incomplete_array", payload: []byte(`[1,2`)},
		{name: "incomplete_array_comma", payload: []byte(`[1,`)},
		{name: "incomplete_string", payload: []byte(`{"a":"x`)},
		{name: "incomplete_escape", payload: []byte(`{"a":"\u12`)},
		{name: "incomplete_literal_in_array", payload: []byte(`[tru`)},
		{name: "lone_open_brace", payload: []byte(`{`)},
		{name: "lone_open_bracket", payload: []byte(`[`)},
		{name: "unexpected_close_root", payload: []byte(`}`)},
		{name: "unexpected_close_bracket_root", payload: []byte(`]`)},
		{name: "mismatched_close_object", payload: []byte(`{"a":1]`)},
		{name: "mismatched_close_array", payload: []byte(`[1,2}`)},
		{name: "extra_close", payload: []byte(`{"a":[1,2]}}`)},
		{name: "trailing_garbage", payload: []byte(`{"a":1} trailing`)},
		{name: "trailing_word_true_prefix", payload: []byte(`{"a":1} tru`)},
		{name: "trailing_truex", payload: []byte(`{"a":1} truex`)},
		{name: "trailing_second_object", payload: []byte(`{"a":1}{"b":2}`)},
		{name: "trailing_second_number", payload: []byte(`123 456`)},
		{name: "trailing_close", payload: []byte(`{"a":1}}`)},
		{name: "object_number_key", payload: []byte(`{1}`)},
		{name: "object_missing_value", payload: []byte(`{"a"}`)},
		{name: "object_missing_colon_value", payload: []byte(`{"a":}`)},
		{name: "object_missing_colon_number", payload: []byte(`{"a" 1}`)},
		{name: "object_missing_comma", payload: []byte(`{"a":1 "b":2}`)},
		{name: "array_missing_comma", payload: []byte(`[1 2]`)},
		{name: "object_trailing_comma", payload: []byte(`{"a":1,}`)},
		{name: "array_trailing_comma", payload: []byte(`[1,]`)},
		{name: "array_leading_comma", payload: []byte(`[,1]`)},
		{name: "object_leading_comma", payload: []byte(`{,}`)},
		{name: "object_double_comma", payload: []byte(`{"a":1,,}`)},
		{name: "invalid_utf8_in_string", payload: []byte("{\"k\": \"\xff\"}")},
		{name: "invalid_utf8_overlong", payload: []byte("{\"k\": \"\xc0\xaf\"}")},
		{name: "invalid_utf8_after_syntax_error", payload: []byte("{\"k\":}\xff")},
		{name: "depth_at_limit", payload: nestedArrayJSON(64)},
		{name: "depth_over_limit", payload: nestedArrayJSON(65)},
		{name: "wide_array_at_limit", payload: wideArrayJSON(4096)},
		{name: "wide_array_over_limit", payload: wideArrayJSON(4097)},
		{name: "wide_object_at_limit", payload: wideObjectJSON(1024)},
		{name: "wide_object_over_limit", payload: wideObjectJSON(1025)},
		{name: "long_key_over_limit", payload: walkLongKeyJSON(16385)},
		{name: "long_key_at_limit", payload: walkLongKeyJSON(16384)},
		{name: "long_key_decoded_short", payload: walkEscapedKeyJSON(10000)},
		{name: "long_key_decoded_over_limit", payload: walkEscapedKeyJSON(20000)},
		{name: "long_number_at_limit", payload: walkLongNumberJSON(64)},
		{name: "long_number_over_limit", payload: walkLongNumberJSON(65)},
		{name: "array_count_before_number_length", payload: walkArrayCountBeforeNumberLengthJSON()},
		{name: "object_count_before_key_length", payload: walkObjectCountBeforeKeyLengthJSON()},
		{name: "too_many_tokens", payload: walkTokenLimitJSON()},
		{name: "bytes_at_limit", payload: walkExactBytesJSON(repair.DefaultMaxArgsBytes)},
		{name: "bytes_over_limit", payload: walkExactBytesJSON(repair.DefaultMaxArgsBytes + 1)},
		{name: "small_max_depth", payload: []byte(`{"a":{"b":1}}`), maxArgs: 12},
		{name: "small_max_ok", payload: []byte(`{"a":1}`), maxArgs: 12},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			maxArgs := tc.maxArgs
			if maxArgs <= 0 {
				maxArgs = repair.DefaultMaxArgsBytes
			}
			assertJSONWalkEquivalent(t, tc.payload, maxArgs)
		})
	}
}

func TestJSONWalk_CanceledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	payload := []byte(`{"a":1}`)
	preErr := repair.ExportPreflightArgsJSON(ctx, payload, repair.DefaultMaxArgsBytes)
	if preErr == nil {
		t.Fatal("preflight oracle: expected canceled error")
	}
	_, gotErr := repair.ExportPreflightParseOrderedJSON(ctx, payload, repair.DefaultMaxArgsBytes)
	assertSameSchemaErr(t, "canceled", gotErr, preErr)
}

func FuzzJSONWalkPreflightEquivalence(f *testing.F) {
	for _, seed := range []string{
		`{"a":1}`, `{"a":}`, `[01]`, `truex`, `{"s":"\ud800\udc00"}`,
		`{"s":"\ud800x"}`, `[1,`, `{"a":1} 2`, `{"a":1} x`, `[[0,0],123456789]`,
		`{"z":"bad`, `"\uD800\uD800"`, `1 2`, `{`, `} `, `[]`, ``, `[2222e+]`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 4096 {
			t.Skip()
		}
		assertJSONWalkEquivalent(t, data, repair.DefaultMaxArgsBytes)
	})
}

func assertJSONWalkEquivalent(t *testing.T, payload []byte, maxArgs int) {
	t.Helper()
	ctx := context.Background()
	preErr := repair.ExportPreflightArgsJSON(ctx, payload, maxArgs)
	var parsed any
	var parseErr error
	if preErr == nil {
		parsed, parseErr = repair.ExportParseOrderedJSON(payload)
	}
	ordered, orderedErr := repair.ExportPreflightParseOrderedJSON(ctx, payload, maxArgs)
	if preErr != nil {
		assertSameSchemaErr(t, string(payload), orderedErr, preErr)
		return
	}
	if parseErr != nil {
		if orderedErr == nil {
			t.Fatalf("payload %q: preflight passes and parse fails (%v) but ordered walk succeeds with %v", payload, parseErr, ordered)
		}
		return
	}
	if orderedErr != nil {
		t.Fatalf("payload %q: preflight+parse succeed but ordered walk fails: %v", payload, orderedErr)
	}
	want, err := jsoncodec.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal oracle value: %v", err)
	}
	got, err := jsoncodec.Marshal(ordered)
	if err != nil {
		t.Fatalf("marshal ordered value: %v", err)
	}
	if string(want) != string(got) {
		t.Fatalf("payload %q: ordered value %s, oracle value %s", payload, got, want)
	}
	// Independent oracle: an encoding/json decode must produce the same DOM.
	// Compare decoded values, not marshaled bytes: the ordered tree marshals
	// in insertion order while stdlib sorts map keys.
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var oracle any
	if err := dec.Decode(&oracle); err != nil {
		t.Fatalf("payload %q: encoding/json decode: %v", payload, err)
	}
	var gotPlain any
	dec = json.NewDecoder(bytes.NewReader(got))
	dec.UseNumber()
	if err := dec.Decode(&gotPlain); err != nil {
		t.Fatalf("payload %q: decode ordered value: %v", payload, err)
	}
	if !reflect.DeepEqual(gotPlain, oracle) {
		t.Fatalf("payload %q: ordered DOM != encoding/json DOM", payload)
	}
}

func assertSameSchemaErr(t *testing.T, label string, got, want error) {
	t.Helper()
	if want == nil {
		t.Fatalf("%s: oracle succeeded, ordered error %v", label, got)
	}
	if got == nil {
		t.Fatalf("%s: oracle error %v, ordered succeeded", label, want)
	}
	var gotSE, wantSE *repair.SchemaError
	if !errors.As(got, &gotSE) || !errors.As(want, &wantSE) {
		t.Fatalf("%s: got %T (%v), want %T (%v)", label, got, got, want, want)
	}
	if *gotSE != *wantSE {
		t.Fatalf("%s: ordered SchemaError %+v, oracle %+v", label, *gotSE, *wantSE)
	}
}

func syntaxTruncatedObject() []byte { return []byte(`{"a":1`) }

func walkLongKeyJSON(n int) []byte {
	return []byte(`{"` + strings.Repeat("k", n) + `":1}`)
}

func walkEscapedKeyJSON(escapes int) []byte {
	return []byte(`{"` + strings.Repeat(`\u0061`, escapes) + `":1}`)
}

func walkLongNumberJSON(digits int) []byte {
	return []byte(`{"n":` + strings.Repeat("9", digits) + `}`)
}

// Element 4097 is both over the array count and an over-long number; the
// count check must win, as in the token preflight.
func walkArrayCountBeforeNumberLengthJSON() []byte {
	var b strings.Builder
	b.WriteByte('[')
	b.WriteString(strings.Repeat("1,", 4096))
	b.WriteString(strings.Repeat("9", 80))
	b.WriteByte(']')
	return []byte(b.String())
}

// The 1025th key is both over the object-key count and over-long; the count
// check must win, as in the token preflight.
func walkObjectCountBeforeKeyLengthJSON() []byte {
	var b strings.Builder
	b.WriteByte('{')
	for i := range 1024 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":1`, i)
	}
	b.WriteString(`,"` + strings.Repeat("k", 17000) + `":1}`)
	return []byte(b.String())
}

// Root array at the element limit whose object elements push the token count
// (1 + 4096*4 + 1) past the 16384 token limit within the byte limit.
func walkTokenLimitJSON() []byte {
	var b strings.Builder
	b.WriteByte('[')
	for i := range 4096 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"a":1}`)
	}
	b.WriteByte(']')
	return []byte(b.String())
}

func walkExactBytesJSON(total int) []byte {
	const skeleton = `{"x":""}`
	return []byte(`{"x":"` + strings.Repeat("a", total-len(skeleton)) + `"}`)
}
