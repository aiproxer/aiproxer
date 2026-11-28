package frontendpipe

import (
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
)

// TestSpendLimitWireMapping proves the protocol-legal spend-limit rendering:
// OpenAI and Anthropic can carry HTTP 402, while Gemini's RPC status vocabulary
// has no payment-required status, so it falls back to the existing
// insufficient-credit rate-limit category (429 RESOURCE_EXHAUSTED).
func TestSpendLimitWireMapping(t *testing.T) {
	t.Parallel()
	out := execerr.Outcome{
		Kind:    execerr.KindSpendLimitDenied,
		Status:  http.StatusPaymentRequired,
		Message: execerr.SpendLimitExceededWireMessage,
	}

	status, message, errType, code := MapOpenAIExecuteError(out)
	if status != http.StatusPaymentRequired || message != execerr.SpendLimitExceededWireMessage {
		t.Fatalf("openai = %d/%q, want 402 and the spend-limit message", status, message)
	}
	if errType != "insufficient_quota" || code != "insufficient_quota" {
		t.Fatalf("openai type/code = %q/%q, want insufficient_quota", errType, code)
	}

	status, message, errType = MapAnthropicExecuteError(out)
	if status != http.StatusPaymentRequired || message != execerr.SpendLimitExceededWireMessage || errType != "invalid_request_error" {
		t.Fatalf("anthropic = %d/%q/%q, want 402 invalid_request_error", status, message, errType)
	}

	status, message, gstatus := MapGeminiExecuteError(out)
	if status != http.StatusTooManyRequests || message != execerr.SpendLimitExceededWireMessage || gstatus != "RESOURCE_EXHAUSTED" {
		t.Fatalf("gemini = %d/%q/%q, want the existing 429 RESOURCE_EXHAUSTED category", status, message, gstatus)
	}
}

// One strict accounting refusal must render an honest, retryable class in every
// OpenAI-family / Anthropic / Gemini map instead of the generic internal error.
func TestIngressCountUnavailableWireMaps(t *testing.T) {
	err := runtime.ErrIngressCountUnavailable
	out := execerr.ClassifyExecute(err)

	status, message, errType, code := MapOpenAIExecuteError(out)
	if status != http.StatusServiceUnavailable || message != execerr.IngressCountUnavailableWireMessage || errType != "api_error" || code != "" {
		t.Fatalf("openai = %d/%q/%q/%q, want 503 api_error without a code", status, message, errType, code)
	}

	status, message, errType = MapAnthropicExecuteError(out)
	if status != http.StatusServiceUnavailable || message != execerr.IngressCountUnavailableWireMessage || errType != "api_error" {
		t.Fatalf("anthropic = %d/%q/%q, want 503 api_error", status, message, errType)
	}

	status, message, gstatus := MapGeminiExecuteError(out)
	if status != http.StatusServiceUnavailable || message != execerr.IngressCountUnavailableWireMessage || gstatus != "UNAVAILABLE" {
		t.Fatalf("gemini = %d/%q/%q, want 503 UNAVAILABLE", status, message, gstatus)
	}
}
