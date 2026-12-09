package httpclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/aiproxer/aiproxer/internal/infra/endpoint"
)

var (
	ErrBoundRequestRefused  = errors.New("httpclient: bound transport refused request")
	ErrBoundRedirectRefused = fmt.Errorf("%w: redirect replay refused", ErrBoundRequestRefused)
	ErrBoundBindingUnproven = fmt.Errorf("%w: binding proof was not injected", ErrBoundRequestRefused)
)

// BoundAuthInjector is supplied by the trusted composition that owns the
// credential proof. This package neither reads nor derives credential material.
type BoundAuthInjector func(*http.Request) error

type nativeBoundOrigin struct {
	scheme    string
	authority string
	prefix    string
}

type nativeBoundTransport struct {
	origin       nativeBoundOrigin
	inject       BoundAuthInjector
	inner        http.RoundTripper
	scopeHeaders []string
	// opaqueLabels admits a path whose identifier travels as one percent-
	// encoded label, which is how the AWS SDK addresses a job ARN. It is off
	// unless a binding explicitly opts in.
	opaqueLabels bool
}

// NewBoundClient returns a client that applies credentials only after checking
// the request against the frozen origin. Keep the client behind an operation
// interface so callers cannot replace its transport.
func NewBoundClient(base *http.Client, origin endpoint.Descriptor, inject BoundAuthInjector, scopeHeaders ...string) (*http.Client, *url.URL, error) {
	if !origin.Valid() || inject == nil {
		return nil, nil, ErrBoundBindingUnproven
	}
	baseURL, err := url.Parse(origin.BaseURL())
	if err != nil || !baseURL.IsAbs() || baseURL.User != nil || baseURL.Fragment != "" ||
		baseURL.Host == "" || baseURL.Hostname() != origin.Host() || baseURL.Port() != origin.Port() {
		return nil, nil, fmt.Errorf("%w: invalid pinned origin", ErrBoundRequestRefused)
	}
	if baseURL.Scheme != origin.Scheme() || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
		return nil, nil, fmt.Errorf("%w: unsupported pinned scheme", ErrBoundRequestRefused)
	}
	if base == nil {
		base = &http.Client{}
	}
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	client := &http.Client{
		Transport: &nativeBoundTransport{
			origin: nativeBoundOrigin{
				scheme:    baseURL.Scheme,
				authority: baseURL.Host,
				prefix:    baseURL.EscapedPath(),
			},
			inject:       inject,
			inner:        inner,
			scopeHeaders: append([]string(nil), scopeHeaders...),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrBoundRedirectRefused
		},
		Timeout: base.Timeout,
	}
	return client, baseURL, nil
}

func (t *nativeBoundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return rejectBoundRequest(req, fmt.Errorf("%w: nil request", ErrBoundRequestRefused))
	}
	if err := t.check(req); err != nil {
		return rejectBoundRequest(req, err)
	}

	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.origin.scheme
	clone.URL.Host = t.origin.authority
	if err := t.inject(clone); err != nil {
		return rejectBoundRequest(clone, fmt.Errorf("runtimebundle: native binding injection failed: %w", err))
	}
	if !nativeReplayableMethod(clone.Method) {
		clone.GetBody = nil
	}

	resp, err := t.inner.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("%w: nil upstream response", ErrBoundRequestRefused)
	}
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("%w: status %d", ErrBoundRedirectRefused, resp.StatusCode)
	}
	return resp, nil
}

func rejectBoundRequest(req *http.Request, err error) (*http.Response, error) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, err
}

