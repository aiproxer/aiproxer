package openairesponses

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type activeResponse struct {
	resource wireResponse
	output   func() []any
	cancel   func(context.Context) error
}

func (a *activeResponse) Cancel(ctx context.Context) error {
	return a.cancel(ctx)
}

func (h *Handler) activeTurns() *leglifecycle.ActiveTurns {
	if exec, ok := h.Exec.(interface {
		ActiveTurns() *leglifecycle.ActiveTurns
	}); ok {
		if turns := exec.ActiveTurns(); turns != nil {
			return turns
		}
	}
	return &h.localActiveTurns
}

func (h *Handler) trackResponse(ctx context.Context, resource wireResponse, output func() []any) func() {
	cancel := leglifecycle.TurnCancellationFromContext(ctx).Bound()
	if cancel == nil {
		return func() {}
	}
	return h.activeTurns().Register(resource.ID, &activeResponse{resource: resource, output: output, cancel: cancel})
}

func (h *Handler) serveCancel(ctx context.Context, w http.ResponseWriter, responseID string) {
	active, ok := h.activeTurns().Lookup(responseID).(*activeResponse)
	if !ok {
		h.writeCancelFailure(ctx, w, domain.ErrSessionNotFound)
		return
	}
	if err := active.Cancel(ctx); err != nil {
		h.writeCancelFailure(ctx, w, err)
		return
	}
	resource := active.resource
	resource.Status = "cancelled"
	resource.Output = active.output()
	w.Header().Set("Content-Type", "application/json")
	h.logWriteJSONErr(ctx, "write cancelled response failed", jsoncodec.NewEncoder(w).Encode(resource))
}

func (h *Handler) writeCancelFailure(ctx context.Context, w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrSessionNotFound) || errors.Is(err, leglifecycle.ErrTurnInactive) {
		h.logWriteJSONErr(ctx, "write error json failed", openaiwire.WriteErrorJSON(w, http.StatusNotFound,
			"cancellation target not found", "invalid_request_error", ""))
		return
	}
	diag.LogError(ctx, h.logger(), "cancel a-leg failed", diag.AttrOpts{}, err)
	h.logWriteJSONErr(ctx, "write error json failed", openaiwire.WriteErrorJSON(w, http.StatusInternalServerError, "internal error", "api_error", ""))
}

func responseIDFromCancelPath(path string) string {
	beforeCancel, ok := strings.CutSuffix(path, "/cancel")
	if !ok {
		return ""
	}
	lastSlash := strings.LastIndexByte(beforeCancel, '/')
	if lastSlash < 0 || !strings.HasSuffix(beforeCancel[:lastSlash], "/responses") {
		return ""
	}
	return beforeCancel[lastSlash+1:]
}
