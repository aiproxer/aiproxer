package frontendpipe

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"golang.org/x/sync/semaphore"
)

func TestCanonicalCapture_AdoptsNativeProbeBackingAndReplaysTail(t *testing.T) {
	const block = spill.Threshold
	readErr := errors.New("fixture read error")
	for _, tc := range []struct {
		name                 string
		size, prefix, budget int
		limit                int
		spillLengths         []int64
		refused              bool
		terminalErr          error
	}{
		{name: "short at the limit", size: block - 1, prefix: block - 1, budget: block},
		{name: "exact threshold", size: block, prefix: block, budget: block, spillLengths: []int64{block}},
		{name: "partial prefix closes in scratch", size: block, prefix: block - 1500, budget: block, spillLengths: []int64{block}},
		{name: "whole extent followed by a block and tail", size: 2*block + 1536, prefix: block + 123, budget: 2 * block, spillLengths: []int64{block + 123, block}},
		{name: "storage refusal keeps backing", size: block + 123, prefix: block + 123, budget: block + 123, refused: true},
		{name: "continuation uses remaining limit", size: 1024, prefix: 768, limit: 900, budget: block},
		{name: "zero remaining limit still checks EOF", size: 1024, prefix: 768, limit: 768, budget: block},
		{name: "replayed read error", size: 1024, prefix: 768, budget: block, terminalErr: readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const head, tail = `{"input":"`, `"}`
			payload := strings.Repeat("qwertyuiop", (tc.size+9)/10)
			body := head + payload[:tc.size-len(head)-len(tail)] + tail
			limiter := decodeqos.New(1, int64(tc.budget))
			release, ok, err := limiter.TryRetain(t.Context(), int64(tc.prefix))
			if err != nil || !ok {
				t.Fatalf("probe retain: ok=%v err=%v", ok, err)
			}
			prefix := make([]byte, tc.prefix)
			copy(prefix, body)
			memory := &nativeProbeMemory{data: prefix, retainedBody: retainedBody{limiter: limiter, release: release}}
			rest := body[tc.prefix:]
			terminalErr := tc.terminalErr
			if rest == "" {
				terminalErr, rest = io.EOF, "must not read after replayed EOF"
			}
			source := io.NopCloser(strings.NewReader(rest))
			remainder := &nativeProbeTail{Reader: source, err: terminalErr}
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", http.NoBody)
			r.ContentLength = int64(tc.size)
			r.Body = &nativeProbeReplay{Reader: io.MultiReader(memory, remainder), Closer: source, memory: memory, tail: remainder}
			defer ReleaseNativeResponsesProbe(r)
			ledger := spill.NewLedger()
			if tc.refused {
				ledger = &spill.Ledger{}
			}
			session := spill.NewSession(ledger, nil)
			defer session.Close()
			retained := retainedBody{limiter: limiter}
			defer retained.close()
			limit := tc.limit
			if limit == 0 {
				limit = tc.size
			}
			captured, err := captureCanonical(t.Context(), httptest.NewRecorder(), r, int64(limit), session, nil, &retained)
			switch {
			case tc.limit > 0:
				if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
					t.Fatalf("capture error=%v, want body limit error", err)
				}
			case tc.terminalErr != nil:
				if !errors.Is(err, tc.terminalErr) {
					t.Fatalf("capture error=%v, want %v", err, tc.terminalErr)
				}
			default:
				if err != nil || captured.scanErr != nil {
					t.Fatalf("capture=%+v err=%v", captured, err)
				}
				if len(captured.blocks) != len(tc.spillLengths) {
					t.Fatalf("provisional blocks=%d, want %d", len(captured.blocks), len(tc.spillLengths))
				}
				for i, want := range tc.spillLengths {
					if _, ok := any(captured.blocks[i]).(aipapi.BlobSource); ok {
						t.Fatal("provisional capture must not publish a canonical blob source")
					}
					if got := captured.blocks[i].Len(); got != want {
						t.Fatalf("block %d length=%d, want %d", i, got, want)
					}
				}
				// Use a nonzero offset and read back across every extent boundary.
				got, err := io.ReadAll(captured.section(t.Context(), 7, int64(tc.size)-7))
				if err != nil || string(got) != body[7:] {
					t.Fatalf("section did not replay the exact bytes: length=%d err=%v", len(got), err)
				}
				if len(tc.spillLengths) == 0 {
					if &captured.tail[0] != &prefix[0] {
						t.Fatal("inline capture replaced the already-accounted probe backing")
					}
					ReleaseNativeResponsesProbe(r)
					extra, ok, err := limiter.TryRetain(t.Context(), int64(tc.budget-tc.prefix+1))
					if ok {
						extra()
					}
					if err != nil || ok {
						t.Fatalf("replay cleanup released adopted backing: ok=%v err=%v", ok, err)
					}
				}
				retained.close()
			}
			all, ok, err := limiter.TryRetain(t.Context(), int64(tc.budget))
			if err != nil || !ok {
				t.Fatalf("retained bytes not released: ok=%v err=%v", ok, err)
			}
			all()
		})
	}
}

