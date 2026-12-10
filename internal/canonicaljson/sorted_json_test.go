package canonicaljson_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type sortedFixture string

func (s sortedFixture) Len() int64       { return int64(len(s)) }
func (s sortedFixture) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s sortedFixture) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

func TestSortedJSONBlobMatchesEncodingJSON(t *testing.T) {
	for _, raw := range []string{
		` {"b":[{"z":0,"a":true}, [], {}, null], "a":-0.01E+03, "dup":"old", "\u0064up":"new"} `,
		`{"":"empty key","b":"\ud800\udc00\ud800x\udc00","\ud800":"invalid surrogate key","a":"\b\f\n\r\t\"\\\/\u0000\u2028\u2029<>&é"}`,
		`[1.0,1e+0,true,false,"` + strings.Repeat("x", 1020) + `é🙂"]`,
		"[\"" + strings.Repeat("x", 3100) + "\xff\"]",
		`{"b":2,"a":1} trailing input`,
		strings.Repeat("[", 129) + `{"b":2,"a":1}` + strings.Repeat("]", 129),
		`"simple scalar"`, `null`, `123`, `[]`, `{}`,
	} {
		var value any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			t.Fatalf("invalid test fixture: %v", err)
		}
		want, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		wantQuoted, err := json.Marshal(string(want))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := aipapi.NewContentBlob(sortedFixture(raw))
		if err != nil {
			t.Fatal(err)
		}
		err = canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			for _, tc := range []struct {
				quoted bool
				want   []byte
			}{{false, want}, {true, wantQuoted}} {
				var out bytes.Buffer
				if err := write(&out, tc.quoted); err != nil {
					return err
				}
				if !bytes.Equal(out.Bytes(), tc.want) {
					t.Errorf("len=%d quoted=%v: got %q, want %q", len(raw), tc.quoted, out.Bytes(), tc.want)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("len=%d: %v", len(raw), err)
		}
	}
}
