package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const boundedTestOrigin = "http://replicate.test"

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

// oversizeTripwire offers cap + 1 MiB of body starting with prefix.
func oversizeTripwire(prefix string) *countingReadCloser {
	return tripwireBody(prefix, "", maxPredictionResponseBytes+(1<<20)-int64(len(prefix)), 'a')
}

func jsonResponse(req *http.Request, status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: body, Request: req}
}

func boundedClient(rt http.RoundTripper) *Client {
	cfg := Config{APIOrigin: boundedTestOrigin, Model: "owner/name", Version: "v1", PollIntervalRaw: "1ms"}
	return &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: &http.Client{Transport: rt}}
}

func boundedNonStreamingCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenAIChatCompletions,
			DeliveryMode:  aipapi.DeliveryModeNonStreaming,
			TransportMode: aipapi.TransportModeNonStreaming,
		},
	}
}

// Claim: an oversize but accepted create response (a running prediction
// whose cancel handle appears before the oversized field) fails closed
// with the exceeds error, polls nothing, cancels the prediction it
// created instead of abandoning it to run (and bill) unattended, and
// stops reading the body at the cap (source: every post-create failure
// path in Open cancels via cancelPrediction; mutant: returning the
// exceeds error before the prediction/cancel URL is extracted abandons
// the prediction).
func TestOpen_CreateOversizeProcessingPrediction_CancelsAndReturnsExceedsError(t *testing.T) {
	t.Parallel()
	var polls, cancels atomic.Int32
	prefix := `{"id":"p1","status":"processing","urls":{"get":"` + boundedTestOrigin + `/v1/predictions/p1","cancel":"` + boundedTestOrigin + `/v1/predictions/p1/cancel"},"output":"`
	createBody := oversizeTripwire(prefix)
	cl := boundedClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v1/models/owner/name/predictions":
			return jsonResponse(req, http.StatusCreated, createBody), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v1/predictions/p1":
			polls.Add(1)
			return jsonResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{"id":"p1","status":"processing"}`))), nil
		case req.Method == http.MethodPost && req.URL.Path == "/v1/predictions/p1/cancel":
			cancels.Add(1)
			return jsonResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
		default:
			return jsonResponse(req, http.StatusNotFound, io.NopCloser(strings.NewReader(`{}`))), nil
		}
	}))

	_, err := cl.Open(context.Background(), boundedNonStreamingCall(), "owner/name")
	if err == nil || !strings.Contains(err.Error(), "response exceeds 8388608 bytes") {
		t.Fatalf("oversize create prediction response: err=%v, want exceeds error", err)
	}
	if got := polls.Load(); got != 0 {
		t.Fatalf("poll requests after oversize create = %d, want 0", got)
	}
	if got := cancels.Load(); got != 1 {
		t.Fatalf("cancelPrediction calls after oversize create = %d, want 1", got)
	}
	if got := createBody.consumed.Load(); got > maxPredictionResponseBytes+1 {
		t.Fatalf("create body bytes consumed = %d, want <= %d (bounded read)", got, maxPredictionResponseBytes+1)
	}
}

// Claim: an oversize non-2xx create response surfaces the typed *HTTPError
// (status + Retry-After classification), not the generic exceeds error,
// and reads no more than the cap (source: HTTPError is the quota/retry
// classification contract; mutant: oversize check ordered before the
// status check).
func TestOpen_CreateOversize503_ReturnsHTTPErrorNotExceeds(t *testing.T) {
	t.Parallel()
	createBody := oversizeTripwire(`{"error":"`)
	cl := boundedClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := jsonResponse(req, http.StatusServiceUnavailable, createBody)
		resp.Header.Set("Retry-After", "7")
		return resp, nil
	}))

	_, err := cl.Open(context.Background(), boundedNonStreamingCall(), "owner/name")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("oversize 503 create: err=%v, want *HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusServiceUnavailable || httpErr.RetryAfter != "7" {
		t.Fatalf("oversize 503 create: HTTPError=%+v, want status 503 + Retry-After 7", httpErr)
	}
	if got := createBody.consumed.Load(); got > maxPredictionResponseBytes+1 {
		t.Fatalf("create body bytes consumed = %d, want <= %d (bounded read)", got, maxPredictionResponseBytes+1)
	}
}

func processingCreateResponse(req *http.Request) *http.Response {
	return jsonResponse(req, http.StatusCreated, io.NopCloser(strings.NewReader(
		`{"id":"p1","status":"processing","urls":{"get":"`+boundedTestOrigin+`/v1/predictions/p1","cancel":"`+boundedTestOrigin+`/v1/predictions/p1/cancel"}}`)))
}

