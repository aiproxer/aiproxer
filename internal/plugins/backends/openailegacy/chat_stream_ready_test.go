package openailegacy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

const (
	readyFrame1 = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"one\"}}]}\n\n"
	readyFrame2 = "data: {\"choices\":[{\"delta\":{\"content\":\"two\"}}]}\n\n"
)

// Claim: the lean source reports a buffered complete frame as ready without
// another read, and a partial frame as not ready.
// Mutant: readiness reads ahead (syscall on the peek path) or reports a
// partial frame ready (first Recv would block mid-batch) -> FAIL.
func TestLeanSSESource_frameReadyReportsOnlyCompleteBufferedFrames(t *testing.T) {
	t.Parallel()

	src := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+readyFrame2+"data: [DONE]\n\n")), nil)
	require.False(t, src.frameReady(), "nothing read yet: buffer empty, peek must not read")
	data, _, ok, err := src.nextFrame()
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, string(data), "one")
	require.True(t, src.frameReady(), "second complete frame already buffered")
	data, _, ok, err = src.nextFrame()
	require.NoError(t, err)
	require.True(t, ok)
	require.Contains(t, string(data), "two")
	require.True(t, src.frameReady(), "[DONE] frame buffered counts as ready (terminal follows)")

	partial := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+"data: {\"choices\":[{\"delta\":{\"content\":\"cut")), nil)
	_, _, ok, err = partial.nextFrame()
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, partial.frameReady(), "partial trailing frame must not report ready")
}

// Claim: chatStream reports ready exactly when the next canonical event can
// be produced without reading the body again (pending queue front or a
// complete buffered frame), and never before the first read primes the
// buffer.
// Mutant: peek consumes an event or reads the body -> FAIL (sequence drift).
// Claim: a line crossing maxLeanLineBytes in its final fragment is
// rejected whether the line ends at a newline or at EOF.
// Mutant: the length check runs only on ErrBufferFull fragments, so a
// terminated oversized line (newline or EOF branch) is delivered whole
// -> FAIL.
func TestLeanSSESource_readLineRejectsOversizedTerminatedLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		suffix string
	}{
		{name: "newline terminated", suffix: "\n\n"},
		{name: "eof terminated", suffix: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			line := "data: " + strings.Repeat("a", maxLeanLineBytes+100) + tc.suffix
			src := newLeanSSESource(io.NopCloser(strings.NewReader(line)), nil)
			_, _, ok, err := src.nextFrame()
			require.False(t, ok)
			require.ErrorIs(t, err, bufio.ErrTooLong, "oversized line must fail with ErrTooLong")
		})
	}
}

// recvUntilDelta drains pending events until the named text delta is
// delivered, leaving the pending queue empty.
// cappedLineReader yields exactly remaining non-newline bytes, then reports
// exhausted on any further read (proving the reader did not read past the cap).
type cappedLineReader struct {
	remaining  int
	exhausted  error
	extraReads int
}

func (r *cappedLineReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		r.extraReads++
		return 0, r.exhausted
	}
	n := min(len(p), r.remaining)
	for i := range p[:n] {
		p[i] = 'a'
	}
	r.remaining -= n
	return n, nil
}

// Claim: an unterminated line at exactly maxLeanLineBytes fails with ErrTooLong
// without issuing another read; the old scanner rejected at the cap immediately,
// whereas a > check lets the reader block waiting for a newline or EOF.
// Mutant: the ErrBufferFull check uses > instead of >= -> the reader is called
// again at the cap and an open-ended stream blocks (or surfaces its next error)
// instead of ErrTooLong -> FAIL.
func TestLeanSSESource_readLineRejectsUnterminatedLineAtLimit(t *testing.T) {
	t.Parallel()
	errPastCap := errors.New("reader read past the cap")
	reader := &cappedLineReader{remaining: maxLeanLineBytes, exhausted: errPastCap}
	src := newLeanSSESource(io.NopCloser(reader), nil)
	_, _, ok, err := src.nextFrame()
	require.False(t, ok)
	require.ErrorIs(t, err, bufio.ErrTooLong, "unterminated line at the cap must fail with ErrTooLong")
	require.Zero(t, reader.extraReads, "must reject at the cap without another read")
}

func recvUntilDelta(t *testing.T, es interface {
	Recv(context.Context) (aipapi.Event, error)
}, want string,
) {
	t.Helper()
	ctx := context.Background()
	for range 16 {
		ev, err := es.Recv(ctx)
		require.NoError(t, err)
		if ev.Kind == aipapi.EventTextDelta && ev.Delta == want {
			return
		}
	}
	t.Fatalf("delta %q never delivered", want)
}