func (t *nativeBoundTransport) check(req *http.Request) error {
	u := req.URL
	if u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return fmt.Errorf("%w: ambiguous destination", ErrBoundRequestRefused)
	}
	if strings.ContainsAny(u.Host, "@?#\\") {
		return fmt.Errorf("%w: ambiguous authority", ErrBoundRequestRefused)
	}
	if u.Scheme == "" && u.Host == "" {
		// A relative destination is joined to the frozen origin below.
	} else if strings.EqualFold(u.Scheme, t.origin.scheme) && strings.EqualFold(u.Host, t.origin.authority) {
		// An absolute destination is accepted only when it is identical.
	} else {
		return fmt.Errorf("%w: destination differs from pinned origin", ErrBoundRequestRefused)
	}
	if req.Host != "" && !strings.EqualFold(req.Host, t.origin.authority) {
		return fmt.Errorf("%w: Host header differs from pinned origin", ErrBoundRequestRefused)
	}
	for name := range req.Header {
		switch strings.ToLower(name) {
		case "host", "authorization", "proxy-authorization", "cookie":
			return fmt.Errorf("%w: caller supplied a bound header", ErrBoundRequestRefused)
		case "idempotency-key", "x-idempotency-key":
			if !nativeReplayableMethod(req.Method) {
				return fmt.Errorf("%w: caller supplied a retry marker for non-idempotent work", ErrBoundRequestRefused)
			}
		}
		for _, bound := range t.scopeHeaders {
			if strings.EqualFold(name, bound) {
				return fmt.Errorf("%w: caller supplied a bound header", ErrBoundRequestRefused)
			}
		}
	}
	if !boundPathMatches(u.EscapedPath(), t.origin.prefix, t.opaqueLabels) {
		return fmt.Errorf("%w: path escapes pinned origin prefix", ErrBoundRequestRefused)
	}
	return nil
}

func BoundPathAllowed(path, prefix string) bool {
	return boundPathMatches(path, prefix, false)
}

// boundPathMatches is the single grammar every bound path must satisfy. The
// default refuses a percent outright, so an encoded separator can never become
// a new segment. With opaque labels the encoded form is admitted only when the
// escapes are complete and the decoded path still satisfies the raw grammar.
func boundPathMatches(escaped, prefix string, opaqueLabels bool) bool {
	if !strings.Contains(escaped, "%") {
		return rawBoundPathAllowed(escaped) && pathUnderPrefix(escaped, prefix)
	}
	return opaqueLabels && opaqueBoundPathAllowed(escaped) && pathUnderPrefix(escaped, prefix)
}

// opaqueBoundPathAllowed admits a path whose identifiers travel as one
// percent-encoded label, which is how the AWS SDK addresses a job ARN. The raw
// form must still be a sequence of non-empty, non-dot labels with complete
// escapes; the decoded form must still be a sequence of valid segments. A
// '..' hidden inside a label is therefore refused, and an encoded '?' or '#'
// cannot appear at all because the caller's path already rejects them.
func opaqueBoundPathAllowed(escaped string) bool {
	if strings.ContainsAny(escaped, "\\\x00") {
		return false
	}
	for i, segment := range strings.Split(escaped, "/") {
		if i == 0 {
			// The caller's path is absolute, so its first element is empty.
			if segment != "" {
				return false
			}
			continue
		}
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		for j := 0; j < len(segment); j++ {
			if segment[j] != '%' {
				continue
			}
			if j+2 >= len(segment) || !isHexDigit(segment[j+1]) || !isHexDigit(segment[j+2]) {
				return false
			}
			j += 2
		}
	}
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	segments := strings.Split(decoded, "/")
	for i, segment := range segments {
		if i == 0 {
			if segment != "" {
				return false
			}
			continue
		}
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "\\\x00") {
			return false
		}
	}
	return true
}

func isHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

func pathUnderPrefix(path, prefix string) bool {
	if path == "" || path[0] != '/' || strings.Contains(path, "\\") {
		return false
	}
	return prefix == "" || path == prefix || strings.HasPrefix(path, prefix+"/")
}

// rawBoundPathAllowed checks a path whose segments never span a '/', so no
// encoded separator is admitted. This is the grammar every binding has always
// enforced, and the only one a default binding uses. The leading slash is part
// of the frozen-origin path, so it is required only when a caller supplies one:
// the requester validates a relative path the same way it always has.
func rawBoundPathAllowed(path string) bool {
	if strings.ContainsAny(path, "\\\x00") {
		return false
	}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if i == 0 {
			if segment != "" {
				return false
			}
			continue
		}
		if segment == "" {
			if i != len(segments)-1 {
				return false
			}
			continue
		}
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\\x00") {
			return false
		}
	}
	return true
}

func nativeReplayableMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}
