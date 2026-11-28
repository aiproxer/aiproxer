package frontendpipe_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"weak"

	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

type retainingCapture struct{ payload []byte }

func (s *retainingCapture) WriteRaw(_ context.Context, _ traffic.Leg, _ traffic.CaptureMeta, payload []byte) error {
	s.payload = payload
	return nil
}

type copyingCapture struct{ payload []byte }

func (s *copyingCapture) WriteRaw(_ context.Context, _ traffic.Leg, _ traffic.CaptureMeta, payload []byte) error {
	s.payload = bytes.Clone(payload)
	return nil
}

func TestCanonicalRetentionRawCaptureEligibility(t *testing.T) {
	const budget int64 = 4096
	body := buildJSONPayload(1024)
	for _, tc := range []struct {
		name string
		copy bool
	}{
		{"proven_copy", true},
		{"unverified_retention", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := decodeqos.New(1, budget)
			copied := &copyingCapture{}
			retained := &retainingCapture{}
			spec := newCandidateCaptureSpec(&candidateGatesExec{}, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{}, nil)
			spec.DecodeAdmission = limiter
			spec.TrafficPorts.Raw = retained
			if tc.copy {
				spec.TrafficPorts.Raw = httpcontract.CopyingRawCapture(copied)
			}
			spec.AfterDecode = func(ctx context.Context, _ *frontendpipe.Decoded) error {
				release, ok, err := limiter.TryAcquire(ctx, budget)
				if release != nil {
					release()
				}
				if err != nil || ok == tc.copy {
					t.Errorf("post-decode byte availability=%t under proven copy=%t: %v", ok, tc.copy, err)
				}
				return nil
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/create", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			got := retained.payload
			if tc.copy {
				got = copied.payload
			}
			if res.Code != http.StatusOK || !bytes.Equal(got, body) {
				t.Fatalf("changed capture: status=%d, got %d bytes of %d", res.Code, len(got), len(body))
			}
			release, ok, err := limiter.TryAcquire(t.Context(), budget)
			if err != nil || !ok {
				t.Fatalf("byte charge not retired: ok=%t err=%v", ok, err)
			}
			release()
		})
	}
}

func TestCanonicalRetentionSingleUnknownLengthBodyFitsBudget(t *testing.T) {
	body := buildJSONPayload(8 << 10)
	for _, compressed := range []bool{false, true} {
		name := "chunked"
		if compressed {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			limit := int64(len(body))
			limiter := decodeqos.New(1, limit)
			exec := &candidateGatesExec{}
			spec := newCandidateCaptureSpec(exec, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{}, nil)
			spec.DecodeAdmission = limiter
			spec.MaxRequestBodyBytes = limit
			payload := body
			if compressed {
				var buf bytes.Buffer
				w := gzip.NewWriter(&buf)
				if _, err := w.Write(body); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				payload = buf.Bytes()
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(payload))
			if compressed {
				req.Header.Set("Content-Encoding", "gzip")
			} else {
				req.ContentLength = -1
			}
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusOK || exec.executeCalls != 1 {
				t.Fatalf("status=%d execute calls=%d, want 200 and one execution", res.Code, exec.executeCalls)
			}
		})
	}
}

func TestCanonicalRetentionCandidateKeepsKnownBodyErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		want int
	}{
		{name: "malformed", size: 32, want: http.StatusBadRequest},
		{name: "oversized continuation", size: 8192, want: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := decodeqos.New(1, 4096)
			release, ok, err := limiter.TryRetain(t.Context(), 4096)
			if err != nil || !ok {
				t.Fatalf("reserve test budget: ok=%t err=%v", ok, err)
			}
			defer release()

			exec := &candidateGatesExec{}
			spec := newCandidateCaptureSpec(exec, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{
				Enabled: true, ThresholdBytes: 1, CopyBufferSize: 16,
			}, nil)
			spec.DecodeAdmission = limiter
			spec.MaxRequestBodyBytes = 4096
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(bytes.Repeat([]byte("x"), tc.size)))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != tc.want || res.Header().Get("Retry-After") != "" || exec.executeCalls != 0 {
				t.Fatalf("status=%d retry=%q execute calls=%d, want %d with no retry or execution",
					res.Code, res.Header().Get("Retry-After"), exec.executeCalls, tc.want)
			}
		})
	}
}

func TestCanonicalRetentionReleasesCompletedSourceBeforeResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int64
	}{
		{name: "below threshold", threshold: 2048},
		{name: "declined replay", threshold: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := newCandidateCaptureSpec(&candidateGatesExec{}, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{
				Enabled: true, ThresholdBytes: tc.threshold, MemorySpoolBytes: 4096,
			}, nil)
			spec.DecodeAdmission = decodeqos.New(1, 4096)
			var source weak.Pointer[largebody.CompletedSource]
			spec.OnCandidateCapture = func(_ *http.Request, res frontendpipe.CandidateCaptureResult) {
				if res.Completed == nil || res.Completed.HasSpilled() {
					t.Fatal("expected an in-memory completed source")
				}
				source = weak.Make(res.Completed)
			}
			write := spec.WriteNonStream
			spec.WriteNonStream = func(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, stream aipapi.EventStream, opts struct{}) error {
				runtime.GC()
				if source.Value() != nil {
					t.Error("completed spool source is still reachable while writing the canonical response")
				}
				return write(ctx, w, call, stream, opts)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(buildJSONPayload(1024)))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = -1
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200", res.Code)
			}
		})
	}
}

