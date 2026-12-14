package geminigenerate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSpilledPromptReleasedWhileGeminiStreamIsOpen(t *testing.T) {
	const promptSize = 8 << 20
	blob, _ := blobfixture.New(t, strings.Repeat("x", promptSize))
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", major), func(t *testing.T) {
			finish := make(chan struct{})
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n, err := io.Copy(io.Discard, r.Body)
				if err != nil || n < promptSize || n != r.ContentLength || r.ProtoMajor != major {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if _, err := io.WriteString(w, credentialRotationSuccessSSE); err != nil {
					return
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}
				select {
				case <-finish:
				case <-r.Context().Done():
				}
			}))
			if major == 2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			defer srv.Close()
			defer close(finish)
			be := NewBackend(Config{BaseURL: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			before := liveHeapBytes()
			stream, err := be.Open(ctx, call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			live := liveHeapBytes() - before
			t.Logf("live heap delta after dispatch: %d bytes", live)
			if live >= promptSize/4 {
				t.Fatalf("active Gemini stream retains %d extra heap bytes for an %d-byte spilled prompt", live, promptSize)
			}
		})
	}
}

func liveHeapBytes() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}
