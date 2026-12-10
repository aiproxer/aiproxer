package configreload

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const BackendsPath = "/backends"

var ErrBackendStateUnavailable = errors.New("backend admin state unavailable")

type BackendState struct {
	ID              string     `json:"id"`
	AdminState      string     `json:"admin_state"`
	Reason          string     `json:"reason,omitempty"`
	BreakerExcluded []string   `json:"breaker_excluded_model_keys"`
	PolicyExcluded  bool       `json:"policy_excluded"`
	PolicyExpiresAt *time.Time `json:"policy_expires_at,omitempty"`
}

type BackendPolicyExclusion struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at"`
	Present   bool      `json:"present"`
}

var (
	ErrInvalidBackendExclusion = errors.New("invalid backend exclusion")
	ErrBackendExclusionsFull   = errors.New("backend exclusion capacity reached")
)

// BackendExclusionRule is exactly one backend/logical-model pair or configured factory kind.
type BackendExclusionRule struct {
	Backend     string `json:"backend,omitempty"`
	Model       string `json:"model,omitempty"`
	FactoryKind string `json:"factory_kind,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type BackendExclusionList struct {
	Durability string                 `json:"durability"`
	Rules      []BackendExclusionRule `json:"rules"`
}

type backendStateManager interface {
	BackendStates(context.Context) ([]BackendState, error)
	SetBackendDisabled(context.Context, string, bool, string, string) (bool, error)
}

// backendBridgeTerminator is bound to the exact-scope operator withdrawal owner.
type backendBridgeTerminator interface {
	TerminateBackendBridges(context.Context, string) (leglifecycle.TerminationResult, error)
}

func (h *Handler) handleBackends(w http.ResponseWriter, r *http.Request) {
	manager, ok := h.coord.(backendStateManager)
	if !ok {
		http.NotFound(w, r)
		return
	}
	list := r.URL.Path == BackendsPath
	method := http.MethodPut
	if list {
		method = http.MethodGet
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpGlobalControl)
	if !ok || !h.browserGuard(w, r, list) {
		return
	}
	if list {
		rows, err := manager.BackendStates(r.Context())
		if err != nil {
			writeCategory(w, http.StatusServiceUnavailable, "generation-unavailable")
			return
		}
		writeJSON(w, http.StatusOK, rows)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, BackendsPath+"/"), "/")
	if len(parts) != 2 || parts[0] == "" || (parts[1] != "disable" && parts[1] != "enable") {
		http.NotFound(w, r)
		return
	}
	disabled := parts[1] == "disable"
	var body struct {
		Reason           string `json:"reason"`
		TerminateBridged bool   `json:"terminate_bridged"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(raw) > 4096 {
		writeCategory(w, http.StatusBadRequest, "invalid-body")
		return
	}
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
		ct := r.Header.Get("Content-Type")
		if !strings.HasPrefix(trimmed, "{") || (ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json")) {
			writeCategory(w, http.StatusBadRequest, "invalid-body")
			return
		}
		dec := jsoncodec.NewDecoder(strings.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
			writeCategory(w, http.StatusBadRequest, "invalid-body")
			return
		}
	}
	if len(body.Reason) > 256 || strings.ContainsFunc(body.Reason, unicode.IsControl) ||
		coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(body.Reason)}) != nil ||
		(!disabled && (body.Reason != "" || body.TerminateBridged)) {
		writeCategory(w, http.StatusBadRequest, "invalid-body")
		return
	}
	terminator, available := h.coord.(backendBridgeTerminator)
	if body.TerminateBridged && !available {
		writeCategory(w, http.StatusNotImplemented, "termination-unavailable")
		return
	}
	ctx := context.WithoutCancel(withAuditActor(r.Context(), grant))
	found, err := manager.SetBackendDisabled(ctx, parts[0], disabled, body.Reason, string(h.opts.AuthMode))
	if err != nil {
		category := "generation-unavailable"
		if errors.Is(err, ErrBackendStateUnavailable) {
			category = "admin-state-unavailable"
		}
		writeCategory(w, http.StatusServiceUnavailable, category)
		return
	}
	if !found {
		writeCategory(w, http.StatusNotFound, "unknown-backend")
		return
	}
	if body.TerminateBridged {
		result, err := terminator.TerminateBackendBridges(ctx, parts[0])
		if err != nil || result.Partial {
			writeJSON(w, http.StatusAccepted, result)
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeCategory(w, http.StatusOK, "updated")
}
