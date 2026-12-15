package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// fillerReader generates count copies of byte b without materializing them.
type fillerReader struct {
	remaining int64
	b         byte
}

func (r *fillerReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	for i := range p {
		p[i] = r.b
	}
	r.remaining -= int64(len(p))
	return len(p), nil
}

// countingReadCloser counts bytes actually consumed by the client.
type countingReadCloser struct {
	io.Reader
	consumed atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.consumed.Add(int64(n))
	return n, err
}

func (c *countingReadCloser) Close() error { return nil }

// tripwireBody serves prefix, then filler generated on the fly, then suffix.
func tripwireBody(prefix, suffix string, filler int64, fill byte) *countingReadCloser {
	r := io.MultiReader(
		strings.NewReader(prefix),
		&fillerReader{remaining: filler, b: fill},
		strings.NewReader(suffix),
	)
	return &countingReadCloser{Reader: r}
}

// oversizeUnaryClient returns a client whose transport serves one oversized
// unary response body (cap + 1 MiB offered) and the counting body itself, so
// tests can prove the client stops reading at the cap instead of consuming
// the whole offered body.
func oversizeUnaryClient(prefix string) (*Client, *countingReadCloser) {
	body := tripwireBody(prefix, "", maxUnaryResponseBytes+(1<<20)-int64(len(prefix)), 'a')
	hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
	})}
	cl := &Client{Config: Config{AIGatewayURL: "http://gateway.test"}, DirectAccessManager: streamingTimeoutDA{}, HTTPClient: hc}
	return cl, body
}

func requireBoundedRead(t *testing.T, body *countingReadCloser) {
	t.Helper()
	if got := body.consumed.Load(); got > maxUnaryResponseBytes+1 {
		t.Fatalf("response body bytes consumed = %d, want <= %d (bounded read)", got, maxUnaryResponseBytes+1)
	}
}

func TestExecuteAnthropic_OversizeUnaryResponse_ReturnsExceedsError(t *testing.T) {
	t.Parallel()
	cl, body := oversizeUnaryClient(`{"id":"msg-1","content":[{"type":"text","text":"`)
	inv := backendplugin.Invocation{DeliveryMode: string(aipapi.DeliveryModeNonStreaming)}
	_, err := cl.Execute(context.Background(), inv, streamingTimeoutCall(), ModelHaiku45)
	if err == nil || !strings.Contains(err.Error(), "response exceeds 8388608 bytes") {
		t.Fatalf("oversize anthropic unary response: err=%v, want exceeds error", err)
	}
	requireBoundedRead(t, body)
}

func TestExecuteOpenAI_OversizeUnaryResponse_ReturnsExceedsError(t *testing.T) {
	t.Parallel()
	cl, body := oversizeUnaryClient(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"`)
	inv := backendplugin.Invocation{DeliveryMode: string(aipapi.DeliveryModeNonStreaming)}
	_, err := cl.Execute(context.Background(), inv, streamingTimeoutCall(), "gpt-oversize-test")
	if err == nil || !strings.Contains(err.Error(), "response exceeds 8388608 bytes") {
		t.Fatalf("oversize openai unary response: err=%v, want exceeds error", err)
	}
	requireBoundedRead(t, body)
}
