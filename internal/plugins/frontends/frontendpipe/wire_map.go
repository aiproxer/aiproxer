package frontendpipe

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
)

func classifyExecute[Opts any](spec *Spec[Opts], err error) execerr.Outcome {
	if spec.ClassifyExecute != nil {
		return spec.ClassifyExecute(err)
	}
	return execerr.ClassifyExecute(err)
}

// MapAnthropicExecuteError maps executor outcomes to Anthropic wire error.type strings.
func MapAnthropicExecuteError(out execerr.Outcome) (status int, message, errType string) {
	status = out.Status
	message = out.Message
	if out.Kind == execerr.KindInternalError {
		message = execerr.InternalWireMessage
	}
	switch out.Kind {
	case execerr.KindModelNotFound:
		errType = "not_found_error"
	case execerr.KindSessionDenial:
		errType = execerr.OpenAIWireErrorType(out.Status)
	case execerr.KindClientReject, execerr.KindPreviousResponseNotFound:
		errType = "invalid_request_error"
	case execerr.KindBackendRateLimited:
		errType = "rate_limit_error"
	case execerr.KindLimitDenied:
		errType = "rate_limit_error"
		if out.Status == http.StatusServiceUnavailable {
			errType = "api_error"
		}
	case execerr.KindBillingDenied:
		errType = "invalid_request_error"
	case execerr.KindSpendLimitDenied:
		errType = "invalid_request_error"
	case execerr.KindPolicyDenied:
		errType = "permission_error"
	case execerr.KindPolicyFailure, execerr.KindPolicyMalformed, execerr.KindBillingUnavailable,
		execerr.KindIngressCountUnavailable:
		errType = "api_error"
	default:
		errType = "api_error"
	}
	return status, message, errType
}

// MapGeminiExecuteError maps executor outcomes to Gemini error.status strings.
func MapGeminiExecuteError(out execerr.Outcome) (status int, message, gstatus string) {
	status = out.Status
	message = out.Message
	if out.Kind == execerr.KindInternalError {
		message = execerr.InternalWireMessage
	}
	// Gemini's status vocabulary has no payment-required status; a 402 would
	// degrade to UNKNOWN. Keep the existing insufficient-credit category.
	if out.Kind == execerr.KindSpendLimitDenied {
		status = http.StatusTooManyRequests
	}
	gstatus = MapGeminiWireStatus(out)
	return status, message, gstatus
}

// MapGeminiWireStatus returns the Google RPC status string for a classified executor outcome.
func MapGeminiWireStatus(out execerr.Outcome) string {
	switch out.Kind {
	case execerr.KindModelNotFound:
		return "NOT_FOUND"
	case execerr.KindPolicyDenied:
		return "PERMISSION_DENIED"
	case execerr.KindPolicyFailure, execerr.KindBillingUnavailable, execerr.KindIngressCountUnavailable:
		return "UNAVAILABLE"
	case execerr.KindBillingDenied:
		return "RESOURCE_EXHAUSTED"
	case execerr.KindSpendLimitDenied:
		return "RESOURCE_EXHAUSTED"
	case execerr.KindPolicyMalformed, execerr.KindInternalError:
		return "INTERNAL"
	case execerr.KindClientReject, execerr.KindPreviousResponseNotFound:
		switch out.Status {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
			return "INVALID_ARGUMENT"
		case http.StatusForbidden:
			return "PERMISSION_DENIED"
		default:
			return geminiStatusFromHTTP(out.Status)
		}
	case execerr.KindSessionDenial:
		return geminiStatusFromHTTP(out.Status)
	default:
		return geminiStatusFromHTTP(out.Status)
	}
}

func geminiStatusFromHTTP(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case status == http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case status == http.StatusForbidden:
		return "PERMISSION_DENIED"
	case status == http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case status == http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case status >= 500:
		return "INTERNAL"
	default:
		return "UNKNOWN"
	}
}

// StatusError is a protocol-mapped HTTP error returned from AfterDecode or WrapStream.
type StatusError struct {
	Status  int
	Type    string
	Code    string
	Message string
	Err     error
}

func (e *StatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "request failed"
}

func (e *StatusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// HTTPStatus returns a wire-safe status, never 0.
func (e *StatusError) HTTPStatus() int {
	if e == nil || e.Status < 100 || e.Status > 599 {
		return http.StatusBadRequest
	}
	return e.Status
}
