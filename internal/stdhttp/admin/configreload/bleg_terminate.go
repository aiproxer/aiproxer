package configreload

import (
	"context"
	"io"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type liveBLegTerminator interface {
	TerminateBLeg(context.Context, string, string) (leglifecycle.BLegTerminationResult, error)
}

// liveBLegQualifiedTerminator withdraws a selected B-leg only for the
// observation that owns it and satisfies a caller predicate, resolved and
// validated under the existing coordinator and lifecycle locks. A
// coordinator without it fails a delegated selected withdrawal closed.
type liveBLegQualifiedTerminator interface {
	TerminateBLegQualified(context.Context, string, string, func(leglifecycle.LiveCall) bool) (leglifecycle.BLegTerminationResult, error)
}

func (h *Handler) handleBLegTerminate(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.guardTermination(w, r)
	if !ok {
		return
	}
	var result leglifecycle.BLegTerminationResult
	outcome, reason := "rejected", "absent"
	defer func() {
		h.log.InfoContext(r.Context(), "management b-leg termination",
			append(append([]any{"action", "terminate-b-leg"}, grantAuditAttrs(grant, h.opts.AuthMode)...),
				"a_leg_id", result.ALegID, "b_leg_id", result.BLegID,
				"reason_category", reason, "outcome", outcome)...,
		)
	}()
	terminator, ok := h.coord.(liveBLegTerminator)
	if !ok {
		http.NotFound(w, r)
		return
	}
	aID, bID := r.PathValue("id"), r.PathValue("b_leg_id")
	if aID == "" || bID == "" || len(aID) > 256 || len(bID) > 256 || r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeCategory(w, http.StatusBadRequest, "invalid-target")
		return
	}
	dec := terminationDecoder(w, r)
	if dec == nil {
		return
	}
	note, valid := decodeTerminationReason(dec)
	if !valid {
		writeCategory(w, http.StatusBadRequest, "invalid-body")
		return
	}
	reason = terminationReasonCategory(note)
	var err error
	if grant.Scope.Tenant.IsKnown() {
		// Delegated selected withdrawal resolves the actual owner of
		// (ALegID, BLegID) and validates the grant against that owner's
		// own original facts in the same critical section as the
		// withdrawal. Ambiguity across distinct owners is a miss.
		qualified, ok := h.coord.(liveBLegQualifiedTerminator)
		if !ok {
			http.NotFound(w, r)
			return
		}
		result, err = qualified.TerminateBLegQualified(r.Context(), aID, bID, func(call leglifecycle.LiveCall) bool {
			return grantAuthorizesFacts(grant, call.LiveFacts)
		})
	} else {
		result, err = terminator.TerminateBLeg(r.Context(), aID, bID)
	}
	var status int
	status, outcome = terminationOutcome(result.Accepted, result.Partial, err)
	if !result.Accepted {
		result = leglifecycle.BLegTerminationResult{}
	}
	writeJSON(w, status, result)
}

func decodeTerminationReason(dec *jsoncodec.Decoder) (string, bool) {
	if token, err := dec.Token(); err != nil || token != jsoncodec.Delim('{') {
		return "", false
	}
	var raw jsoncodec.RawMessage
	for dec.More() {
		token, err := dec.Token()
		if err != nil || token != "reason" || raw != nil || dec.Decode(&raw) != nil {
			return "", false
		}
	}
	if token, err := dec.Token(); err != nil || token != jsoncodec.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return "", false
	}
	return parseTerminationReason(raw)
}
