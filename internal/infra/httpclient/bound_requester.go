package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/aiproxer/aiproxer/internal/infra/endpoint"
)

// BoundRequest describes an operation relative to a frozen API origin.
type BoundRequest struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   io.Reader
}

// BoundRequester sends only allowed operations to the frozen API origin.
type BoundRequester struct {
	client    *http.Client
	base      *url.URL
	allows    func(method, path string) bool
	transport *nativeBoundTransport
}

func NewBoundRequester(client *http.Client, origin endpoint.Descriptor, inject BoundAuthInjector, allows func(method, path string) bool, scopeHeaders ...string) (*BoundRequester, error) {
	return newBoundRequester(client, origin, inject, allows, false, scopeHeaders...)
}

// NewOpaqueBoundRequester permits the same checked opaque identifier grammar
// for the requester and transport, fixed before publication.
func NewOpaqueBoundRequester(client *http.Client, origin endpoint.Descriptor, inject BoundAuthInjector, allows func(method, path string) bool, scopeHeaders ...string) (*BoundRequester, error) {
	return newBoundRequester(client, origin, inject, allows, true, scopeHeaders...)
}

func newBoundRequester(client *http.Client, origin endpoint.Descriptor, inject BoundAuthInjector, allows func(method, path string) bool, opaqueLabels bool, scopeHeaders ...string) (*BoundRequester, error) {
	if allows == nil {
		return nil, ErrBoundBindingUnproven
	}
	bound, base, err := NewBoundClient(client, origin, inject, scopeHeaders...)
	if err != nil {
		return nil, err
	}
	transport, ok := bound.Transport.(*nativeBoundTransport)
	if !ok {
		return nil, ErrBoundBindingUnproven
	}
	transport.opaqueLabels = opaqueLabels
	return &BoundRequester{client: bound, base: base, allows: allows, transport: transport}, nil
}

func (r *BoundRequester) Do(ctx context.Context, in BoundRequest) (*http.Response, error) {
	if in.Path == "" || strings.HasPrefix(in.Path, "/") || strings.ContainsAny(in.Path, "?#\\") ||
		!validBoundActionPath(in.Path) || !boundPathMatches("/"+in.Path, "", r.transport.opaqueLabels) ||
		!r.allows(in.Method, in.Path) {
		return nil, ErrBoundRequestRefused
	}
	prefix, escapedPrefix := strings.TrimSuffix(r.base.Path, "/"), strings.TrimSuffix(r.base.EscapedPath(), "/")
	dest := *r.base
	if r.transport.opaqueLabels && strings.Contains(in.Path, "%") {
		decoded, err := url.PathUnescape(in.Path)
		if err != nil {
			return nil, ErrBoundRequestRefused
		}
		dest.Path = prefix + "/" + decoded
		dest.RawPath = escapedPrefix + "/" + in.Path
		// EscapedPath() proves Path and RawPath agree, so the request line is
		// exactly the encoded form the prefix check validated.
		if dest.EscapedPath() != dest.RawPath {
			return nil, ErrBoundRequestRefused
		}
	} else {
		dest.Path = prefix + "/" + in.Path
		dest.RawPath = ""
	}
	dest.RawQuery = in.Query.Encode()
	req, err := http.NewRequestWithContext(ctx, in.Method, dest.String(), in.Body)
	if err != nil {
		return nil, ErrBoundRequestRefused
	}
	if in.Header != nil {
		req.Header = in.Header.Clone()
	}
	resp, err := r.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBoundRedirectRefused) {
			return nil, ErrBoundRedirectRefused
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Sanitize URL/header data. This refusal does not prove that dispatch
		// never happened: the underlying transport may already have sent it.
		return nil, ErrBoundRequestRefused
	}
	resp.Request = nil
	return resp, nil
}

// A custom method may suffix the final resource segment, but never be
// confused with an absolute URI scheme or a colon in an intermediate segment.
func validBoundActionPath(path string) bool {
	colon := strings.IndexByte(path, ':')
	if colon < 0 {
		return true
	}
	slash := strings.LastIndexByte(path, '/')
	return slash >= 0 && colon > slash+1 && colon < len(path)-1 && !strings.Contains(path[colon+1:], ":")
}
