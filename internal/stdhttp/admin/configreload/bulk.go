package configreload

import (
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func (h *Handler) handleBulkTerminate(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.guardTermination(w, r)
	if !ok {
		return
	}
	var result leglifecycle.TerminationResult
	outcome, reason := "rejected", "absent"
	defer func() {
		h.auditExecutionTermination(r.Context(), "management bulk call termination", result, reason, outcome,
			append([]any{"action", "bulk-terminate"}, grantAuditAttrs(grant, h.opts.AuthMode)...)...)
	}()
	terminator, ok := h.coord.(liveExecutionTerminator)
	if !ok {
		http.NotFound(w, r)
		return
	}
	filters, _, ok := parseCallFilters(r.URL.RawQuery)
	if !ok || filters.Has("limit") {
		writeCategory(w, http.StatusBadRequest, "invalid-filter")
		return
	}
	body := decodeTerminationBody[struct {
		Reason jsoncodec.RawMessage `json:"reason"`
	}](w, r)
	if body == nil {
		return
	}
	note, ok := parseTerminationReason(body.Reason)
	if !ok {
		writeCategory(w, http.StatusBadRequest, "invalid-reason")
		return
	}
	reason = terminationReasonCategory(note)
	var err error
	// Caller filters stay selectors, never authority: they intersect the
	// frozen grant on the same original observation. The delegated
	// conjunction is evaluated under the existing coordinator lock at
	// acceptance, so a filter matching nothing authorized is a miss.
	result, err = terminator.TerminateExecutions(r.Context(), func(call leglifecycle.LiveCall) bool {
		if !grantAuthorizesFacts(grant, call.LiveFacts) {
			return false
		}
		_, matches := matchingTurn(call, filters)
		return matches
	})
	var status int
	status, outcome = terminationOutcome(result.Scopes != 0, result.Partial, err)
	writeJSON(w, status, result)
}