func probeBody(t *testing.T, body []byte, coding string) []byte {
	t.Helper()
	if coding == "" {
		return body
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func probeRequest(t *testing.T, raw []byte, coding string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if coding != "" {
		r.Header.Set("Content-Encoding", coding)
	}
	return r
}

// replayRemainder reads the request body after a probe and fails when the
// remaining bytes differ from the client's original frames.
func replayRemainder(t *testing.T, r *http.Request, raw []byte) {
	t.Helper()
	rest, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if !bytes.Equal(rest, raw) {
		t.Fatalf("replayed body = %q, want the client's original %q", rest, raw)
	}
}

// TestPeekNativeResponsesCreate_ClassifiesBackgroundCreate proves the probe
// resolves a provider-owned background create and leaves the body replayable.
func TestPeekNativeResponsesCreate_ClassifiesBackgroundCreate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want NativeResponsesCreateKind
	}{
		{name: "true", body: `{"model":"gpt-4o","input":"hi","background":true}`, want: NativeResponsesCreateBackground},
		{name: "true first", body: `{"background":true,"model":"gpt-4o","input":"hi"}`, want: NativeResponsesCreateBackground},
		{name: "escaped key", body: `{"backgrou\u006ed":true,"model":"gpt-4o","input":"hi"}`, want: NativeResponsesCreateBackground},
		{name: "absent", body: `{"model":"gpt-4o","input":"hi"}`, want: NativeResponsesCreateOrdinary},
		{name: "false", body: `{"model":"gpt-4o","input":"hi","background":false}`, want: NativeResponsesCreateOrdinary},
		{name: "null", body: `{"model":"gpt-4o","input":"hi","background":null}`, want: NativeResponsesCreateOrdinary},
		{name: "nested background is not top level", body: `{"model":"gpt-4o","input":"hi","metadata":{"background":true}}`, want: NativeResponsesCreateOrdinary},
		// The probe stops at the first true background value, so a duplicated
		// control whose true value comes last hands the body to the delegate,
		// which refuses the duplicate natively before any upstream call. A
		// duplicate whose true value comes first is still a background create:
		// the delegate owns the strict parse.
		{name: "duplicate key after true", body: `{"model":"gpt-4o","input":"hi","background":true,"background":false}`, want: NativeResponsesCreateBackground},
		{name: "duplicate key before true", body: `{"model":"gpt-4o","input":"hi","background":false,"background":true}`, want: NativeResponsesCreateUnclassified},
		{name: "non boolean", body: `{"model":"gpt-4o","input":"hi","background":"true"}`, want: NativeResponsesCreateUnclassified},
		{name: "trailing data", body: `{"model":"gpt-4o","input":"hi"} {"background":true}`, want: NativeResponsesCreateUnclassified},
		{name: "truncated", body: `{"model":"gpt-4o","input":"hi","background":tru`, want: NativeResponsesCreateUnclassified},
		{name: "empty", body: ``, want: NativeResponsesCreateUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := probeRequest(t, []byte(tc.body), "")
			if got := peekNativeResponsesCreate(t.Context(), r, Config{}, nil); got != tc.want {
				t.Fatalf("kind = %v, want %v", got, tc.want)
			}
			replayRemainder(t, r, []byte(tc.body))
		})
	}
}

// TestPeekNativeResponsesCreate_GzipPreservesRawFrames proves a gzip-coded
// create is classified from a bounded decompressed copy while the forwarded
// frames stay byte-identical.
func TestPeekNativeResponsesCreate_GzipPreservesRawFrames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want NativeResponsesCreateKind
	}{
		{name: "gzip background", body: `{"model":"gpt-4o","input":"hi","background":true}`, want: NativeResponsesCreateBackground},
		{name: "gzip ordinary", body: `{"model":"gpt-4o","input":"hi"}`, want: NativeResponsesCreateOrdinary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := probeBody(t, []byte(tc.body), "gzip")
			r := probeRequest(t, raw, "gzip")
			if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 0}, semaphore.NewWeighted(1<<20)); got != tc.want {
				t.Fatalf("kind = %v, want %v", got, tc.want)
			}
			replayRemainder(t, r, raw)
		})
	}
}

