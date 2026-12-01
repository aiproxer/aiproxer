package frontendpipe

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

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
			if got := peekNativeResponsesCreate(t.Context(), r, Config{}); got != tc.want {
				t.Fatalf("kind = %v, want %v", got, tc.want)
			}
			replayRemainder(t, r, []byte(tc.body))
		})
	}
}

func probeGzipConfig(t *testing.T, bodyLimit int64) Config {
	t.Helper()
	ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return Config{MaxRequestBodyBytes: bodyLimit, LargePayload: LargePayloadConfig{NativeGzipReplayLedger: ledger}}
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
			if got := peekNativeResponsesCreate(t.Context(), r, probeGzipConfig(t, 0)); got != tc.want {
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
		if got := peekNativeResponsesCreate(t.Context(), r, Config{}); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("stacked codings", func(t *testing.T) {
		t.Parallel()
		raw := probeBody(t, []byte(`{"model":"gpt-4o","input":"hi","background":true}`), "gzip")
		r := probeRequest(t, raw, "gzip, gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{}); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("corrupt gzip", func(t *testing.T) {
		t.Parallel()
		raw := []byte("not-a-gzip-stream")
		r := probeRequest(t, raw, "gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, probeGzipConfig(t, 0)); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("over bound", func(t *testing.T) {
		t.Parallel()
		body := `{"model":"gpt-4o","input":"` + strings.Repeat("x", 64) + `","background":true}`
		raw := []byte(body)
		r := probeRequest(t, raw, "")
		if got := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: 16}); got != NativeResponsesCreateUnclassified {
			t.Fatalf("kind = %v, want unclassified", got)
		}
		replayRemainder(t, r, raw)
	})
	t.Run("gzip over decoded bound", func(t *testing.T) {
		t.Parallel()
		body := `{"background":true,"model":"gpt-4o","input":"` + strings.Repeat("x", 4096) + `"}`
		raw := probeBody(t, []byte(body), "gzip")
		r := probeRequest(t, raw, "gzip")
		if got := peekNativeResponsesCreate(t.Context(), r, probeGzipConfig(t, 1024)); got != NativeResponsesCreateUnclassified {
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
				if got := peekNativeResponsesCreate(t.Context(), r, probeGzipConfig(t, 1024)); got != NativeResponsesCreateUnclassified {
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
	if kind := peekNativeResponsesCreate(t.Context(), r, Config{MaxRequestBodyBytes: limit, DecodeAdmission: limiter}); kind != NativeResponsesCreateOrdinary {
		t.Fatalf("kind %v, want ordinary", kind)
	}
	defer ReleaseNativeResponsesProbe(r)
	replayRemainder(t, r, body)
}

func TestPeekNativeResponsesCreate_UsesSpoolBudget(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"input":"` + strings.Repeat("x", 16<<10) + `"}`)
	for _, tc := range []struct {
		name         string
		budget       int64
		wantKind     NativeResponsesCreateKind
		wantReserved int64
	}{
		{"complete", 64 << 10, NativeResponsesCreateOrdinary, int64(len(raw))},
		{"exhausted", 10 << 10, NativeResponsesCreateUnclassified, nativeProbeChunk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{
				MemorySpoolBytes:      64,
				MaxInflightSpoolBytes: tc.budget,
			})
			if err != nil {
				t.Fatal(err)
			}
			r := probeRequest(t, raw, "")
			cfg := Config{LargePayload: LargePayloadConfig{
				Enabled: true, SpoolDir: dir, MemorySpoolBytes: 64, SpoolLedger: ledger,
			}}
			kind := peekNativeResponsesCreate(t.Context(), r, cfg)
			defer ReleaseNativeResponsesProbe(r)
			if kind != tc.wantKind || ledger.InflightBytes() != tc.wantReserved {
				t.Fatalf("kind %v, reserved %d bytes, want %v and %d bytes", kind, ledger.InflightBytes(), tc.wantKind, tc.wantReserved)
			}
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 {
				t.Fatalf("spill files = %v, err = %v", files, err)
			}
			replayRemainder(t, r, raw)
			ReleaseNativeResponsesProbe(r)
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || ledger.ActiveReservations() != 0 {
				t.Fatalf("after release: files = %v, error = %v, reservations = %d", files, err, ledger.ActiveReservations())
			}
		})
	}
}

func TestNativeCreateProbe_ReusesSpoolForOrdinaryCapture(t *testing.T) {
	t.Parallel()
	const budget = 20 << 10
	input := strings.Repeat("x", 16<<10)
	for _, tc := range []struct {
		name string
		raw  []byte
		kind NativeResponsesCreateKind
	}{
		{"complete ordinary", []byte(`{"input":"` + input + `","background":false}`), NativeResponsesCreateOrdinary},
		{"declined background prefix", []byte(`{"background":true,"input":"` + input + `"}`), NativeResponsesCreateBackground},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{
				MemorySpoolBytes: 64, MaxInflightSpoolBytes: budget,
			})
			if err != nil {
				t.Fatal(err)
			}
			spec := &Spec[struct{}]{Config: Config{LargePayload: LargePayloadConfig{
				Enabled: true, ThresholdBytes: 1, SpoolDir: t.TempDir(), MemorySpoolBytes: 64, SpoolLedger: ledger,
			}}}
			r := probeRequest(t, tc.raw, "")
			if kind := peekNativeResponsesCreate(t.Context(), r, spec.Config); kind != tc.kind {
				t.Fatalf("kind %v, want %v", kind, tc.kind)
			}
			defer ReleaseNativeResponsesProbe(r)
			capture, _, err := CaptureCandidateBody(t.Context(), spec, httptest.NewRecorder(), r, spec.maxBodyLimit())
			if err != nil || capture.Outcome != largebody.CaptureOutcomeCompleted || capture.Completed == nil {
				t.Fatalf("outcome %v, capture error %v, read error %v", capture.Outcome, capture.Err, err)
			}
			defer func() { _ = capture.Completed.Close() }()
			ReleaseNativeResponsesProbe(r)
			rc, err := capture.Completed.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			got, err := io.ReadAll(rc)
			if err != nil || !bytes.Equal(got, tc.raw) || capture.ScannerErr != nil || capture.ScannerResult.Bytes != len(tc.raw) {
				t.Fatalf("captured %d bytes, scanner %+v, errors %v and %v", len(got), capture.ScannerResult, capture.ScannerErr, err)
			}
		})
	}
}
