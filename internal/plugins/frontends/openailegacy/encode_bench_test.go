package openailegacy

import (
	"context"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// benchTokenStream yields n text deltas then one response_finished (no further events).
type benchTokenStream struct {
	n    int
	i    int
	text string
}

func (s *benchTokenStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	if s.i < s.n {
		s.i++
		text := s.text
		if text == "" {
			text = "x"
		}
		return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: text}, nil
	}
	if s.i == s.n {
		s.i++
		return aipapi.Event{Kind: aipapi.EventResponseFinished}, nil
	}
	return aipapi.Event{}, io.EOF
}

func (s *benchTokenStream) Close() error { return nil }

func BenchmarkWriteStreamSSE_textDeltas(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{CompletionID: "chatcmpl_bench", CreatedAt: 1}
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchTokenStream{n: n}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWriteStreamSSE_textDeltas40B measures the #2555 typical delta:
// ~40 bytes of text per event through the real SSE write+flush path.
func BenchmarkWriteStreamSSE_textDeltas40B(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{CompletionID: "chatcmpl_bench40", CreatedAt: 1}
	text := "0123456789abcdefghijklmnopqrstuvwxyzABCD" // exactly 40 bytes
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchTokenStream{n: n, text: text}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}
