package openaicred

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// ExecuteWithCredentialPool executes fn within the ordered quota-aware
// credential loop before any output: the first usable key stays preferred,
// a 429 with a trustworthy Retry-After strictly greater than threshold
// quota-cools the key and advances, and anything else (short/missing/invalid
// hint, auth-invalid, retryable, fatal) follows the coordinator contract. A
// non-positive threshold selects credpool.DefaultQuotaSwitchThreshold (1h).
// Classified pool failures return a recoverable pre-output error for
// core-owned routing; unrelated provider errors return as-is. When pool is
// nil, fn is called once with an empty credential.
func ExecuteWithCredentialPool(
	ctx context.Context,
	providerID string,
	pool *credpool.Pool,
	threshold time.Duration,
	fn func(ctx context.Context, cred credpool.Credential) (aipapi.ManagedEventStream, error),
) (aipapi.ManagedEventStream, error) {
	if pool == nil {
		return fn(ctx, credpool.Credential{})
	}
	coord, err := credpool.NewCoordinator(pool, threshold, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", providerID, err)
	}
	var selected credpool.Credential
	stream, runErr := credpool.Do(ctx, coord, func(err error) (credpool.FailureClass, string) {
		kind, hint := ClassifyOpenAIAPIError(err)
		switch kind {
		case FailureAuthInvalid:
			return credpool.FailureAuthInvalid, ""
		case FailureRateLimited:
			return credpool.FailureRateLimited, hint
		case FailureRetryable:
			return credpool.FailureRetryable, ""
		default:
			return credpool.FailureNeutral, ""
		}
	}, func(ctx context.Context, cred credpool.Credential) (aipapi.ManagedEventStream, error) {
		selected = cred
		return fn(ctx, cred)
	})
	if runErr == nil {
		// Report the credential identity only for the attempt that produced a
		// usable stream. Failed rotation attempts must not leave a stale
		// identity in the collector. The value is a non-secret equality token;
		// the host authority publishes at most a fixed label.
		if stream != nil {
			execbackend.ReportAttemptIdentity(ctx, execbackend.AttemptIdentity{Credential: credentialFingerprint(selected)})
		}
		return stream, nil
	}
	if errors.Is(runErr, credpool.ErrTransientThrottle) ||
		errors.Is(runErr, credpool.ErrQuotaExhausted) ||
		errors.Is(runErr, credpool.ErrUpstreamRetryable) ||
		errors.Is(runErr, credpool.ErrNoUsableCredential) {
		return nil, aipapi.RecoverablePreOutputError(runErr)
	}
	return nil, runErr
}

// PreparedSendAttempt is one credential attempt that may carry the FS1
// prepared-send receipt for its physical send. A zero receipt means the
// request is not an FS1 attempt and the legacy credential rules apply.
type PreparedSendAttempt struct {
	Stream  aipapi.ManagedEventStream
	Receipt billing.PreparedSendReceipt
}

// PreparedSendPolicy selects the FS1 retry rules for a supported economic
// profile.
type PreparedSendPolicy struct {
	// ProvenUnpaidAuthInvalid permits one credential rotation after an explicit
	// provider authentication/authorization rejection that occurred before
	// generation. The receipt disposition must be acknowledged before the next
	// credential attempt can advance the send ordinal.
	ProvenUnpaidAuthInvalid bool
}

