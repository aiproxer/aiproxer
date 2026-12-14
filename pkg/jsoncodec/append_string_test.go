package jsoncodec_test

import (
	stdjson "encoding/json"
	"math/rand/v2"
	"testing"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// expectedJSONStringV1 is the AppendJSONString contract for invalid UTF-8:
// each invalid byte becomes the six-byte escape \ufffd, independent of the
// stdlib experiment in effect (jsonv2 Marshal emits raw U+FFFD bytes).
func expectedJSONStringV1(s string) string {
	const hex = "0123456789abcdef"
	out := []byte{'"'}
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			out = append(out, s[start:i]...)
			switch b {
			case '\\', '"':
				out = append(out, '\\', b)
			case '\n':
				out = append(out, '\\', 'n')
			case '\r':
				out = append(out, '\\', 'r')
			case '\t':
				out = append(out, '\\', 't')
			case '\b':
				out = append(out, '\\', 'b')
			case '\f':
				out = append(out, '\\', 'f')
			default:
				out = append(out, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			out = append(out, s[start:i]...)
			out = append(out, `\ufffd`...)
			i++
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			out = append(out, s[start:i]...)
			out = append(out, `\u202`...)
			out = append(out, hex[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	out = append(out, s[start:]...)
	out = append(out, '"')
	return string(out)
}

func TestAppendJSONStringMatchesStdlib(t *testing.T) {
	t.Parallel()
	cases := []string{
		"",
		"plain ascii text",
		"a<b>&\"c\"\\d",
		"line\nfeed\rcarriage\ttab",
		"héllo→世界",
		"\u2028\u2029",
		"del\x7fchar",
		"\xff\xfe invalid utf8 \x80\xc0\xaf",
		"surrogate bytes \xed\xa0\x80 end",
		"{\"already\":\"json\"}",
	}
	for b := 0; b < 256; b++ {
		cases = append(cases, string([]byte{byte(b)}), "x"+string([]byte{byte(b)})+"y")
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 256 {
		buf := make([]byte, rng.IntN(64))
		for i := range buf {
			buf[i] = byte(rng.UintN(256))
		}
		cases = append(cases, string(buf))
	}
	probe, err := stdjson.Marshal("\x80")
	if err != nil {
		t.Fatalf("stdlib marshal probe: %v", err)
	}
	stdlibEmitsRawReplacement := string(probe) == "\"\xef\xbf\xbd\""
	for _, s := range cases {
		wantStd, err := stdjson.Marshal(s)
		if err != nil {
			t.Fatalf("stdlib marshal %q: %v", s, err)
		}
		want := string(wantStd)
		if !utf8.ValidString(s) && stdlibEmitsRawReplacement {
			want = expectedJSONStringV1(s)
		}
		got := jsoncodec.AppendJSONString(nil, s)
		if string(got) != want {
			t.Fatalf("AppendJSONString(%q) = %s, want %s", s, got, want)
		}
	}
}
