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
	client *http.Client
	base   *url.URL
	allows func(method, path string) bool
}

func NewBoundRequester(client *http.Client, origin endpoint.Descriptor, inject BoundAuthInjector, allows func(method, path string) bool, scopeHeaders ...string) (*BoundRequester, error) {
	if allows == nil {
		return nil, ErrBoundBindingUnproven
	}
	bound, base, err := NewBoundClient(client, origin, inject, scopeHeaders...)
	if err != nil {
		return nil, err
	}
	return &BoundRequester{client: bound, base: base, allows: allows}, nil
}

func (r *BoundRequester) Do(ctx context.Context, in BoundRequest) (*http.Response, error) {
	if in.Path == "" || strings.HasPrefix(in.Path, "/") || strings.ContainsAny(in.Path, "%?#:\\") ||
		!BoundPathAllowed("/"+in.Path, "") || !r.allows(in.Method, in.Path) {
		return nil, ErrBoundRequestRefused
	}
	dest := *r.base
	dest.Path = strings.TrimSuffix(dest.Path, "/") + "/" + in.Path
	dest.RawPath = ""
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
