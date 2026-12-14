package stdhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func TestSelfDefenseAuthHandler_attachesKeepaliveWheel(t *testing.T) {
	t.Parallel()
	wheel := stream.NewTimerWheel(stream.TimerWheelConfig{Tick: 5 * time.Millisecond})
	defer func() { _ = wheel.Close() }()
	var got *stream.TimerWheel
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = stream.TimerWheelFromContext(r.Context())
	})
	sec := httpcontract.HTTPSecurityInput{KeepaliveWheel: wheel}
	h := selfDefenseAuthHandler(nil, sec, inner)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got != wheel {
		t.Fatalf("wheel in ctx = %v, want attached wheel", got)
	}
}

func TestSelfDefenseAuthHandler_nilWheelLeavesContextPlain(t *testing.T) {
	t.Parallel()
	var got *stream.TimerWheel
	inner := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = stream.TimerWheelFromContext(r.Context())
	})
	h := selfDefenseAuthHandler(nil, httpcontract.HTTPSecurityInput{}, inner)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got != nil {
		t.Fatalf("wheel in ctx = %v, want nil", got)
	}
}
