package gemini

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type wireAPIError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []any  `json:"details,omitempty"`
	} `json:"error"`
}

// WriteErrorJSON writes a Google-style JSON error for generateContent failures.
// Status strings are derived from the HTTP status code.
func WriteErrorJSON(w http.ResponseWriter, status int, message string) error {
	return WriteErrorJSONWithStatus(w, status, message, googleStatusFromHTTP(status))
}

// WriteErrorJSONWithStatus writes a Google-style JSON error with an explicit RPC status string.
func WriteErrorJSONWithStatus(w http.ResponseWriter, status int, message, googleStatus string) error {
	return writeAPIError(w, newAPIError(status, message, googleStatus))
}

func writeAPIError(w http.ResponseWriter, we wireAPIError) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(we.Error.Code)
	return jsoncodec.NewEncoder(w).Encode(we)
}

func newAPIError(status int, message, googleStatus string) wireAPIError {
	var we wireAPIError
	we.Error.Code = status
	we.Error.Message = message
	if googleStatus == "" {
		googleStatus = googleStatusFromHTTP(status)
	}
	we.Error.Status = googleStatus
	return we
}

func executeAPIError(out execerr.Outcome) wireAPIError {
	status, message, rpcStatus := frontendpipe.MapGeminiExecuteError(out)
	we := newAPIError(status, message, rpcStatus)
	if out.Kind == execerr.KindLimitDenied {
		we.Error.Details = limitRPCDetails(out.LimitDenial.Details(), message)
	}
	return we
}

// Fixed Google RPC Any JSON projections. QuotaValue uses a decimal string so
// present zero is emitted while an absent quantity is omitted.
type quotaViolation struct {
	Subject     string `json:"subject,omitempty"`
	Description string `json:"description"`
	QuotaMetric string `json:"quotaMetric,omitempty"`
	QuotaID     string `json:"quotaId,omitempty"`
	QuotaValue  string `json:"quotaValue,omitempty"`
}

type quotaFailure struct {
	Type       string            `json:"@type"`
	Violations [1]quotaViolation `json:"violations"`
}

type limitErrorMetadata struct {
	Scope              string `json:"scope,omitempty"`
	ModelScope         string `json:"model_scope,omitempty"`
	Origin             string `json:"origin,omitempty"`
	Unit               string `json:"unit,omitempty"`
	Metric             string `json:"metric,omitempty"`
	Currency           string `json:"currency,omitempty"`
	RollingSeconds     string `json:"rolling_seconds,omitempty"`
	CalendarPeriod     string `json:"calendar_period,omitempty"`
	Timezone           string `json:"timezone,omitempty"`
	Observed           string `json:"observed,omitempty"`
	MeasurementQuality string `json:"measurement_quality,omitempty"`
	RetryEstimated     string `json:"retry_estimated,omitempty"`
	Advice             string `json:"advice,omitempty"`
}

type limitErrorInfo struct {
	Type     string             `json:"@type"`
	Domain   string             `json:"domain"`
	Reason   string             `json:"reason"`
	Metadata limitErrorMetadata `json:"metadata,omitzero"`
}

type retryInfo struct {
	Type       string `json:"@type"`
	RetryDelay string `json:"retryDelay"`
}

func limitRPCDetails(d aipapi.LimitDenialDetails, message string) []any {
	details := make([]any, 0, 3)
	if d.Class == aipapi.LimitClassCaller {
		violation := quotaViolation{
			Subject: string(d.Scope), Description: message, QuotaMetric: string(d.Metric), QuotaID: d.PublicLimitID,
		}
		if d.ThresholdPresent {
			violation.QuotaValue = strconv.FormatInt(d.Threshold, 10)
		}
		details = append(details, quotaFailure{
			Type: "type.googleapis.com/google.rpc.QuotaFailure", Violations: [1]quotaViolation{violation},
		})
	}
	metadata := limitErrorMetadata{
		Scope: string(d.Scope), ModelScope: d.ModelScope, Origin: string(d.Origin), Unit: string(d.Unit), Metric: string(d.Metric),
		CalendarPeriod: string(d.CalendarPeriod), Timezone: d.Timezone, Advice: string(d.Advice), Currency: d.Currency,
	}
	if d.RollingSeconds > 0 {
		metadata.RollingSeconds = strconv.FormatInt(d.RollingSeconds, 10)
	}
	if d.ObservedPresent {
		metadata.Observed = strconv.FormatInt(d.Observed, 10)
		metadata.MeasurementQuality = string(d.MeasurementQuality)
	}
	if d.RetryEstimated {
		metadata.RetryEstimated = "true"
	}
	details = append(details, limitErrorInfo{
		Type: "type.googleapis.com/google.rpc.ErrorInfo", Domain: "aiproxer", Reason: strings.ToUpper(string(d.Reason)), Metadata: metadata,
	})
	if d.RetryAfterSeconds > 0 {
		details = append(details, retryInfo{
			Type: "type.googleapis.com/google.rpc.RetryInfo", RetryDelay: strconv.FormatInt(d.RetryAfterSeconds, 10) + "s",
		})
	}
	return details
}

func googleStatusFromHTTP(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case status == http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case status == http.StatusForbidden:
		return "PERMISSION_DENIED"
	case status == http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case status >= 500:
		return "INTERNAL"
	default:
		return "UNKNOWN"
	}
}