// Claim: while a custom-tool projection is active, a buffered wire frame
// is not a deliverable-event guarantee (the projection may hold the
// frame's events), so the peek reports false; pending events still peek
// true because Recv returns them directly.
// Mutant: frameReady alone drives chatStream.EventReady -> the following
// Recv consumes buffered frames into the projection and blocks on the
// network mid-batch -> FAIL.
func TestChatStream_EventReadyFalseWhileCustomToolsActive(t *testing.T) {
	t.Parallel()
	src := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+readyFrame2)), nil)
	es := newChatStream(src, 16, map[string]struct{}{"custom": {}}, false)
	ready, ok := es.(interface{ EventReady(context.Context) bool })
	require.True(t, ok)
	ctx := context.Background()
	recvUntilDelta(t, es, "one")
	require.False(t, ready.EventReady(ctx), "custom-tool projection active: buffered frame may yield no deliverable event")
}

// Claim: a buffered complete frame that yields zero canonical events
// (empty delta, already past the started events) does not report ready.
// Mutant: readiness keyed on wire-frame completeness alone -> the
// following Recv consumes the empty frame and blocks on the body while
// the pump holds the batch unflushed -> FAIL.
func TestChatStream_EventReadyFalseForBufferedZeroEventFrame(t *testing.T) {
	t.Parallel()
	zeroFrame := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":null}]}\n\n"
	src := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+zeroFrame+readyFrame2)), nil)
	es := newChatStream(src, 16, nil, false)
	ready, ok := es.(interface{ EventReady(context.Context) bool })
	require.True(t, ok)
	ctx := context.Background()
	recvUntilDelta(t, es, "one")
	require.False(t, ready.EventReady(ctx), "buffered zero-event frame must not report ready")
	// Sequence is preserved: the zero-event frame is skipped by Recv and
	// the following text delta is still delivered.
	recvUntilDelta(t, es, "two")
}

func TestChatStream_EventReadyNeverConsumesOrReads(t *testing.T) {
	t.Parallel()
	src := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+readyFrame2+"data: [DONE]\n\n")), nil)
	es := newChatStream(src, 16, nil, false)
	ready, ok := es.(interface{ EventReady(context.Context) bool })
	require.True(t, ok, "chatStream must implement the ready peek")
	ctx := context.Background()
	require.False(t, ready.EventReady(ctx), "peek before any read must not read the body")

	var texts []string
	var finished bool
	for i := 0; i < 16 && !finished; i++ {
		ev, err := es.Recv(ctx)
		require.NoError(t, err)
		if ev.Kind == aipapi.EventTextDelta {
			texts = append(texts, ev.Delta)
			if len(texts) == 1 {
				require.True(t, ready.EventReady(ctx), "second frame buffered after first delta")
			}
		}
		if ev.Kind == aipapi.EventResponseFinished {
			finished = true
		}
	}
	require.True(t, finished)
	require.Equal(t, []string{"one", "two"}, texts, "peek must not consume or reorder events")
	require.False(t, ready.EventReady(ctx), "no readiness after terminal emitted")
}

// Claim: a buffered [DONE] frame is not a safe batch-drain guarantee.
// Consuming it inside Recv calls the body's Close synchronously before the
// terminal event returns; a blocking Close would otherwise hold already
// written batch bytes unflushed behind the suppressed batch seam.
// Mutant: EventReady accepts buffered [DONE] -> the pump drains into Recv,
// which blocks in Close while the preceding text delta remains unflushed -> FAIL.
func TestChatStream_EventReadyFalseForBufferedDone(t *testing.T) {
	t.Parallel()
	src := newLeanSSESource(io.NopCloser(strings.NewReader(readyFrame1+readyFrame2+"data: [DONE]\n\n")), nil)
	es := newChatStream(src, 16, nil, false)
	ready, ok := es.(interface{ EventReady(context.Context) bool })
	require.True(t, ok)
	ctx := context.Background()
	recvUntilDelta(t, es, "one")
	require.True(t, ready.EventReady(ctx), "next buffered plain text frame is ready")
	recvUntilDelta(t, es, "two")
	require.False(t, ready.EventReady(ctx), "buffered [DONE] closes the body and must not be pre-drained")

	finished := false
	for range 8 {
		ev, err := es.Recv(ctx)
		require.NoError(t, err)
		if ev.Kind == aipapi.EventResponseFinished {
			finished = true
			break
		}
	}
	require.True(t, finished, "terminal event must still be delivered after refusing readiness")
}
