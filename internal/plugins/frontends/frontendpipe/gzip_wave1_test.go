package frontendpipe_test

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
)

// Task 18.1: Prove wave-1 gzip always bypasses candidate capture/profile.
// - Existing decoded-limit/error behavior unchanged.
// - Compressed Content-Length never used as decoded threshold/reservation fact.
// - Requirements: 2, 11; Design: section 14 (Gzip).

func TestGzipDecodedLimitAndReadErrors(t *testing.T) {
	t.Parallel()

	t.Run("decompression bomb exceeding MaxRequestBodyBytes returns 413", func(t *testing.T) {
		t.Parallel()
		exec := &retentionExecutor{}

		// Set tight limit: 500 bytes.
		spec := retentionSpec(exec)
		spec.MaxRequestBodyBytes = 500

		// 2000 bytes decompressed > 500 byte limit, but compresses to ~50 bytes.
		largePayload := bytes.Repeat([]byte("x"), 2000)
		compressed := gzipCompressBytes(t, largePayload)

		req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(compressed))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		frontendpipe.ServeHTTP(&spec, rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 RequestEntityTooLarge. Body: %s", rec.Code, rec.Body.String())
		}
		if exec.executeCalls != 0 {
			t.Fatalf("executeCalls = %d, want 0 on 413", exec.executeCalls)
		}
	})

	t.Run("corrupted gzip stream returns 400 read failed", func(t *testing.T) {
		t.Parallel()
		exec := &retentionExecutor{}

		spec := retentionSpec(exec)
		spec.MaxRequestBodyBytes = 10 << 20

		// Malformed gzip payload (random bytes instead of gzip header)
		corrupt := []byte("this is definitely not a valid gzip stream")

		req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(corrupt))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		frontendpipe.ServeHTTP(&spec, rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 BadRequest. Body: %s", rec.Code, rec.Body.String())
		}
		if exec.executeCalls != 0 {
			t.Fatalf("executeCalls = %d, want 0 on corrupt gzip", exec.executeCalls)
		}
	})

	t.Run("invalid JSON after decompression returns 400 invalid JSON", func(t *testing.T) {
		t.Parallel()
		exec := &retentionExecutor{}

		spec := retentionSpec(exec)
		spec.MaxRequestBodyBytes = 10 << 20

		// Valid gzip containing invalid JSON
		notJSON := []byte(`{this is not valid json`)
		compressed := gzipCompressBytes(t, notJSON)

		req := httptest.NewRequest(http.MethodPost, "/v1/create", bytes.NewReader(compressed))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")

		rec := httptest.NewRecorder()
		frontendpipe.ServeHTTP(&spec, rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 BadRequest. Body: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "invalid request JSON") {
			t.Fatalf("body = %s, want 'invalid request JSON'", rec.Body.String())
		}
		if exec.executeCalls != 0 {
			t.Fatalf("executeCalls = %d, want 0 on invalid JSON", exec.executeCalls)
		}
	})
}

func gzipCompressBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}
