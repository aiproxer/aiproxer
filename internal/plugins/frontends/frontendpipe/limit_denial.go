package frontendpipe

import (
	"net/http"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// WriteLimitHeaders projects bounded recovery advice before final HTTP commit.
// retryHint is supported by the OpenAI and Anthropic SDKs, not every dialect.
func WriteLimitHeaders(w http.ResponseWriter, out execerr.Outcome, retryHint bool) {
	if out.Kind != execerr.KindLimitDenied {
		return
	}
	d := out.LimitDenial.Details()
	if d.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(d.RetryAfterSeconds, 10))
	} else if retryHint && (d.Advice == aipapi.LimitAdviceBudgetExhausted || d.Advice == aipapi.LimitAdviceDoNotRetry) {
		w.Header().Set("x-should-retry", "false")
	}
}

// LimitDenialCode is the common local refusal code for OpenAI-shaped HTTP and
// OpenResponses HTTP/turn errors. Terminal resource enums are narrower.
func LimitDenialCode(out execerr.Outcome) string {
	if out.Status == http.StatusServiceUnavailable {
		return "server_is_overloaded"
	}
	if out.LimitDenial.Details().Advice == aipapi.LimitAdviceBudgetExhausted {
		return "insufficient_quota"
	}
	if out.LimitDenial.Details().Advice == aipapi.LimitAdviceDoNotRetry {
		return "attribution_required"
	}
	return "rate_limit_exceeded"
}
