package anthropic

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type benchAnthropicTokenStream struct {
	n int
	i int
}

func (s *benchAnthropicTokenStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	if s.i < s.n {
		s.i++
		return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "x"}, nil
	}
	if s.i == s.n {
		s.i++
		return aipapi.Event{Kind: aipapi.EventResponseFinished}, nil
	}
	return aipapi.Event{}, io.EOF
}

func (s *benchAnthropicTokenStream) Close() error { return nil }

// benchAnthropicSignatureStream emits a thinking block whose signature
// arrives as many small deltas: the shape where per-chunk string
// concatenation goes quadratic once the signature bound allows MiBs.
type benchAnthropicSignatureStream struct {
	chunks int
	chunk  string
	i      int
}

func (s *benchAnthropicSignatureStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	switch {
	case s.i == 0:
		s.i++
		return aipapi.Event{Kind: aipapi.EventResponseStarted}, nil
	case s.i == 1:
		s.i++
		return aipapi.Event{Kind: aipapi.EventMessageStarted}, nil
	case s.i == 2:
		s.i++
		return aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "plan"}, nil
	case s.i < 3+s.chunks:
		s.i++
		return aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: s.chunk}, nil
	case s.i == 3+s.chunks:
		s.i++
		return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ans"}, nil
	case s.i == 4+s.chunks:
		s.i++
		return aipapi.Event{Kind: aipapi.EventResponseFinished}, nil
	}
	return aipapi.Event{}, io.EOF
}

func (s *benchAnthropicSignatureStream) Close() error { return nil }

func BenchmarkWriteStreamSSE_signatureDeltas(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{MessageID: "msg_sig_bench"}
	chunk := strings.Repeat("s", 64)
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchAnthropicSignatureStream{chunks: n, chunk: chunk}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteStreamSSE_textDeltas(b *testing.B) {
	const n = 256
	ctx := context.Background()
	call := &aipapi.Call{}
	opts := EncodeOptions{MessageID: "msg_bench"}
	b.ReportAllocs()
	for b.Loop() {
		rec := httptest.NewRecorder()
		es := &benchAnthropicTokenStream{n: n}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWriteStreamSSE_textDeltasRequestContext measures the same stream with the
// context a handler actually holds: one cancellable request context per streamed
// response, exactly as net/http supplies it. The stream wrapper observes that
// context on every event, so this is the shape in which per-event context
// bookkeeping is visible.
func BenchmarkWriteStreamSSE_textDeltasRequestContext(b *testing.B) {
	const n = 256
	call := &aipapi.Call{}
	opts := EncodeOptions{MessageID: "msg_bench"}
	b.ReportAllocs()
	for b.Loop() {
		ctx, cancel := context.WithCancel(context.Background())
		rec := httptest.NewRecorder()
		es := &benchAnthropicTokenStream{n: n}
		if err := WriteStreamSSE(ctx, rec, call, es, opts); err != nil {
			cancel()
			b.Fatal(err)
		}
		cancel()
	}
}
