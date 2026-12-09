package execerr_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
)

// A strict accounting refusal of an unmeasurable ingress count is not an
// internal fault: it is a retryable, accounting-specific unavailability. Clients
// must not receive the generic 500 "internal error" for it.
func TestClassifyExecute_ingressCountUnavailableIsRetryable(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("executor: prepare submit: %w", runtime.ErrIngressCountUnavailable)
	out := execerr.ClassifyExecute(err)
	if out.Kind != execerr.KindIngressCountUnavailable {
		t.Fatalf("kind = %v, want KindIngressCountUnavailable", out.Kind)
	}
	if out.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", out.Status, http.StatusServiceUnavailable)
	}
	if out.Message != execerr.IngressCountUnavailableWireMessage {
		t.Fatalf("message = %q, want %q", out.Message, execerr.IngressCountUnavailableWireMessage)
	}
	if !errors.Is(out.Err, runtime.ErrIngressCountUnavailable) {
		t.Fatalf("Err must preserve the sentinel, got %v", out.Err)
	}
	if strings.Contains(out.Message, "Messages[0]") || strings.Contains(out.Message, "unsupported") {
		t.Fatalf("message leaked measurement detail: %q", out.Message)
	}
}

// ShouldLogExecuteError keeps the classification quiet at error severity the way
// other ordinary refusals are: the runtime already logged the degradation.
func TestShouldLogExecuteError_ingressCountUnavailable(t *testing.T) {
	t.Parallel()
	out := execerr.ClassifyExecute(runtime.ErrIngressCountUnavailable)
	if execerr.ShouldLogExecuteError(out) {
		t.Fatal("ingress-count unavailability must not be logged twice at error level")
	}
}
