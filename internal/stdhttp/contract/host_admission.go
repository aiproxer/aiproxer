package contract

import "net/http"

// ControlRoute marks a mounted control-plane or cancellation handler. The
// actual ServeMux match, not a request-controlled path prefix, identifies it.
func ControlRoute(h http.Handler) http.Handler { return controlRoute{Handler: h} }

// ControlRouteWhen marks the supported control operation inside a shared mount.
func ControlRouteWhen(h http.Handler, match func(*http.Request) bool) http.Handler {
	return controlRoute{Handler: h, match: match}
}

type controlRoute struct {
	http.Handler
	match func(*http.Request) bool
}

// IsControlRoute identifies a mounted control route. With no request, only an
// unconditionally marked mount counts (for transferring a marker at assembly).
func IsControlRoute(h http.Handler, r *http.Request) bool {
	control, ok := h.(controlRoute)
	return ok && (control.match == nil || r != nil && control.match(r))
}
