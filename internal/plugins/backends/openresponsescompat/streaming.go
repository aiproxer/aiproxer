package openresponsescompat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/streampeek"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/transporterr"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// The first-event peek stays inside the credential attempt so a key switch
// ends the failed attempt before starting the next.
func openStreamingAttempt(id string, spec BackendSpec, req *http.Request, body *streamjson.EncodedBody, maxPending int) (aipapi.ManagedEventStream, error) {
	// The body is read until the upstream terminates the stream, so this
	// attempt must not inherit the whole-body Client.Timeout. The view
	// shares the exact transport; the shared spec client keeps its timeout
	// for the non-streaming create and compaction calls.
	resp, err := body.Send(req, httpclient.StreamingClient(spec.HTTPClient).Do)
	resp, err = checkStreamingResponse(resp, err)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}

	es := newSSEStream(id, resp.Body, spec.ResponseLimits, maxPending)
	streamReady := false
	defer func() {
		if !streamReady {
			_ = es.Close()
		}
	}()
	ev, err := es.Recv(req.Context())
	if err != nil {
		cerr := es.Close()
		if errors.Is(err, io.EOF) {
			err = fmt.Errorf("%s: %w: SSE stream produced no canonical events", id, ErrMalformedResponse)
		}
		return nil, errors.Join(classifyStreamOpenError(err), cerr)
	}
	if ev.Kind == aipapi.EventError {
		_ = es.Close()
		cause := errors.Join(
			aipapi.NewStreamError(ev.ErrorCode, ev.ErrorMessage),
			fmt.Errorf("%s: %w: upstream returned an error before output", id, ErrMalformedResponse),
		)
		return nil, aipapi.RecoverablePreOutputError(cause)
	}
	streamReady = true
	return streampeek.NewManagedPrependFirst(ev, es), nil
}

// classifyStreamOpenError marks a stream-open failure retryable so core can
// fail over before commitment. Context cancellation/deadline is never retried.
func classifyStreamOpenError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if aipapi.IsRecoverablePreOutput(err) {
		return err
	}
	return aipapi.RecoverablePreOutputError(err)
}

func checkStreamingResponse(resp *http.Response, err error) (*http.Response, error) {
	if err != nil {
		safeErr := sanitizeHTTPTransportError(err)
		if transporterr.IsRetryable(safeErr) {
			return nil, aipapi.RecoverablePreOutputError(fmt.Errorf("openresponsescompat: create request: %w", safeErr))
		}
		return nil, fmt.Errorf("openresponsescompat: create request failed: %w", safeErr)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = readHTTPBodyLimited(resp.Body, maxErrorSnippetBytes)
		return nil, classifyHTTPStatus(resp.StatusCode, resp.Header)
	}
	if !isEventStreamContentType(resp.Header.Get("Content-Type")) {
		_, _ = readHTTPBodyLimited(resp.Body, maxErrorSnippetBytes)
		// A wrong content-type is a protocol failure before any output was
		// committed, so core may fail over to another candidate.
		return nil, aipapi.RecoverablePreOutputError(fmt.Errorf("%s: %w: unexpected content-type %q for SSE response", ID, ErrMalformedResponse, resp.Header.Get("Content-Type")))
	}
	return resp, nil
}

func isEventStreamContentType(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return strings.EqualFold(mt, "text/event-stream")
}
