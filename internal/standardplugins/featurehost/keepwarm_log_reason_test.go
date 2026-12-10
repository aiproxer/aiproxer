package featurehost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/logging"
	"github.com/aiproxer/aiproxer/internal/plugins/features/keepwarm"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// TestKeepwarmAccountingLogReasonClassifiesWrappedCauses regression-locks the
// bounded diagnostic category for a maintenance-accounting failure.
//
// The category exists so an operator can tell "the renewal was cancelled" apart
// from "the accounting sink rejected the record" without the observer's untrusted
// text ever being rendered. The observer returns its error unchanged to the
// caller, so the value that reaches this classifier may be wrapped by a join, a
// named return, or an intermediate layer. Classification therefore goes through
// errors.Is: an equality switch silently degrades every wrapped cancellation and
// deadline to the generic accounting_failed bucket, which is a hidden loss of the
// signal the category was introduced to preserve.
func TestKeepwarmAccountingLogReasonClassifiesWrappedCauses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		cause  error
		reason string
	}{
		{name: "canceled", cause: context.Canceled, reason: "canceled"},
		{name: "deadline", cause: context.DeadlineExceeded, reason: "deadline_exceeded"},
		{name: "generic", cause: fmt.Errorf("sink rejected the record"), reason: "accounting_failed"},
	} {
		// Each cause is exercised bare, singly wrapped, and joined: every shape an
		// intermediate layer can produce must classify identically.
		shapes := map[string]error{
			"bare":    tc.cause,
			"wrapped": fmt.Errorf("observe provider maintenance: %w", tc.cause),
			"joined":  errors.Join(errors.New("observer layer failed"), tc.cause),
		}
		for shape, err := range shapes {
			t.Run(tc.name+"/"+shape, func(t *testing.T) {
				t.Parallel()
				if got := maintenanceAccountingLogReason(err); got != tc.reason {
					t.Fatalf("reason for %v = %q, want %q", err, got, tc.reason)
				}
			})
		}
	}

	if got := maintenanceAccountingLogReason(nil); got != "" {
		t.Fatalf("nil error must carry no reason, got %q", got)
	}
}

// TestKeepwarmAccountingLogKeepsWrappedCancellationsExplicit drives the same
// classification through the public hook seam and asserts the emitted log line,
// so a regression back to equality matching is caught at the caller and not only
// in the helper.
func TestKeepwarmAccountingLogKeepsWrappedCancellationsExplicit(t *testing.T) {
	t.Parallel()

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		var out bytes.Buffer
		logger, err := logging.NewLogger(config.LoggingConfig{Level: "info", Format: "json"}, &out)
		if err != nil {
			t.Fatalf("logger: %v", err)
		}
		observer := billingport.ProviderMaintenanceUsageObserverFunc(func(context.Context, billingport.ProviderMaintenanceUsage) error {
			return fmt.Errorf("maintenance sink: %w", cause)
		})
		hooks := keepwarmAccountingHooks(observer, logger)
		got := hooks.Accounting(context.Background(), keepwarm.RenewalRecord{
			OperationID: "operation-wrapped",
			BackendID:   "backend",
			ModelID:     "model",
			Accounting:  &promptcache.AccountingEvidence{},
		})
		if got == nil {
			t.Fatalf("%v: the observer error must keep travelling to the caller", cause)
		}
		logged := out.String()
		want := `"reason":"` + maintenanceAccountingLogReason(cause) + `"`
		if !strings.Contains(logged, want) {
			t.Fatalf("%v: log line lost the bounded reason %s: %q", cause, want, logged)
		}
		if !strings.Contains(logged, `"operation_id":"operation-wrapped"`) {
			t.Fatalf("%v: log line lost its correlation: %q", cause, logged)
		}
	}
}