// TestPeekNativeResponsesCreate_DeclinesUnreadableIngress proves the probe
// never guesses: an unsupported coding, an over-bound body, and a coding that
// is not a gzip stream all decline without consuming the client's bytes.
func TestPeekNativeResponsesCreate_DeclinesUnreadableIngress(t *testing.T) {
	t.Parallel()
	t.Run("unsupported coding", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"model":"gpt-4o","input":"hi","background":true}`)
		r := probeRequest(t, raw, "br")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{}, nil); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("stacked codings", func(t *testing.T) {
		t.Parallel()
		raw := probeBody(t, []byte(`{"model":"gpt-4o","input":"hi","background":true}`), "gzip")
		r := probeRequest(t, raw, "gzip, gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{}, nil); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("corrupt gzip", func(t *testing.T) {
		t.Parallel()
		raw := []byte("not-a-gzip-stream")
		r := probeRequest(t, raw, "gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 0}, semaphore.NewWeighted(1<<20)); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("over bound", func(t *testing.T) {
		t.Parallel()
		body := `{"model":"gpt-4o","input":"` + strings.Repeat("x", 64) + `","background":true}`
		raw := []byte(body)
		r := probeRequest(t, raw, "")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 16}, nil); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("gzip over decoded bound", func(t *testing.T) {
		t.Parallel()
		body := `{"background":true,"model":"gpt-4o","input":"` + strings.Repeat("x", 4096) + `"}`
		raw := probeBody(t, []byte(body), "gzip")
		r := probeRequest(t, raw, "gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 1024}, semaphore.NewWeighted(1<<20)); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
}

type probeFaultBody struct {
	io.Reader
	failed bool
}

func (b *probeFaultBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if !b.failed {
		b.failed = true
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (*probeFaultBody) Close() error { return nil }

func TestPeekNativeResponsesCreate_ReplaysReadError(t *testing.T) {
	t.Parallel()
	for _, coding := range []string{"identity", "gzip"} {
		t.Run(coding, func(t *testing.T) {
			for _, background := range []string{"false", "true"} {
				raw := []byte(`{"background":` + background + `}`)
				if coding == "gzip" {
					raw = probeBody(t, raw, coding)
				}
				r := probeRequest(t, raw, coding)
				r.Body = &probeFaultBody{Reader: bytes.NewReader(raw)}
				if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 1024}, semaphore.NewWeighted(1<<20)); got != NativeResponsesCreateUnclassified {
					t.Errorf("kind = %v, want unclassified for errored %s body", got, background)
				}
				replay, err := io.ReadAll(r.Body)
				if !bytes.Equal(replay, raw) || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("replayed %d bytes, error %v, want %d bytes and unexpected EOF", len(replay), err, len(raw))
				}
			}
		})
	}
}

type probeReadFunc func([]byte) (int, error)

func (f probeReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestPeekNativeResponsesCreate_DoesNotReserveCapForShortChunkedPrefix(t *testing.T) {
	const limit = 8 << 10
	limiter := decodeqos.New(1, limit)
	body := []byte(`{"model":"stub:gpt-4o","input":"hello"}`)
	r := probeRequest(t, body, "")
	r.ContentLength = -1
	part := 12
	r.Body = io.NopCloser(probeReadFunc(func(p []byte) (int, error) {
		if part != 0 {
			n := copy(p, body[:part])
			part = 0
			return n, nil
		}
		release, ok, err := limiter.TryRetain(t.Context(), 128)
		if err != nil || !ok {
			t.Errorf("short incomplete request reserved the capacity needed by another small request: ok=%v err=%v", ok, err)
		} else {
			release()
		}
		return copy(p, body[12:]), io.EOF
	}))
	if kind := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: limit, DecodeAdmission: limiter}, nil); kind != NativeResponsesCreateOrdinary {
		t.Fatalf("kind %v, want ordinary", kind)
	}
	defer ReleaseNativeResponsesProbe(r)
	replayRemainder(t, r, body)
}
