package jsoncodec_test

import (
	"bytes"
	stdjson "encoding/json"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

func TestDefaultVsStdlib_DifferentialParity(t *testing.T) {
	t.Parallel()

	def := struct {
		Unmarshal func([]byte, any) error
		Marshal   func(any) ([]byte, error)
		Valid     func([]byte) bool
	}{jsoncodec.Unmarshal, jsoncodec.Marshal, jsoncodec.Valid}
	std := struct {
		Unmarshal func([]byte, any) error
		Marshal   func(any) ([]byte, error)
		Valid     func([]byte) bool
	}{stdjson.Unmarshal, stdjson.Marshal, stdjson.Valid}

	type sample struct {
		Model   string               `json:"model"`
		Stream  bool                 `json:"stream"`
		MaxToks *int                 `json:"max_tokens"`
		Zero    string               `json:"zero,omitzero"`
		NumStr  int                  `json:"num_str,string"`
		Raw     jsoncodec.RawMessage `json:"raw"`
		Meta    map[string]string    `json:"meta,omitempty"`
	}

	t.Run("folded_dup_null_and_omitzero", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"Stream":true,"stream":null,"Model":"m","max_tokens":null,"num_str":"42","raw": { "a" : 1 } ,"meta":{"b":"<&>\u2028","a":"1"}}`)
		var got, want sample
		require.NoError(t, def.Unmarshal(in, &got))
		require.NoError(t, std.Unmarshal(in, &want))
		require.Equal(t, want, got)

		gb, err := def.Marshal(got)
		require.NoError(t, err)
		sb, err := std.Marshal(want)
		require.NoError(t, err)
		require.Equal(t, string(sb), string(gb))
	})

	t.Run("input_mutation_isolation", func(t *testing.T) {
		t.Parallel()
		buf := []byte(`{"model":"hello_world_long_string","raw":{"nested":"value"}}`)
		var got sample
		require.NoError(t, jsoncodec.Unmarshal(buf, &got))
		for i := range buf {
			buf[i] = 'X'
		}
		require.Equal(t, "hello_world_long_string", got.Model)
		require.Equal(t, `{"nested":"value"}`, string(got.Raw))
	})

	t.Run("nesting_depth_boundary", func(t *testing.T) {
		t.Parallel()
		nested := func(d int) []byte {
			return []byte(strings.Repeat("[", d) + "1" + strings.Repeat("]", d))
		}
		var v any
		require.NoError(t, def.Unmarshal(nested(10000), &v))
		require.True(t, def.Valid(nested(10000)))
		require.Error(t, def.Unmarshal(nested(10001), &v))
		require.False(t, def.Valid(nested(10001)))
	})

	t.Run("invalid_inputs_and_utf8", func(t *testing.T) {
		t.Parallel()
		for _, bad := range [][]byte{
			[]byte(""),
			[]byte("   "),
			[]byte("{"),
			[]byte(`{"a":1}{}`),
			[]byte("{\"a\":\"\x01\"}"),
			[]byte(`{"stream":"bad","stream":true}`),
		} {
			var g, s sample
			require.Equal(t, std.Unmarshal(bad, &s) != nil, def.Unmarshal(bad, &g) != nil, "input=%q", bad)
			require.Equal(t, std.Valid(bad), def.Valid(bad), "valid=%q", bad)
		}

		var uGot, uWant sample
		rawInvalidUTF8 := []byte("{\"model\":\"a\xffb\"}")
		require.NoError(t, def.Unmarshal(rawInvalidUTF8, &uGot))
		require.NoError(t, std.Unmarshal(rawInvalidUTF8, &uWant))
		require.Equal(t, uWant.Model, uGot.Model)
		require.Equal(t, std.Valid(rawInvalidUTF8), def.Valid(rawInvalidUTF8))
	})

	t.Run("decoder_tokens_and_encoder_html", func(t *testing.T) {
		t.Parallel()
		dec := jsoncodec.NewDecoder(strings.NewReader(`{"n":12345678901234567890}`))
		dec.UseNumber()
		dec.DisallowUnknownFields()

		tok, err := dec.Token()
		require.NoError(t, err)
		require.Equal(t, stdjson.Delim('{'), tok)
		key, err := dec.Token()
		require.NoError(t, err)
		require.Equal(t, "n", key)
		num, err := dec.Token()
		require.NoError(t, err)
		require.Equal(t, stdjson.Number("12345678901234567890"), num)
		end, err := dec.Token()
		require.NoError(t, err)
		require.Equal(t, stdjson.Delim('}'), end)
		_, err = dec.Token()
		require.ErrorIs(t, err, io.EOF)

		var gBuf, sBuf bytes.Buffer
		gEnc := jsoncodec.NewEncoder(&gBuf)
		gEnc.SetEscapeHTML(false)
		require.NoError(t, gEnc.Encode(map[string]string{"k": "<&>"}))

		sEnc := stdjson.NewEncoder(&sBuf)
		sEnc.SetEscapeHTML(false)
		require.NoError(t, sEnc.Encode(map[string]string{"k": "<&>"}))
		require.Equal(t, sBuf.String(), gBuf.String())
	})

	t.Run("compact_indent_htmlescape_and_nan", func(t *testing.T) {
		t.Parallel()
		src := []byte(` { "k" : "<&>" } `)
		var gComp, sComp bytes.Buffer
		require.NoError(t, jsoncodec.Compact(&gComp, src))
		require.NoError(t, stdjson.Compact(&sComp, src))
		require.Equal(t, sComp.String(), gComp.String())

		var gInd, sInd bytes.Buffer
		require.NoError(t, jsoncodec.Indent(&gInd, src, "", "  "))
		require.NoError(t, stdjson.Indent(&sInd, src, "", "  "))
		require.Equal(t, sInd.String(), gInd.String())

		var gHTML, sHTML bytes.Buffer
		jsoncodec.HTMLEscape(&gHTML, src)
		stdjson.HTMLEscape(&sHTML, src)
		require.Equal(t, sHTML.String(), gHTML.String())

		_, err := jsoncodec.Marshal(math.NaN())
		require.Error(t, err)
	})
}

// Decoded strings must own their backing: callers retain decoded values
// beyond the input buffer's lifetime, so a zero-copy backend mode must
// never alias the caller's input buffer.
func TestUnmarshalDecodedStringsDoNotAliasInput(t *testing.T) {
	t.Parallel()

	for name, decode := range map[string]func([]byte, any) error{
		"Unmarshal":          jsoncodec.Unmarshal,
		"UnmarshalValidated": jsoncodec.UnmarshalValidated,
	} {
		t.Run(name, func(t *testing.T) {
			src := []byte(`{"model":"prefix-fixture-model","msg":"hello"}`)
			var v struct {
				Model string `json:"model"`
				Msg   string `json:"msg"`
			}
			require.NoError(t, decode(src, &v))
			for i := range src {
				src[i] = 'x'
			}
			require.Equal(t, "prefix-fixture-model", v.Model)
			require.Equal(t, "hello", v.Msg)
		})
	}
}
