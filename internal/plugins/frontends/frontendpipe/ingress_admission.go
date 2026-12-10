package frontendpipe

import (
	"net/http"

	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// WithInferenceAdmission wraps only mounted inference operations. A predicate
// is needed for a shared prefix mount (Gemini); exact routes pass nil.
// Cancellation, non-POST requests and auxiliary routes never acquire a slot.
func WithInferenceAdmission(next http.Handler, wire WireErrors, matches func(string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admit := httpcontract.IngressAdmissionFromContext(r.Context())
		if admit == nil || r.Method != http.MethodPost || (matches != nil && !matches(r.URL.Path)) {
			next.ServeHTTP(w, r)
			return
		}
		receipt, ok := admitHTTP(w, r, admit, usagelimit.IngressInference, wire)
		if !ok {
			return
		}
		if receipt.Release != nil {
			defer receipt.Release()
		}
		if receipt.Accept != nil {
			r = r.WithContext(httpcontract.WithIngressAcceptance(r.Context(), receipt.Accept))
		}
		next.ServeHTTP(w, r)
	})
}

// AdmitHTTP uses the active frontend's existing denial renderer before any
// response commit. The caller owns release, including a failed upgrade.
func AdmitHTTP(w http.ResponseWriter, r *http.Request, operation usagelimit.IngressOperation, wire WireErrors) (usagelimit.IngressReceipt, bool) {
	admit := httpcontract.IngressAdmissionFromContext(r.Context())
	if admit == nil {
		return usagelimit.IngressReceipt{}, true
	}
	return admitHTTP(w, r, admit, operation, wire)
}

func admitHTTP(w http.ResponseWriter, r *http.Request, admit httpcontract.BoundIngressAdmission, operation usagelimit.IngressOperation, wire WireErrors) (usagelimit.IngressReceipt, bool) {
	receipt, err := admit(r.Context(), operation)
	if err != nil {
		// The admission owner records bounded refusals. Do not emit a second
		// per-refusal access log or a write-error log during saturation.
		out := execerr.ClassifyExecute(err)
		if out.Kind == execerr.KindLimitDenied || out.Kind == execerr.KindPolicyFailure {
			corehttp.MarkIngressRefusal(r.Context())
		}
		_ = wire.WriteExecuteError(w, out)
		return usagelimit.IngressReceipt{}, false
	}
	return receipt, true
}
