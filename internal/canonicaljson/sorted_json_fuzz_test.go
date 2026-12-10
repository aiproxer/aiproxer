package canonicaljson_test

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
)

// FuzzSortedJSONBlobMatchesEncodingJSON holds the streamed canonical form to the
// v1 encoding/json result for every document the legacy decoder accepts, and to
// its exact error for every document it rejects.
func FuzzSortedJSONBlobMatchesEncodingJSON(f *testing.F) {
	for _, seed := range []string{
		`{"b":2,"a":1}`,
		`[1,"\u00e9",{"z":0,"z":1}]`,
		`"\ud800 \ud800\udc00 \udc00"`,
		"[\"\xff\xfe\"]",
		`{"dup":"old","\u0064up":"new"}`,
		`{"a":`,
		`123`,
		` {} trailing`,
		`[[[{"a":[1,2,{"b":null}]}]]]`,
		objectChain(130, `{"z":0,"a":[1,2,{"b":null}]}`),
		alternatingChain(130, `[{"b":null},[],{}]`),
		`{"a":[1,2],"a":{"b":[3]},"a":[4]}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1<<16 {
			t.Skip()
		}
		want, wantErr := canonicaljson.SortedJSON([]byte(raw))
		var wantQuoted []byte
		if wantErr == nil {
			var err error
			if wantQuoted, err = json.Marshal(string(want)); err != nil {
				t.Fatal(err)
			}
		}
		blob := readAtBlob(t, raw)
		err := canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			for _, check := range []struct {
				quoted bool
				want   []byte
			}{{false, want}, {true, wantQuoted}} {
				var out bytes.Buffer
				if err := write(&out, check.quoted); err != nil {
					return err
				}
				if wantErr != nil {
					continue
				}
				if !bytes.Equal(out.Bytes(), check.want) {
					return &mismatchError{quoted: check.quoted, got: out.Bytes(), want: check.want}
				}
			}
			return nil
		})
		if wantErr != nil {
			if err == nil {
				t.Fatalf("accepted %q, legacy rejected: %v", raw, wantErr)
			}
			if err.Error() != wantErr.Error() {
				t.Fatalf("error for %q = %v, legacy %v", raw, err, wantErr)
			}
			return
		}
		if err != nil {
			if mismatch, ok := err.(*mismatchError); ok {
				t.Fatalf("%q quoted=%v: got %q, want %q", raw, mismatch.quoted, truncate(mismatch.got), truncate(mismatch.want))
			}
			t.Fatalf("streamed write of %q: %v", raw, err)
		}
	})
}

type mismatchError struct {
	quoted bool
	got    []byte
	want   []byte
}

func (e *mismatchError) Error() string { return "canonical mismatch" }