// ExecuteWithPreparedSendPool executes fn within the ordered credential loop.
// Once a non-zero prepared-send receipt is observed, FS1 rules apply for the
// rest of the invocation: only an explicitly acknowledged proven-unpaid
// authentication rejection can rotate a credential; a 429, 5xx, transport
// failure or redirect exits without a second paid send. A zero receipt keeps
// the existing legacy classification unchanged.
func ExecuteWithPreparedSendPool(
	ctx context.Context,
	providerID string,
	pool *credpool.Pool,
	threshold time.Duration,
	policy PreparedSendPolicy,
	fn func(ctx context.Context, cred credpool.Credential) (PreparedSendAttempt, error),
) (aipapi.ManagedEventStream, error) {
	if pool == nil {
		attempt, err := fn(ctx, credpool.Credential{})
		if err != nil {
			return nil, err
		}
		return attempt.Stream, nil
	}
	coord, err := credpool.NewCoordinator(pool, threshold, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", providerID, err)
	}
	var (
		selected credpool.Credential
		fs1      bool
		rotate   bool
	)
	result, runErr := credpool.Do(ctx, coord, func(err error) (credpool.FailureClass, string) {
		if fs1 {
			if rotate {
				return credpool.FailureAuthInvalid, ""
			}
			return credpool.FailureNeutral, ""
		}
		if errors.Is(err, billing.ErrPreparedSendRefused) {
			return credpool.FailureNeutral, ""
		}
		kind, hint := ClassifyOpenAIAPIError(err)
		switch kind {
		case FailureAuthInvalid:
			return credpool.FailureAuthInvalid, ""
		case FailureRateLimited:
			return credpool.FailureRateLimited, hint
		case FailureRetryable:
			return credpool.FailureRetryable, ""
		default:
			return credpool.FailureNeutral, ""
		}
	}, func(ctx context.Context, cred credpool.Credential) (PreparedSendAttempt, error) {
		rotate = false
		selected = cred
		attempt, attemptErr := fn(ctx, cred)
		if attempt.Receipt.Token != "" {
			fs1 = true
		}
		if attemptErr == nil || attempt.Receipt.Token == "" || !policy.ProvenUnpaidAuthInvalid {
			return attempt, attemptErr
		}
		kind, _ := ClassifyOpenAIAPIError(attemptErr)
		if kind != FailureAuthInvalid {
			return attempt, attemptErr
		}
		disposition := billing.PreparedSendDisposition{
			State:       billing.SendDispositionProvenUnpaid,
			EvidenceKey: preparedUnpaidEvidenceKey(attempt.Receipt),
		}
		// This is the one owner-approved unpaid source: an explicit provider
		// authentication/authorization rejection observed before generation, at
		// this adapter's own pre-send boundary. It mints the opaque claim for
		// exactly this physical send and stamps the context the disposition
		// travels on; the financial seam independently verifies the claim, so a
		// key alone can never prove an unpaid send.
		claim, claimErr := billingport.PreGenerationAuthRejectionProvenance(
			attempt.Receipt.CallID, attempt.Receipt.BLegID, attempt.Receipt.SendOrdinal)
		if claimErr != nil {
			return attempt, fmt.Errorf("%s: prepared-send unpaid provenance: %w", providerID, claimErr)
		}
		if dispositionErr := billing.RecordPreparedSendDisposition(billingport.WithUnpaidProvenance(ctx, claim), attempt.Receipt, disposition); dispositionErr != nil {
			return attempt, fmt.Errorf("%s: prepared-send unpaid disposition: %w", providerID, dispositionErr)
		}
		rotate = true
		return attempt, attemptErr
	})
	if runErr == nil {
		if result.Stream != nil {
			execbackend.ReportAttemptIdentity(ctx, execbackend.AttemptIdentity{Credential: credentialFingerprint(selected)})
		}
		return result.Stream, nil
	}
	// A proven-unpaid rotation that exhausted the pool remains a safe pre-output
	// failover: the rejected send was explicitly unpaid. Any other FS1 failure
	// may have been billed and must exit this adapter invocation.
	if fs1 {
		if rotate && errors.Is(runErr, credpool.ErrQuotaExhausted) {
			return nil, aipapi.RecoverablePreOutputError(runErr)
		}
		return nil, runErr
	}
	if errors.Is(runErr, credpool.ErrTransientThrottle) ||
		errors.Is(runErr, credpool.ErrQuotaExhausted) ||
		errors.Is(runErr, credpool.ErrUpstreamRetryable) ||
		errors.Is(runErr, credpool.ErrNoUsableCredential) {
		return nil, aipapi.RecoverablePreOutputError(runErr)
	}
	return nil, runErr
}

// preparedUnpaidEvidenceKey is the bounded, non-secret durable EvidenceKey of
// one proven-unpaid credential send: the rejection class and the send ordinal.
// It never encodes credential identity. credentialFingerprint is a process-local
// equality token documented as never persisted, and it aggregates the provider
// account's remote organization, project, workspace, account and region
// identifiers; the same row already stores credential attribution by design in
// provider_account_ref, and its store/call/b-leg/ordinal columns supply the
// send scope this key deliberately leaves out.
//
// The canonical value is owned once by the neutral billing port so the producer
// and the financial seam cannot drift into two spellings of one key. The receipt
// this is derived from has already validated its ordinal, so the error branch is
// unreachable; it returns no key rather than a wrong one, and the disposition
// validator refuses an empty key instead of recording an unproven receipt.
func preparedUnpaidEvidenceKey(receipt billing.PreparedSendReceipt) string {
	key, err := billingport.PreGenerationAuthRejectionEvidenceKey(receipt.SendOrdinal)
	if err != nil {
		return ""
	}
	return key
}
