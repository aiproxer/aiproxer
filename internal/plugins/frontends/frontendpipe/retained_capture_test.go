package frontendpipe_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk"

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
			spec := retentionSpec(&retentionExecutor{})
			spec.DecodeAdmission = limiter
			spec.TrafficPorts.Raw = retained
			if tc.copy {
				spec.TrafficPorts.Raw = httpcontract.CopyingRawCapture(copied)
			}
			// Retained bytes uncharge when the Guard releases the decode slot
			// (before AfterDecode) on both legs: proven binds raw.close into
			// the same bytes-first slot as the legacy TryRetain release, so a
			// woken waiter sees the freed budget (M1 fix, #3126 review).
			spec.AfterDecode = func(ctx context.Context, _ *frontendpipe.Decoded) error {
				release, ok, err := limiter.TryAcquire(ctx, budget)
				if release != nil {
					release()
				}
				if err != nil || !ok {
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
			exec := &retentionExecutor{}
			spec := retentionSpec(exec)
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

			exec := &retentionExecutor{}
			spec := retentionSpec(exec)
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

	exec := &retentionExecutor{}
	spec := retentionSpec(exec)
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
	limiter := decodeqos.New(2, 8192)
	release, ok, err := limiter.TryRetain(t.Context(), 8192)
	if err != nil || !ok {
		t.Fatalf("reserve test budget: ok=%t err=%v", ok, err)
	}
	defer release()

	exec := &retentionExecutor{}
	spec := retentionSpec(exec)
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
	const budget = 8 << 10
	limiter := decodeqos.New(2, budget)
	spec := retentionSpec(&retentionExecutor{})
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
}

func buildJSONPayload(size int) []byte {
	return []byte(`{"model":"gpt-4o","input":"` + strings.Repeat("x", size) + `"}`)
}

type retentionExecutor struct{ executeCalls int }

func (e *retentionExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	e.executeCalls++
	return aipapi.NewFixedEventStream(nil), nil
}
func (*retentionExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }
func (*retentionExecutor) WallClock() func() time.Time                                { return nil }

func retentionSpec(exec aipsdk.ExecutorView) frontendpipe.Spec[struct{}] {
	return frontendpipe.Spec[struct{}]{
		Config: frontendpipe.Config{Exec: exec},
		Wire:   frontendpipe.OpenAIWire{},
		MatchPath: func(path string) (frontendpipe.PathMatch, bool) {
			return frontendpipe.PathMatch{}, path == "/v1/create"
		},
		Decode: func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			return &frontendpipe.Decoded{Stream: true, Call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "input"}}}}}}, nil
		},
		BuildEncodeOpts: func(*frontendpipe.Decoded) struct{} { return struct{}{} },
		WriteStream: func(_ context.Context, w http.ResponseWriter, _ *aipapi.Call, _ aipapi.EventStream, _ struct{}) error {
			_, err := io.WriteString(w, "stream-canonical-ok")
			return err
		},
	}
}

type readTrackingReader struct {
	r         io.Reader
	readCalls atomic.Int32
}

func (r *readTrackingReader) Read(p []byte) (int, error) { r.readCalls.Add(1); return r.r.Read(p) }

type errReader struct {
	data   []byte
	errAt  int
	errVal error
	read   int
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.read >= r.errAt {
		return 0, r.errVal
	}
	n := copy(p, r.data[r.read:r.errAt])
	r.read += n
	return n, nil
}
