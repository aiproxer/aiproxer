package configreload

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/admin/policy"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const BackendExclusionsPath = BackendsPath + "/exclusions"

type backendExclusionManager interface {
	BackendExclusions(context.Context) (BackendExclusionList, error)
	SetBackendExclusion(context.Context, BackendExclusionRule, bool, string) (BackendExclusionList, bool, error)
}

// Valid checks exact scope keys and reason bounds for both HTTP and direct host callers.
func (rule BackendExclusionRule) Valid(disabled bool) bool {
	return policy.ValidBackendExclusion(rule.Backend, rule.Model, rule.FactoryKind, rule.Reason, disabled)
}

func (h *Handler) handleBackendExclusions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpGlobalControl)
	if !ok || !h.browserGuard(w, r, r.Method == http.MethodGet) {
		return
	}
	delegated, outcome := false, "rejected"
	defer func() {
		if !delegated {
			h.log.InfoContext(r.Context(), "admin_backend_exclusion",
				append(grantAuditAttrs(grant, h.opts.AuthMode), "action", "backend-exclusion", "outcome", outcome)...)
		}
	}()
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		writeCategory(w, http.StatusMethodNotAllowed, "method-not-allowed")
		return
	}
	manager, ok := h.coord.(backendExclusionManager)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeCategory(w, http.StatusBadRequest, "invalid-query")
		return
	}
	var list BackendExclusionList
	var err error
	if r.Method == http.MethodGet {
		list, err = manager.BackendExclusions(r.Context())
		outcome = "listed"
	} else {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			mediaType, _, ctErr := mime.ParseMediaType(ct)
			if ctErr != nil || mediaType != "application/json" {
				writeCategory(w, http.StatusBadRequest, "invalid-content-type")
				return
			}
		}
		rule, disabled, valid := decodeBackendExclusion(http.MaxBytesReader(w, r.Body, 4096))
		if !valid {
			writeCategory(w, http.StatusBadRequest, "invalid-body")
			return
		}
		var found bool
		delegated = true // The host audits mutation outcomes and safe accepted scope keys.
		list, found, err = manager.SetBackendExclusion(withAuditActor(r.Context(), grant), rule, disabled, string(h.opts.AuthMode))
		if err == nil && !found {
			writeCategory(w, http.StatusNotFound, "unknown-backend-scope")
			return
		}
	}
	switch {
	case errors.Is(err, ErrInvalidBackendExclusion):
		writeCategory(w, http.StatusBadRequest, "invalid-body")
	case errors.Is(err, ErrBackendExclusionsFull):
		writeCategory(w, http.StatusConflict, "exclusion-capacity")
	case err != nil:
		outcome = "unavailable"
		writeCategory(w, http.StatusServiceUnavailable, "generation-unavailable")
	default:
		writeJSON(w, http.StatusOK, list)
	}
}

func decodeBackendExclusion(body io.Reader) (BackendExclusionRule, bool, bool) {
	var rule BackendExclusionRule
	var disabled bool
	rawBody, err := io.ReadAll(body)
	if err != nil || !utf8.Valid(rawBody) {
		return rule, false, false
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(rawBody))
	if token, err := dec.Token(); err != nil || token != jsoncodec.Delim('{') {
		return rule, false, false
	}
	seen := make(map[string]bool, 5)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return rule, false, false
		}
		seen[key] = true
		var raw jsoncodec.RawMessage
		if dec.Decode(&raw) != nil {
			return rule, false, false
		}
		if key == "disabled" {
			if string(raw) != "true" && string(raw) != "false" {
				return rule, false, false
			}
			disabled = string(raw) == "true"
			continue
		}
		var value string
		if len(raw) == 0 || raw[0] != '"' || jsoncodec.Unmarshal(raw, &value) != nil {
			return rule, false, false
		}
		switch key {
		case "backend":
			rule.Backend = value
		case "model":
			rule.Model = value
		case "factory_kind":
			rule.FactoryKind = value
		case "reason":
			rule.Reason = value
		default:
			return rule, false, false
		}
	}
	if token, err := dec.Token(); err != nil || token != jsoncodec.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return rule, false, false
	}
	pair := seen["backend"] && seen["model"] && !seen["factory_kind"]
	kind := seen["factory_kind"] && !seen["backend"] && !seen["model"]
	return rule, disabled, seen["disabled"] && (pair || kind) && (disabled || !seen["reason"]) && rule.Valid(disabled)
}
