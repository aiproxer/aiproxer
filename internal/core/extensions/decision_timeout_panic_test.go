package extensions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

func TestRunDecisionProviderWithDeadline_PanickingProviderReturnsContainedError(t *testing.T) {
	t.Parallel()
	res := RunDecisionProviderWithDeadline(t.Context(), time.Now().Add(time.Second), func(context.Context) (string, error) {
		panic("provider-private-panic-payload")
	})
	if res.Err == nil {
		t.Fatal("panicking provider reported success")
	}
	var pe *safety.PanicError
	if !errors.As(res.Err, &pe) {
		t.Fatalf("error = %T, want *safety.PanicError", res.Err)
	}
	if res.TimedOut || res.ParentCanceled || res.ProviderStillRunning {
		t.Fatalf("panic must be an ordinary provider failure, got %#v", res)
	}
}
