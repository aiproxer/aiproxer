package streamjson

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestPrepare_LengthOnlyBody(t *testing.T) {
	for _, name := range []string{"inline", "spilled"} {
		t.Run(name, func(t *testing.T) {
			wire, skeleton, fragments := prepareFixture(t, name == "spilled")
			body, err := Prepare(t.Context(), skeleton, fragments)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			if _, ok := any(body).(interface{ SHA256() [32]byte }); ok {
				t.Fatal("length-only body must not offer a digest")
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := body.Send(req, func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				got, err := io.ReadAll(r.Body)
				if err != nil || r.ContentLength != int64(len(wire)) || !bytes.Equal(got, wire) {
					t.Errorf("read %d bytes, advertised %d, want %d exact bytes: %v", len(got), r.ContentLength, len(wire), err)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		})
	}
}

func BenchmarkPrepare1MiB(b *testing.B) {
	for _, name := range []string{"inline", "spilled"} {
		b.Run(name, func(b *testing.B) {
			wire, skeleton, fragments := prepareFixture(b, name == "spilled")
			b.ReportAllocs()
			for b.Loop() {
				body, err := Prepare(b.Context(), skeleton, fragments)
				if err != nil {
					b.Fatal(err)
				}
				if got := body.Len(); got != int64(len(wire)) {
					b.Fatalf("length = %d, want %d", got, len(wire))
				}
				body.Close()
			}
		})
	}
}

func prepareFixture(tb testing.TB, spilled bool) (wire, skeleton []byte, fragments Fragments) {
	tb.Helper()
	const empty = `{"text":""}`
	payload := bytes.Repeat([]byte("x"), 1<<20-len(empty))
	wire = append(append([]byte(`{"text":"`), payload...), '"', '}')
	if !spilled {
		return wire, wire, Fragments{}
	}
	session := spill.NewSession(spill.NewLedger(), nil)
	tb.Cleanup(session.Close)
	source, err := session.Store(bytes.NewReader(payload), int64(len(payload)))
	if err != nil || source == nil {
		tb.Fatalf("store spilled fixture: %v", err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		tb.Fatal(err)
	}
	return wire, []byte(`{"text":"slot"}`), Fragments{slots: []fragment{{marker: "slot", blob: blob, length: blob.Len()}}}
}