func TestCanonicalRetentionChunkedBodyFitsBesideExistingCharge(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "fits scratch buffer", body: []byte("{}")},
		{name: "requires retained backing", body: buildJSONPayload(5 << 10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := decodeqos.New(2, 8<<10)
			release, ok, err := limiter.TryRetain(t.Context(), 1<<10)
			if err != nil || !ok {
				t.Fatalf("reserve test bytes: ok=%t err=%v", ok, err)
			}
			defer release()

			exec := &candidateGatesExec{}
			spec := newCandidateCaptureSpec(exec, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{}, nil)
			spec.DecodeAdmission = limiter
			spec.MaxRequestBodyBytes = 8 << 10
			req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(tc.body))
			req.ContentLength = -1
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusOK || exec.executeCalls != 1 {
				t.Fatalf("status=%d execute calls=%d, want 200 and one execution", res.Code, exec.executeCalls)
			}
		})
	}
}

type releaseOnSecondRead struct {
	*bytes.Reader
	release func()
	reads   int
}

func (r *releaseOnSecondRead) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 2 {
		r.release()
	}
	return r.Reader.Read(p)
}

func TestCanonicalRetentionKnownLengthAdmissionDoesNotReadPastPartialReservation(t *testing.T) {
	body := buildJSONPayload(8192)
	limit := int64(len(body))
	limiter := decodeqos.New(2, limit)
	release, ok, err := limiter.TryRetain(t.Context(), 1)
	if err != nil || !ok {
		t.Fatalf("reserve test byte: ok=%t err=%v", ok, err)
	}
	defer release()

	exec := &candidateGatesExec{}
	spec := newCandidateCaptureSpec(exec, &trackingCandidateProfile{}, frontendpipe.LargePayloadConfig{}, nil)
	spec.DecodeAdmission = limiter
	spec.MaxRequestBodyBytes = limit
	reader := &releaseOnSecondRead{Reader: bytes.NewReader(body), release: release}
	req := httptest.NewRequest(http.MethodPost, "/v1/create", reader)
	req.ContentLength = limit
	res := httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, res, req)
	if res.Code != http.StatusTooManyRequests || res.Header().Get("Retry-After") != "1" || reader.reads > 1 || exec.executeCalls != 0 {
		t.Fatalf("status=%d retry=%q reads=%d execute calls=%d, want admission rejection before reading past the first chunk",
			res.Code, res.Header().Get("Retry-After"), reader.reads, exec.executeCalls)
	}

	release()
	req = httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(body))
	res = httptest.NewRecorder()
	frontendpipe.ServeHTTP(&spec, res, req)
	if res.Code != http.StatusOK || exec.executeCalls != 1 {
		t.Fatalf("retry status=%d execute calls=%d, want 200 and one execution", res.Code, exec.executeCalls)
	}
}

func TestCanonicalRetentionDeclaredOversizePrecedesAdmission(t *testing.T) {
	ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  frontendpipe.LargePayloadConfig
	}{
		{name: "canonical"},
		{name: "spool fallback", cfg: frontendpipe.LargePayloadConfig{
			Enabled: true, ThresholdBytes: 1, SpoolLedger: ledger,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := decodeqos.New(2, 8192)
			release, ok, err := limiter.TryRetain(t.Context(), 8192)
			if err != nil || !ok {
				t.Fatalf("reserve test budget: ok=%t err=%v", ok, err)
			}
			defer release()

			exec := &candidateGatesExec{}
			spec := newCandidateCaptureSpec(exec, &trackingCandidateProfile{}, tc.cfg, nil)
			spec.DecodeAdmission = limiter
			spec.MaxRequestBodyBytes = 8192
			body := &readTrackingReader{r: bytes.NewReader(buildJSONPayload(12 << 10))}
			req := httptest.NewRequest(http.MethodPost, "/v1/create", body)
			req.ContentLength = 12 << 10
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusRequestEntityTooLarge || res.Header().Get("Retry-After") != "" || body.readCalls.Load() != 0 || exec.executeCalls != 0 {
				t.Fatalf("status=%d retry=%q reads=%d execute calls=%d, want 413 before reading the body",
					res.Code, res.Header().Get("Retry-After"), body.readCalls.Load(), exec.executeCalls)
			}
		})
	}
}

type closeObservingReader struct {
	*errReader
	onClose func()
}

func (r *closeObservingReader) Close() error {
	r.onClose()
	return nil
}

func TestCanonicalRetentionFailedReadReleasesBudgetBeforeBodyClose(t *testing.T) {
	ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  frontendpipe.LargePayloadConfig
	}{
		{name: "canonical"},
		{name: "spool fallback", cfg: frontendpipe.LargePayloadConfig{
			Enabled: true, ThresholdBytes: 1, SpoolLedger: ledger,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const budget = 8 << 10
			limiter := decodeqos.New(2, budget)
			spec := newCandidateCaptureSpec(&candidateGatesExec{}, &trackingCandidateProfile{}, tc.cfg, nil)
			spec.DecodeAdmission = limiter
			spec.MaxRequestBodyBytes = budget
			closed := false
			body := &closeObservingReader{
				errReader: &errReader{data: make([]byte, 4097), errAt: 4097, errVal: errors.New("read failed")},
				onClose: func() {
					closed = true
					release, ok, err := limiter.TryRetain(t.Context(), budget)
					if !ok || err != nil {
						t.Errorf("full budget unavailable during body close: ok=%t err=%v", ok, err)
						return
					}
					release()
				},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/create", body)
			req.ContentLength = budget
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			frontendpipe.ServeHTTP(&spec, res, req)
			if res.Code != http.StatusBadRequest || !closed || body.read != 4097 {
				t.Fatalf("status=%d closed=%t read=%d, want 400 and a closed reader after the partial read", res.Code, closed, body.read)
			}
		})
	}
}
