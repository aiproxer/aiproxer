package httpclient

import (
	"net"
	"net/http"
	"time"
)

// Outbound tuning for shared upstream calls (LLM APIs). Go's default MaxIdleConnsPerHost is 2,
// which causes connection churn under concurrency to a single host; we raise it explicitly.
const (
	defaultMaxIdleConnsPerHost = 64
	defaultMaxIdleConns        = 100
	// ResponseHeaderTimeout bounds time waiting for response headers (distinct from Client.Timeout,
	// which covers the full round trip including body). Slightly below Standard's client timeout.
	defaultResponseHeaderTimeout = 60 * time.Second
	defaultDialTimeout           = 30 * time.Second
	defaultKeepAlive             = 30 * time.Second
	defaultIdleConnTimeout       = 90 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultExpectContinueTimeout = 1 * time.Second
	defaultClientTimeout         = 120 * time.Second
)

// TransportTune holds outbound [http.Transport] and [http.Client] timeouts and pool sizes.
// Use [DefaultTransportTune] for the same defaults as historical Standard outbound behavior.
type TransportTune struct {
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	IdleConnTimeout       time.Duration
	ResponseHeaderTimeout time.Duration
	DialTimeout           time.Duration
	KeepAlive             time.Duration
	TLSHandshakeTimeout   time.Duration
	ExpectContinueTimeout time.Duration
	ClientTimeout         time.Duration
}

// DefaultTransportTune matches the defaults used by [Standard] before optional YAML overrides.
func DefaultTransportTune() TransportTune {
	return TransportTune{
		MaxIdleConns:          defaultMaxIdleConns,
		MaxIdleConnsPerHost:   defaultMaxIdleConnsPerHost,
		IdleConnTimeout:       defaultIdleConnTimeout,
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
		DialTimeout:           defaultDialTimeout,
		KeepAlive:             defaultKeepAlive,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ExpectContinueTimeout: defaultExpectContinueTimeout,
		ClientTimeout:         defaultClientTimeout,
	}
}

// Standard returns an HTTP client suitable for upstream provider calls from the standard bundle:
// explicit transport (timeouts, pooling), not package-global DefaultClient.
// It honors HTTP_PROXY / HTTPS_PROXY from the process environment.
func Standard() *http.Client {
	return StandardWithTune(true, DefaultTransportTune())
}

// StandardWithTrustEnvironment is like [Standard] but allows disabling use of proxy-related
// environment variables (sets Transport.Proxy to nil when trustEnv is false).
func StandardWithTrustEnvironment(trustEnv bool) *http.Client {
	return StandardWithTune(trustEnv, DefaultTransportTune())
}

// StandardWithTune builds a client using the given pooling and timeout tuning.
func StandardWithTune(trustEnv bool, tune TransportTune) *http.Client {
	return &http.Client{
		Transport: NewTransportTune(trustEnv, tune),
		Timeout:   tune.ClientTimeout,
	}
}

// StreamingClient returns a shallow copy of client with Timeout cleared, for
// long-lived streaming exchanges whose body is read event by event until the
// upstream terminates the stream. http.Client.Timeout bounds the whole
// exchange including body reads, so a streaming client that inherits it
// kills any stream older than the timeout even while events keep arriving.
// The copy shares the exact Transport (connection pooling and transport
// timeouts such as ResponseHeaderTimeout are unchanged, as is any
// identity-policy wrapping on it) and the caller-owned client is never
// mutated, so non-streaming and control calls on the original keep their
// whole-body timeout. Nil and already-zero-timeout clients pass through
// unchanged. Callers must still bound the exchange through the request
// context and the transport's response-header timeout.
func StreamingClient(client *http.Client) *http.Client {
	if client == nil || client.Timeout == 0 {
		return client
	}
	clone := *client
	clone.Timeout = 0
	return &clone
}

// DefaultTransport builds a shared transport policy for outbound HTTP from the composition root.
// It honors HTTP_PROXY / HTTPS_PROXY from the environment.
func DefaultTransport() *http.Transport {
	return NewTransportTune(true, DefaultTransportTune())
}

// NewTransport returns a new transport with the same tuning as [DefaultTransport].
// When trustEnvironmentProxy is false, Proxy is nil so HTTP_PROXY and related env vars are ignored.
func NewTransport(trustEnvironmentProxy bool) *http.Transport {
	return NewTransportTune(trustEnvironmentProxy, DefaultTransportTune())
}

// NewTransportTune builds a transport from explicit tuning (see [TransportTuneFromConfig] for YAML-backed values).
func NewTransportTune(trustEnvironmentProxy bool, tune TransportTune) *http.Transport {
	t := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   tune.DialTimeout,
			KeepAlive: tune.KeepAlive,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          tune.MaxIdleConns,
		MaxIdleConnsPerHost:   tune.MaxIdleConnsPerHost,
		IdleConnTimeout:       tune.IdleConnTimeout,
		TLSHandshakeTimeout:   tune.TLSHandshakeTimeout,
		ExpectContinueTimeout: tune.ExpectContinueTimeout,
		ResponseHeaderTimeout: tune.ResponseHeaderTimeout,
	}
	if trustEnvironmentProxy {
		t.Proxy = http.ProxyFromEnvironment
	} else {
		t.Proxy = nil
	}
	return t
}
