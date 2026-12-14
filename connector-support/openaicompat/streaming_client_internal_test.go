package openaicompat

import (
	"net/http"
	"net/http/cookiejar"
	"reflect"
	"testing"
	"time"
)

type stubRoundTripper struct{}

func (*stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, nil
}

func TestStreamingHTTPClient(t *testing.T) {
	t.Parallel()

	if got := streamingHTTPClient(nil); got != nil {
		t.Fatalf("nil client: got %v want nil", got)
	}

	untimed := &http.Client{}
	if got := streamingHTTPClient(untimed); got != untimed {
		t.Fatal("zero-timeout client must pass through unchanged")
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &stubRoundTripper{}
	redirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	const timeout = 60 * time.Second
	original := &http.Client{
		Transport:     transport,
		CheckRedirect: redirect,
		Jar:           jar,
		Timeout:       timeout,
	}

	clone := streamingHTTPClient(original)
	if clone == nil || clone == original {
		t.Fatalf("timed client must be cloned, got %p original %p", clone, original)
	}
	if clone.Timeout != 0 {
		t.Fatalf("clone Timeout=%v want 0", clone.Timeout)
	}
	if clone.Transport != transport {
		t.Fatal("clone must share the caller's Transport value")
	}
	if clone.Jar != jar {
		t.Fatal("clone must share the caller's Jar")
	}
	if reflect.ValueOf(clone.CheckRedirect).Pointer() != reflect.ValueOf(redirect).Pointer() {
		t.Fatal("clone must share the caller's CheckRedirect")
	}
	if original.Timeout != timeout {
		t.Fatalf("caller client mutated: Timeout=%v want %v", original.Timeout, timeout)
	}
}
