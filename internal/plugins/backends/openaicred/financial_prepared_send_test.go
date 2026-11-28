package openaicred_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/openai/openai-go/v3"
)

type bf403RunnerControl struct {
	mu           sync.Mutex
	dispositions []billing.PreparedSendDisposition
	events       []string
	ackErr       error
	committed    bool
}

func (c *bf403RunnerControl) PrepareSend(context.Context, billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	return billing.PreparedSendReceipt{}, nil
}

func (c *bf403RunnerControl) RecordSendDisposition(_ context.Context, _ billing.PreparedSendReceipt, disposition billing.PreparedSendDisposition) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dispositions = append(c.dispositions, disposition)
	c.events = append(c.events, "disposition:"+string(disposition.State))
	c.committed = true
	return c.ackErr
}

func (c *bf403RunnerControl) snapshot() ([]billing.PreparedSendDisposition, bool, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]billing.PreparedSendDisposition(nil), c.dispositions...), c.committed, append([]string(nil), c.events...)
}

func (c *bf403RunnerControl) recordAttempt(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, fmt.Sprintf("attempt:%d", n))
}

func bf403RunnerReceipt(ordinal int64) billing.PreparedSendReceipt {
	return billing.PreparedSendReceipt{
		StoreID:       "store-bf403",
		AccountID:     "account-bf403",
		CallID:        "call-bf403",
		BLegID:        "bleg-bf403",
		SendOrdinal:   ordinal,
		RequestDigest: strings.Repeat("a", 64),
		Token:         fmt.Sprintf("token-%d", ordinal),
	}
}

func bf403RunnerPool(t *testing.T) *credpool.Pool {
	t.Helper()
	pool, err := credpool.New([]credpool.Credential{
		{ID: "k1", Secret: "s1"},
		{ID: "k2", Secret: "s2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func bf403RunnerUnauthorized() error {
	return &openai.Error{StatusCode: http.StatusUnauthorized, Response: &http.Response{StatusCode: http.StatusUnauthorized}}
}

func TestFinancialSafetyBF403(t *testing.T) {
	t.Run("runner_prepared_auth_invalid_rotates_after_ack", func(t *testing.T) {
		control := &bf403RunnerControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		stream, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{ProvenUnpaidAuthInvalid: true},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				if attempts == 1 {
					return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(1)}, bf403RunnerUnauthorized()
				}
				return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(2), Stream: aipapi.NewFixedEventStream(nil)}, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stream == nil || attempts != 2 {
			t.Fatalf("stream=%v attempts=%d, want a stream after 2 attempts", stream, attempts)
		}
		dispositions, _, events := control.snapshot()
		if len(dispositions) != 1 || dispositions[0].State != billing.SendDispositionProvenUnpaid {
			t.Fatalf("dispositions = %#v, want one proven_unpaid", dispositions)
		}
		if got := strings.Join(events, ","); got != "attempt:1,disposition:proven_unpaid,attempt:2" {
			t.Fatalf("runner order = %q, want the acknowledged disposition before the next attempt", got)
		}
	})

	t.Run("runner_prepared_auth_invalid_ack_lost", func(t *testing.T) {
		control := &bf403RunnerControl{ackErr: errors.New("ack lost")}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		_, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{ProvenUnpaidAuthInvalid: true},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(1)}, bf403RunnerUnauthorized()
			},
		)
		if err == nil {
			t.Fatal("expected the lost acknowledgement to abort")
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 (no next credential without an acknowledged receipt)", attempts)
		}
		dispositions, committed, events := control.snapshot()
		if len(dispositions) != 1 || !committed {
			t.Fatalf("dispositions=%#v committed=%v, want one committed proven_unpaid", dispositions, committed)
		}
		if got := strings.Join(events, ","); got != "attempt:1,disposition:proven_unpaid" {
			t.Fatalf("runner order = %q, want no next attempt after the lost acknowledgement", got)
		}
	})

	t.Run("runner_prepared_500_no_rotation", func(t *testing.T) {
		control := &bf403RunnerControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		serverErr := &openai.Error{StatusCode: http.StatusInternalServerError, Response: &http.Response{StatusCode: http.StatusInternalServerError}}
		_, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{ProvenUnpaidAuthInvalid: true},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(1)}, serverErr
			},
		)
		if err == nil {
			t.Fatal("expected the 500 error")
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 (a 5xx may have been billed)", attempts)
		}
		dispositions, _, _ := control.snapshot()
		if len(dispositions) != 0 {
			t.Fatalf("a 5xx must not record an unpaid disposition: %#v", dispositions)
		}
	})

	t.Run("runner_prepared_429_no_rotation", func(t *testing.T) {
		control := &bf403RunnerControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		throttle := &openai.Error{
			StatusCode: http.StatusTooManyRequests,
			Response:   &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"7200"}}},
		}
		_, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{ProvenUnpaidAuthInvalid: true},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(1)}, throttle
			},
		)
		if err == nil {
			t.Fatal("expected the 429 error")
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 (a 429 is not proven unpaid)", attempts)
		}
		dispositions, _, _ := control.snapshot()
		if len(dispositions) != 0 {
			t.Fatalf("a 429 must not record an unpaid disposition: %#v", dispositions)
		}
	})

	t.Run("runner_legacy_rotation_preserved", func(t *testing.T) {
		control := &bf403RunnerControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		stream, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				if attempts == 1 {
					return openaicred.PreparedSendAttempt{}, bf403RunnerUnauthorized()
				}
				return openaicred.PreparedSendAttempt{Stream: aipapi.NewFixedEventStream(nil)}, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stream == nil || attempts != 2 {
			t.Fatalf("stream=%v attempts=%d, want the legacy 401 rotation", stream, attempts)
		}
		dispositions, _, _ := control.snapshot()
		if len(dispositions) != 0 {
			t.Fatalf("legacy rotation must not record a prepared-send disposition: %#v", dispositions)
		}
	})

	t.Run("runner_legacy_500_pre_output_recoverable", func(t *testing.T) {
		control := &bf403RunnerControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		attempts := 0
		serverErr := &openai.Error{StatusCode: http.StatusInternalServerError, Response: &http.Response{StatusCode: http.StatusInternalServerError}}
		_, err := openaicred.ExecuteWithPreparedSendPool(
			ctx, "test-provider", bf403RunnerPool(t), time.Hour,
			openaicred.PreparedSendPolicy{},
			func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				attempts++
				control.recordAttempt(attempts)
				return openaicred.PreparedSendAttempt{}, serverErr
			},
		)
		if err == nil || !aipapi.IsRecoverablePreOutput(err) {
			t.Fatalf("legacy 500 must stay pre-output recoverable, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1", attempts)
		}
	})
}
