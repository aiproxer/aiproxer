package frontendpipe

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
)

// OpenAIWire implements WireErrors for OpenAI Responses and legacy Chat Completions shapes.
type OpenAIWire struct{}

func (OpenAIWire) WriteBodyTooLarge(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error", "")
}

func (OpenAIWire) WriteReadBodyFailed(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusBadRequest, "could not read request body", "invalid_request_error", "")
}

func (OpenAIWire) WriteExecutorNotConfigured(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusInternalServerError, "executor not configured", "api_error", "")
}

func (OpenAIWire) WritePreflightCanceled(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusServiceUnavailable, execerr.InternalWireMessage, "api_error", "")
}

func (OpenAIWire) WriteInvalidJSON(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusBadRequest, "invalid request JSON", "invalid_request_error", "")
}

func (OpenAIWire) WriteAdmissionReject(w http.ResponseWriter, d decodeqos.Decision) error {
	return openaiwire.WriteErrorJSON(w, d.Status, d.Message, "api_error", "")
}

func (OpenAIWire) WriteInvalidRequest(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusBadRequest, "invalid request", "invalid_request_error", "")
}

func (OpenAIWire) WriteEncodeFailed(w http.ResponseWriter) error {
	return openaiwire.WriteErrorJSON(w, http.StatusInternalServerError, execerr.InternalWireMessage, "api_error", "")
}

func (OpenAIWire) WriteExecuteError(w http.ResponseWriter, out execerr.Outcome) error {
	status, message, errType, code := MapOpenAIExecuteError(out)
	switch out.Kind {
	case execerr.KindModelNotFound:
		return openaiwire.WriteParamErrorJSON(w, status, message, errType, code, "model")
	case execerr.KindPreviousResponseNotFound:
		return openaiwire.WriteParamErrorJSON(w, status, message, errType, code, execerr.PreviousResponseNotFoundParam)
	}
	WriteLimitHeaders(w, out, true)
	return openaiwire.WriteErrorJSON(w, status, message, errType, code)
}

// MapOpenAIExecuteError supplies the common OpenAI HTTP and Chat terminal error fields.
func MapOpenAIExecuteError(out execerr.Outcome) (status int, message, errType, code string) {
	status = out.Status
	message = out.Message
	switch out.Kind {
	case execerr.KindModelNotFound:
		errType, code = "invalid_request_error", "model_not_found"
	case execerr.KindPreviousResponseNotFound:
		errType, code = "invalid_request_error", execerr.PreviousResponseNotFoundCode
	case execerr.KindSessionDenial, execerr.KindPolicyDenied, execerr.KindPolicyFailure, execerr.KindPolicyMalformed:
		errType = execerr.OpenAIWireErrorType(out.Status)
	case execerr.KindBackendRateLimited:
		errType, code = "rate_limit_error", "rate_limit_exceeded"
	case execerr.KindLimitDenied:
		code = LimitDenialCode(out)
		switch code {
		case "server_is_overloaded":
			errType = "service_unavailable_error"
		case "insufficient_quota":
			errType = "insufficient_quota"
		default:
			errType = "rate_limit_error"
		}
	case execerr.KindBillingDenied:
		errType = "insufficient_quota"
		code = "insufficient_quota"
	case execerr.KindSpendLimitDenied:
		errType = "insufficient_quota"
		code = "insufficient_quota"
	case execerr.KindBillingUnavailable, execerr.KindBackendUnavailable, execerr.KindIngressCountUnavailable, execerr.KindOperatorTerminated:
		errType = "api_error"
	case execerr.KindClientReject:
		errType = "invalid_request_error"
		code = "unsupported_parameter"
		if out.Status == http.StatusRequestEntityTooLarge {
			code = ""
		}
	default:
		message = execerr.InternalWireMessage
		errType = "api_error"
	}
	return status, message, errType, code
}
