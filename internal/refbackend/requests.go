package refbackend

import (
	"bytes"
	"net/http"
	"strings"
	"sync"
)

// Request is a captured wire request. Use synthetic values in request bodies.
type Request struct {
	Body   []byte
	Header http.Header
}

// Recorder keeps per-server request snapshots in capture order.
type Recorder struct {
	mu       sync.Mutex
	requests []Request
}

// Record captures an authorized request before validation and response dispatch.
func (r *Recorder) Record(header http.Header, body []byte) {
	header = header.Clone()
	for name := range header {
		switch strings.ToLower(name) {
		case "authorization", "proxy-authorization", "cookie", "x-api-key", "api-key", "x-goog-api-key", "x-amz-security-token":
			delete(header, name)
		}
	}
	request := Request{Body: bytes.Clone(body), Header: header}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, request)
}

// Requests returns independent copies of all captured requests in order.
func (r *Recorder) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	requests := make([]Request, len(r.requests))
	for i, request := range r.requests {
		requests[i] = Request{Body: bytes.Clone(request.Body), Header: request.Header.Clone()}
	}
	return requests
}
