package configreload

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type liveTerminator interface {
	TerminateLineage(context.Context, string, func() error) (leglifecycle.TerminationResult, error)
}

// liveExecutionTerminator withdraws only the executions an attribution
// predicate matches; block controls use it instead of the lineage operation.
type liveExecutionTerminator interface {
	TerminateExecutions(context.Context, func(leglifecycle.LiveCall) bool) (leglifecycle.TerminationResult, error)
}

type sessionTerminator interface {
	TerminateSessionQualified(context.Context, leglifecycle.SessionBlockKey, string, time.Duration) (leglifecycle.TerminationResult, error)
}

func (h *Handler) handleTerminate(w http.ResponseWriter, r *http.Request) {
	grant, ok := h.guardTermination(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" || len(id) > 256 || r.URL.RawQuery != "" {
		writeCategory(w, http.StatusBadRequest, "invalid-target")
		return
	}
	body := decodeTerminationBody[struct {
		Reason       jsoncodec.RawMessage `json:"reason"`
		BlockSession bool                 `json:"block_session"`
		TTL          jsoncodec.RawMessage `json:"ttl"`
	}](w, r)
	if body == nil {
		return
	}
	note, ok := parseTerminationReason(body.Reason)
	if !ok {
		writeCategory(w, http.StatusBadRequest, "invalid-reason")
		return
	}
	var result leglifecycle.TerminationResult
	var err error
	if body.BlockSession {
		// Authorize the whole decoded operation before persistence or withdrawal.
		if !h.authorizeAdditional(w, r, grant, management.OpManageSessions) {
			return
		}
		session, ok := h.coord.(sessionTerminator)
		if !ok {
			writeCategory(w, http.StatusServiceUnavailable, "session-block-unavailable")
			return
		}
		ttl, valid := blockTTL(body.TTL)
		if !valid {
			writeCategory(w, http.StatusBadRequest, "invalid-ttl")
			return
		}
		result, err = session.TerminateSessionQualified(r.Context(), leglifecycle.SessionBlockKey{ALegID: id, Qualifier: grant.Scope}, strings.TrimSpace(note), ttl)
	} else {
		if body.TTL != nil {
			writeCategory(w, http.StatusBadRequest, "ttl-requires-session-block")
			return
		}
		if grant.Scope.Tenant.IsKnown() {
			// Delegated withdrawal constrains individual matching
			// observations under the existing lifecycle locks: ALegID AND
			// the grant on the same original observation. It never uses
			// the shared lineage unit, so a foreign sibling survives.
			executions, ok := h.coord.(liveExecutionTerminator)
			if !ok {
				http.NotFound(w, r)
				return
			}
			result, err = executions.TerminateExecutions(r.Context(), func(call leglifecycle.LiveCall) bool {
				return call.ALegID == id && grantAuthorizesFacts(grant, call.LiveFacts)
			})
		} else {
			terminator, ok := h.coord.(liveTerminator)
			if !ok {
				http.NotFound(w, r)
				return
			}
			result, err = terminator.TerminateLineage(r.Context(), id, nil)
		}
	}
	status, outcome := terminationOutcome(result.Scopes != 0, result.Partial, err)
	if result.Scopes == 0 {
		if errors.Is(err, leglifecycle.ErrSessionBlockCapacity) {
			status, outcome = http.StatusConflict, "block-capacity"
		} else if errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) {
			status, outcome = http.StatusServiceUnavailable, "unavailable-or-unknown"
		}
	}
	reason := terminationReasonCategory(note)
	// Only the generated A-leg ID shape is safe to retain for a miss.
	target := "unrecognized"
	if len(id) == 34 && strings.HasPrefix(id, "a_") {
		if _, err := hex.DecodeString(id[2:]); err == nil {
			target = id
		}
	}
	h.auditExecutionTermination(r.Context(), "management call termination", result, reason, outcome,
		append(grantAuditAttrs(grant, h.opts.AuthMode), "target_id", target)...)
	if errors.Is(err, leglifecycle.ErrSessionBlockUnavailable) {
		writeCategory(w, status, "admin-state-unavailable")
		return
	}
	writeJSON(w, status, result)
}

func (h *Handler) guardTermination(w http.ResponseWriter, r *http.Request) (management.Grant, bool) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpWithdrawCalls)
	if !ok || !h.browserGuard(w, r, false) {
		return management.Grant{}, false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return management.Grant{}, false
	}
	return grant, true
}

func terminationDecoder(w http.ResponseWriter, r *http.Request) *jsoncodec.Decoder {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeCategory(w, http.StatusUnsupportedMediaType, "invalid-content-type")
			return nil
		}
	}
	dec := jsoncodec.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	return dec
}

func decodeTerminationBody[T any](w http.ResponseWriter, r *http.Request) *T {
	dec := terminationDecoder(w, r)
	if dec == nil {
		return nil
	}
	var body *T
	if dec.Decode(&body) != nil || body == nil || dec.Decode(new(any)) != io.EOF {
		writeCategory(w, http.StatusBadRequest, "invalid-body")
		return nil
	}
	return body
}

func parseTerminationReason(raw jsoncodec.RawMessage) (string, bool) {
	var note string
	if len(raw) != 0 && (raw[0] != '"' || jsoncodec.Unmarshal(raw, &note) != nil || len(note) > 256) {
		return "", false
	}
	return note, true
}

func terminationReasonCategory(note string) string {
	if strings.TrimSpace(note) != "" {
		return "provided"
	}
	return "absent"
}

func terminationOutcome(accepted, partial bool, err error) (int, string) {
	switch {
	case !accepted && err != nil:
		return http.StatusServiceUnavailable, "not-accepted"
	case !accepted:
		return http.StatusNotFound, "missing"
	case partial || err != nil:
		return http.StatusAccepted, "partial"
	default:
		return http.StatusOK, "accepted"
	}
}

func (h *Handler) auditExecutionTermination(ctx context.Context, message string, result leglifecycle.TerminationResult, reason, outcome string, attrs ...any) {
	h.log.InfoContext(ctx, message, append(attrs,
		"a_leg_ids", result.ALegIDs[:min(len(result.ALegIDs), 32)], "a_leg_count", len(result.ALegIDs),
		"b_leg_ids", result.BLegIDs[:min(len(result.BLegIDs), 32)], "b_leg_count", len(result.BLegIDs),
		"reason_category", reason, "outcome", outcome, "scopes", result.Scopes,
	)...)
}