// Claim: an oversize non-2xx poll response surfaces *HTTPError AND still
// cancels the prediction, reading no more than the cap (source: status
// classification + cancel-on-terminal-failure contract; mutant: oversize
// check before status check returns exceeds without classification).
func TestOpen_PollOversize503_ReturnsHTTPErrorAndCancels(t *testing.T) {
	t.Parallel()
	var cancels atomic.Int32
	pollBody := oversizeTripwire(`{"error":"`)
	cl := boundedClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v1/models/owner/name/predictions":
			return processingCreateResponse(req), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v1/predictions/p1":
			resp := jsonResponse(req, http.StatusServiceUnavailable, pollBody)
			resp.Header.Set("Retry-After", "3")
			return resp, nil
		case req.Method == http.MethodPost && req.URL.Path == "/v1/predictions/p1/cancel":
			cancels.Add(1)
			return jsonResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
		default:
			return jsonResponse(req, http.StatusNotFound, io.NopCloser(strings.NewReader(`{}`))), nil
		}
	}))

	_, err := cl.Open(context.Background(), boundedNonStreamingCall(), "owner/name")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("oversize 503 poll: err=%v, want *HTTPError", err)
	}
	if httpErr.StatusCode != http.StatusServiceUnavailable || httpErr.RetryAfter != "3" {
		t.Fatalf("oversize 503 poll: HTTPError=%+v, want status 503 + Retry-After 3", httpErr)
	}
	if got := cancels.Load(); got != 1 {
		t.Fatalf("cancelPrediction calls = %d, want 1", got)
	}
	if got := pollBody.consumed.Load(); got > maxPredictionResponseBytes+1 {
		t.Fatalf("poll body bytes consumed = %d, want <= %d (bounded read)", got, maxPredictionResponseBytes+1)
	}
}

// Claim: the oversize-create cancel handle extraction prefers urls.cancel
// (resolved against the origin), falls back to a URL built from id,
// keeps working when the prefix truncates mid-value after a handle, and
// yields no handle when truncation strikes first (source: the normal
// post-create extraction prefers urls.cancel then constructs from id;
// mutant: token scan that desyncs on nested objects or reads past the
// bounded prefix).
func TestPredictionCancelURLFromPrefix(t *testing.T) {
	t.Parallel()
	const origin = "http://replicate.test"
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "absolute cancel preferred over id",
			body: `{"id":"p1","urls":{"cancel":"http://replicate.test/custom/cancel"},"output":"` + strings.Repeat("a", 4096),
			want: "http://replicate.test/custom/cancel",
		},
		{
			name: "relative cancel resolved",
			body: `{"id":"p1","urls":{"cancel":"/v1/predictions/p1/cancel"},"output":"` + strings.Repeat("a", 4096),
			want: "http://replicate.test/v1/predictions/p1/cancel",
		},
		{
			name: "id only constructs cancel url",
			body: `{"id":"p1","status":"processing","output":"` + strings.Repeat("a", 4096),
			want: "http://replicate.test/v1/predictions/p1/cancel",
		},
		{
			name: "id after urls without cancel",
			body: `{"urls":{"get":"/v1/predictions/p1"},"id":"p1","output":"` + strings.Repeat("a", 4096),
			want: "http://replicate.test/v1/predictions/p1/cancel",
		},
		{
			name: "non-string cancel falls back to id",
			body: `{"urls":{"cancel":42},"id":"p1"}`,
			want: "http://replicate.test/v1/predictions/p1/cancel",
		},
		{
			name: "truncated before any handle",
			body: `{"output":"` + strings.Repeat("a", 4096),
			want: "",
		},
		{
			name: "non-object prefix",
			body: `["p1"]`,
			want: "",
		},
		{
			name: "garbage prefix",
			body: `not json`,
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := predictionCancelURLFromPrefix([]byte(tc.body), origin); got != tc.want {
				t.Fatalf("predictionCancelURLFromPrefix = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpen_PollOversizeResponse_CancelsPredictionAndReturnsExceedsError(t *testing.T) {
	t.Parallel()
	var cancels atomic.Int32
	pollBody := oversizeTripwire(`{"id":"p1","status":"succeeded","output":"`)
	cl := boundedClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v1/models/owner/name/predictions":
			return processingCreateResponse(req), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v1/predictions/p1":
			return jsonResponse(req, http.StatusOK, pollBody), nil
		case req.Method == http.MethodPost && req.URL.Path == "/v1/predictions/p1/cancel":
			cancels.Add(1)
			return jsonResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{}`))), nil
		default:
			return jsonResponse(req, http.StatusNotFound, io.NopCloser(strings.NewReader(`{}`))), nil
		}
	}))

	_, err := cl.Open(context.Background(), boundedNonStreamingCall(), "owner/name")
	if err == nil || !strings.Contains(err.Error(), "response exceeds 8388608 bytes") {
		t.Fatalf("oversize poll prediction response: err=%v, want exceeds error", err)
	}
	if got := cancels.Load(); got != 1 {
		t.Fatalf("cancelPrediction calls = %d, want 1", got)
	}
	if got := pollBody.consumed.Load(); got > maxPredictionResponseBytes+1 {
		t.Fatalf("poll body bytes consumed = %d, want <= %d (bounded read)", got, maxPredictionResponseBytes+1)
	}
}
