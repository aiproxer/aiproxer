package policyautomation

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const (
	MaxSources           = 8
	MaxAutomaticPrefixes = 1024
	maxBody              = 1 << 20
	maxLine              = 4 << 10
	fetchTimeout         = 5 * time.Second
)

var (
	ErrCountryUnavailable = errors.New("country lookup unavailable")
	ErrCountryLookup      = errors.New("country evaluation unavailable")
	ErrInvalidSource      = errors.New("invalid reputation source")
	ErrSourceCapacity     = errors.New("automatic source capacity reached")
	ErrInvalidFeed        = errors.New("invalid reputation feed")
	ErrFetch              = errors.New("reputation acquisition failed")
	ErrPublish            = errors.New("automatic preparation failed")
	ErrClosed             = errors.New("policy automation closed")
	ErrCritical           = errors.New("policy automation publication uncertain")
	ErrCleanup            = errors.New("policy automation cleanup failed")
)

func validDefinition(id string, in SourceDefinition) bool {
	if !scope.IsSafeScopeID(id) || (in.Mode != "reputation" && in.Mode != "geoip_hosts") || len(in.URL) > 2048 ||
		in.RefreshInterval < time.Minute || in.RefreshInterval > 24*time.Hour ||
		in.MaxStale < in.RefreshInterval || in.MaxStale > 24*time.Hour {
		return false
	}
	u, err := url.Parse(in.URL)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == "" && !strings.Contains(in.URL, "#")
}

func (s *Service) acquire(ctx context.Context, address string) (prefixes []netip.Prefix, err error) {
	defer func() {
		if recover() != nil {
			prefixes, err = nil, ErrFetch
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, ErrFetch
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, ErrFetch
	}
	defer func() {
		if guarded(func() { _ = resp.Body.Close() }) {
			prefixes, err = nil, ErrFetch
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrFetch
	}
	var reader io.Reader = resp.Body
	switch strings.ToLower(resp.Header.Get("Content-Encoding")) {
	case "", "identity":
	case "gzip":
		decoded, err := gzip.NewReader(reader)
		if err != nil {
			return nil, ErrInvalidFeed
		}
		defer func() { _ = decoded.Close() }()
		reader = decoded
	default:
		return nil, ErrInvalidFeed
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, ErrInvalidFeed
	}
	unique := make(map[netip.Prefix]struct{})
	for line := range strings.SplitSeq(string(body), "\n") {
		if len(line) > maxLine {
			return nil, ErrInvalidFeed
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		prefix, err := s.parseIPBlock(line)
		if err != nil {
			return nil, ErrInvalidFeed
		}
		unique[prefix] = struct{}{}
		if len(unique) > MaxAutomaticPrefixes {
			return nil, ErrSourceCapacity
		}
	}
	if ctx.Err() != nil {
		return nil, ErrFetch
	}
	out := make([]netip.Prefix, 0, len(unique))
	for prefix := range unique {
		out = append(out, prefix)
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Compare(b) })
	return out, nil
}
