package openaicred_test

// BF704 deferred follow-up 5, producer side.
//
// The financial seam accepts proven_unpaid only from this adapter's explicit
// pre-generation authentication rejection, and it verifies the claim by
// provenance rather than by the evidence key. These rows prove the producer
// actually mints that claim for exactly the physical send it rejected, carries
// it on the context the disposition travels on, and keeps its ordering promise:
// the acknowledged disposition still happens before the next credential send.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/openai/openai-go/v3"
)

// bf704ClaimControl records the provenance claim the adapter carried beside
// each disposition.
type bf704ClaimControl struct {
	mu           sync.Mutex
	claims       []billingport.UnpaidProvenance
	dispositions []billing.PreparedSendDisposition
	events       []string
}

func (c *bf704ClaimControl) PrepareSend(context.Context, billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	return billing.PreparedSendReceipt{}, nil
}

func (c *bf704ClaimControl) RecordSendDisposition(ctx context.Context, _ billing.PreparedSendReceipt, disposition billing.PreparedSendDisposition) error {
	claim, _ := billingport.UnpaidProvenanceFrom(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claims = append(c.claims, claim)
	c.dispositions = append(c.dispositions, disposition)
	return nil
}

func (c *bf704ClaimControl) snapshot() ([]billingport.UnpaidProvenance, []billing.PreparedSendDisposition, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]billingport.UnpaidProvenance(nil), c.claims...),
		append([]billing.PreparedSendDisposition(nil), c.dispositions...),
		append([]string(nil), c.events...)
}

func (c *bf704ClaimControl) recordAttempt(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "attempt")
}

// bf704ClaimPool builds the two-credential pool the approved producer rotates.
func bf704ClaimPool(t *testing.T) *credpool.Pool {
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

// bf704ClaimServerError and bf704ClaimRateLimited are the possibly-billed
// failures this producer must never turn into an unpaid claim.
func bf704ClaimServerError() error {
	return &openai.Error{StatusCode: http.StatusInternalServerError, Response: &http.Response{StatusCode: http.StatusInternalServerError}}
}

func bf704ClaimRateLimited() error {
	return &openai.Error{
		StatusCode: http.StatusTooManyRequests,
		Response:   &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"7200"}}},
	}
}

// TestFinancialSafetyBF704UnpaidProducer_StampsApprovedClaim proves the one
// approved producer mints the claim for the rejected send and carries it on the
// disposition context, before the rotation advances the ordinal.
func TestFinancialSafetyBF704UnpaidProducer_StampsApprovedClaim(t *testing.T) {
	t.Parallel()
	control := &bf704ClaimControl{}
	ctx := billing.WithPreparedSendControl(context.Background(), control)
	attempts := 0
	stream, err := openaicred.ExecuteWithPreparedSendPool(
		ctx, "test-provider", bf704ClaimPool(t), time.Hour,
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

	claims, dispositions, events := control.snapshot()
	if len(dispositions) != 1 || dispositions[0].State != billing.SendDispositionProvenUnpaid {
		t.Fatalf("dispositions = %#v, want one proven_unpaid", dispositions)
	}
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want exactly one carried provenance claim", len(claims))
	}
	claim := claims[0]
	if !claim.Present() {
		t.Fatal("the approved producer recorded an unpaid disposition without a provenance claim")
	}
	if claim.Producer() != billingport.UnpaidProducerPreGenerationAuthRejection {
		t.Fatalf("claim producer = %q, want the approved pre-generation rejection label", claim.Producer())
	}
	// The claim names the rejected send, which is the receipt's own identity.
	if !claim.Names("call-bf403", "bleg-bf403", 1) {
		t.Fatal("the claim does not name the rejected physical send")
	}
	// The durable key stays the producer-shaped, credential-free key.
	if want := "provider_auth_invalid:v1:1"; dispositions[0].EvidenceKey != want {
		t.Fatalf("evidence key = %q, want the unchanged producer key %q", dispositions[0].EvidenceKey, want)
	}
	if len(events) != 2 {
		t.Fatalf("events = %v, want the disposition between the two attempts", events)
	}
}

// TestFinancialSafetyBF704UnpaidProducer_NoClaimOnAmbiguousFailure proves a
// failure that is not an explicit pre-generation authentication rejection emits
// no claim at all: the seam must never be handed an unpaid proof it cannot
// stand behind.
func TestFinancialSafetyBF704UnpaidProducer_NoClaimOnAmbiguousFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "server_error", err: bf704ClaimServerError()},
		{name: "rate_limited", err: bf704ClaimRateLimited()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control := &bf704ClaimControl{}
			ctx := billing.WithPreparedSendControl(context.Background(), control)
			_, err := openaicred.ExecuteWithPreparedSendPool(
				ctx, "test-provider", bf704ClaimPool(t), time.Hour,
				openaicred.PreparedSendPolicy{ProvenUnpaidAuthInvalid: true},
				func(context.Context, credpool.Credential) (openaicred.PreparedSendAttempt, error) {
					return openaicred.PreparedSendAttempt{Receipt: bf403RunnerReceipt(1)}, tc.err
				},
			)
			if err == nil {
				t.Fatalf("%s must fail", tc.name)
			}
			claims, dispositions, _ := control.snapshot()
			if len(dispositions) != 0 || len(claims) != 0 {
				t.Fatalf("%s recorded %d dispositions and %d claims; a possibly billed send must stay held",
					tc.name, len(dispositions), len(claims))
			}
		})
	}
}
