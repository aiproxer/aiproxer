package openresponses

import (
	"context"
	"errors"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// WireErrors implements frontendpipe.WireErrors for OpenResponses envelopes.
type WireErrors struct{}

func (WireErrors) WriteBodyTooLarge(w http.ResponseWriter) error {
	writeWireError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "body_too_large", "Request body exceeds max limit")
	return nil
}

func (WireErrors) WriteReadBodyFailed(w http.ResponseWriter) error {
	writeWireError(w, http.StatusBadRequest, "invalid_request_error", "bad_request", "Failed to read request body")
	return nil
}

func (WireErrors) WriteExecutorNotConfigured(w http.ResponseWriter) error {
	writeWireError(w, http.StatusNotImplemented, "invalid_request_error", "operation_not_implemented", "OpenResponses responses is not enabled")
	return nil
}

func (WireErrors) WritePreflightCanceled(w http.ResponseWriter) error {
	writeWireError(w, http.StatusBadRequest, "invalid_request_error", "client_closed_request", "Request canceled")
	return nil
}

func (WireErrors) WriteInvalidJSON(w http.ResponseWriter) error {
	writeWireError(w, http.StatusBadRequest, "invalid_request_error", "bad_request", "Invalid request")
	return nil
}

func (WireErrors) WriteAdmissionReject(w http.ResponseWriter, d decodeqos.Decision) error {
	writeWireError(w, d.Status, "server_error", "decode_admission_rejected", d.Message)
	return nil
}

func (WireErrors) WriteInvalidRequest(w http.ResponseWriter) error {
	writeWireError(w, http.StatusBadRequest, "invalid_request_error", "bad_request", "Invalid request")
	return nil
}

func (WireErrors) WriteEncodeFailed(w http.ResponseWriter) error {
	writeWireError(w, http.StatusInternalServerError, "server_error", "encode_failed", "Failed to encode response")
	return nil
}

func (WireErrors) WriteExecuteError(w http.ResponseWriter, out execerr.Outcome) error {
	// Preserve genuine upstream StreamError and cancellation precedence.
	cause := out.CauseForWireClassification()
	if streamErr, ok := errors.AsType[*aipapi.StreamError](cause); ok {
		status, typ, code, message := classifyCanonicalEventError(aipapi.Event{
			Kind: aipapi.EventError, ErrorCode: streamErr.Code, ErrorMessage: streamErr.Message,
		})
		writeWireError(w, status, typ, code, message)
		return nil
	}
	switch {
	case errors.Is(cause, context.Canceled):
		writeWireError(w, http.StatusBadRequest, "invalid_request_error", "client_closed_request", "Request canceled")
	case errors.Is(cause, context.DeadlineExceeded):
		writeWireError(w, http.StatusGatewayTimeout, "timeout_error", "timeout", "Request timed out")
	default:
		status, typ, code, message := mapExecuteOutcome(out)
		frontendpipe.WriteLimitHeaders(w, out, false)
		writeWireError(w, status, typ, code, message)
	}
	return nil
}

// mapExecuteOutcome maps a classified executor outcome onto OpenResponses wire
// fields. Status and message are the shared execerr contract; type and code are
// this frontend's protocol vocabulary, grouped by the same kinds the
// OpenAI-shaped frontends map in frontendpipe.MapOpenAIExecuteError. The
// executor error classification itself is never re-derived here: callers pass
// the execerr.ClassifyExecute outcome through unchanged.
func mapExecuteOutcome(out execerr.Outcome) (status int, typ, code, message string) {
	status, message = out.Status, out.Message
	switch out.Kind {
	case execerr.KindModelNotFound:
		typ, code = "invalid_request_error", "model_not_found"
	case execerr.KindPreviousResponseNotFound:
		typ, code = "invalid_request_error", execerr.PreviousResponseNotFoundCode
	case execerr.KindSessionDenial:
		// The denial's stable public code is the client-visible code; the type
		// tracks the HTTP class (401 missing principal, 503 self-service
		// storage/policy unavailability, 400 every other denial).
		code = out.SessionPublicCode
		if code == "" {
			code = "session_denied"
		}
		switch out.Status {
		case http.StatusUnauthorized:
			typ = "authentication_error"
		case http.StatusServiceUnavailable:
			typ = "server_error"
		default:
			typ = "invalid_request_error"
		}
	case execerr.KindLimitDenied:
		typ, code = "too_many_requests", frontendpipe.LimitDenialCode(out)
		if status == http.StatusServiceUnavailable {
			typ = "server_error"
		}
	case execerr.KindPolicyDenied:
		typ, code = "permission_error", "policy_denied"
	case execerr.KindPolicyFailure:
		typ, code = "server_error", "policy_failure"
	case execerr.KindPolicyMalformed:
		typ, code = "server_error", "policy_malformed"
	case execerr.KindBillingDenied:
		typ, code = "rate_limit_error", "insufficient_credit"
	case execerr.KindSpendLimitDenied:
		typ, code = "invalid_request_error", "insufficient_quota"
	case execerr.KindBillingUnavailable:
		typ, code = "server_error", "billing_unavailable"
	case execerr.KindIngressCountUnavailable:
		typ, code = "server_error", "token_accounting_unavailable"
	case execerr.KindBackendUnavailable:
		typ, code = "server_error", "backend_unavailable"
	case execerr.KindOperatorTerminated:
		typ, code = "server_error", "server_error"
	case execerr.KindClientReject:
		typ, code = "invalid_request_error", "invalid_request"
		if out.Status == http.StatusRequestEntityTooLarge {
			code = "context_length_exceeded"
		}
	default:
		// KindInternalError and any unclassified outcome: the shared message is
		// already wire-safe and the code stays generic.
		typ, code = "server_error", "internal_error"
		message = execerr.InternalWireMessage
	}
	return status, typ, code, message
}

func (WireErrors) WriteHookError(w http.ResponseWriter, err error) error {
	if se, ok := errors.AsType[*frontendpipe.StatusError](err); ok {
		writeWireError(w, se.HTTPStatus(), se.Type, se.Code, se.Message)
		return nil
	}
	writeWireError(w, http.StatusBadRequest, "invalid_request_error", "bad_request", "Invalid request")
	return nil
}
