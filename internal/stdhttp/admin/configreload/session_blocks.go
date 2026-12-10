package configreload

import (
	"context"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

const SessionBlocksPath = "/blocks/sessions"

type sessionBlockReader interface {
	SessionBlocks() []leglifecycle.SessionBlock
	RemoveSessionBlockQualified(leglifecycle.SessionBlockKey) bool
}

type sessionBlockMutator interface {
	DeleteSessionBlockQualified(context.Context, leglifecycle.SessionBlockKey) (bool, error)
}

type sessionRuleResponse struct {
	leglifecycle.SessionBlock
	RuleHandle string `json:"rule_handle,omitempty"`
}

func sessionResponse(block leglifecycle.SessionBlock) sessionRuleResponse {
	return sessionRuleResponse{SessionBlock: block, RuleHandle: (ruleSelector{kind: "session", id: block.ALegID, qualifier: block.Qualifier}).handle()}
}

func (h *Handler) handleSessionBlocks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpManageSessions)
	if !ok || !h.browserGuard(w, r, r.Method == http.MethodGet) {
		return
	}
	admin, ok := h.coord.(sessionBlockReader)
	if !ok {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		if r.URL.RawQuery != "" {
			writeCategory(w, 400, "invalid-target")
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
			return
		}
		blocks := []sessionRuleResponse{}
		for _, block := range admin.SessionBlocks() {
			if grant.Scope.Contains(block.Qualifier) {
				blocks = append(blocks, sessionResponse(block))
			}
		}
		writeJSON(w, http.StatusOK, blocks)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		if r.URL.RawQuery != "" {
			writeCategory(w, http.StatusBadRequest, "invalid-target")
		} else {
			w.Header().Set("Allow", "GET, DELETE")
			writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
		}
		return
	}
	selected, valid := selectRule(r.URL.RawQuery, "session", id, grant.Scope)
	if !valid {
		writeCategory(w, http.StatusBadRequest, "invalid-target")
		return
	}
	if !grant.Scope.Contains(selected.qualifier) {
		if r.Method == http.MethodDelete {
			h.auditRuleMutation(r, grant, "session-delete", "not-found")
		}
		writeCategory(w, http.StatusNotFound, "not-found")
		return
	}
	key := leglifecycle.SessionBlockKey{ALegID: id, Qualifier: selected.qualifier}
	switch r.Method {
	case http.MethodGet:
		for _, block := range admin.SessionBlocks() {
			if block.ALegID == id && block.Qualifier == key.Qualifier {
				writeJSON(w, http.StatusOK, sessionResponse(block))
				return
			}
		}
		writeCategory(w, http.StatusNotFound, "not-found")
	case http.MethodDelete:
		var removed bool
		if mutations, ok := h.coord.(sessionBlockMutator); ok {
			var err error
			removed, err = mutations.DeleteSessionBlockQualified(r.Context(), key)
			if err != nil {
				h.auditRuleMutation(r, grant, "session-delete", "unavailable-or-unknown")
				writeCategory(w, http.StatusServiceUnavailable, "admin-state-unavailable")
				return
			}
		} else {
			removed = admin.RemoveSessionBlockQualified(key)
		}
		if !removed {
			h.auditRuleMutation(r, grant, "session-delete", "not-found")
			writeCategory(w, http.StatusNotFound, "not-found")
			return
		}
		h.auditRuleMutation(r, grant, "session-delete", "removed")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
	}
}
