package http

import (
	nethttp "net/http"
	"strings"
)

// CoarsePathGroup returns the first URL path segment as a bounded route family
// (e.g. "/v1/foo" -> "/v1", "/" -> "/"). Used for metrics, tracing span names, and access logs.
// A first segment outside the known route families buckets to "/other", so
// attacker-controlled paths cannot mint unbounded label values.
func CoarsePathGroup(path string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(path), "/"), "/")
	switch seg {
	case "":
		return "/"
	case "v1":
		return "/v1"
	case "v1beta":
		return "/v1beta"
	case "v1beta1":
		return "/v1beta1"
	case "admin":
		return "/admin"
	case "metrics":
		return "/metrics"
	case "debug":
		return "/debug"
	case "healthz":
		return "/healthz"
	case "readyz":
		return "/readyz"
	case "aip":
		return "/aip"
	case "upload":
		return "/upload"
	case "download":
		return "/download"
	case "openresponses":
		return "/openresponses"
	case "model-invocation-job":
		return "/model-invocation-job"
	case "model-invocation-jobs":
		return "/model-invocation-jobs"
	default:
		return "/other"
	}
}

// CoarseMethod returns the HTTP method as a bounded metric label value: a
// known verb unchanged, anything else "other".
func CoarseMethod(method string) string {
	switch method {
	case nethttp.MethodGet, nethttp.MethodHead, nethttp.MethodPost, nethttp.MethodPut,
		nethttp.MethodPatch, nethttp.MethodDelete, nethttp.MethodConnect,
		nethttp.MethodOptions, nethttp.MethodTrace:
		return method
	default:
		return "other"
	}
}
