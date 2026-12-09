package configreload

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const IPBlocksPath = "/blocks/ips"

type ipBlocksProvider interface {
	IPBlocks() *coregeoip.IPBlocks
}

type ipBlockMutator interface {
	PutIPBlock(context.Context, netip.Prefix, time.Duration, string) (coregeoip.IPBlock, error)
	DeleteIPBlock(context.Context, netip.Prefix) (removed, reasonSupplied bool, err error)
}

type ipBlockTerminator interface {
	TerminateIPBlock(context.Context, netip.Prefix) (leglifecycle.TerminationResult, error)
}

func (h *Handler) mountIPBlocks(mux *http.ServeMux) {
	if p, ok := h.coord.(ipBlocksProvider); ok && p.IPBlocks() != nil {
		handle := func(w http.ResponseWriter, r *http.Request) { h.handleIPBlocks(w, r, p.IPBlocks()) }
		mux.HandleFunc("GET "+IPBlocksPath, handle)
		mux.HandleFunc("PUT "+IPBlocksPath+"/{key}", handle)
		mux.HandleFunc("DELETE "+IPBlocksPath+"/{key}", handle)
	}
}

func (h *Handler) handleIPBlocks(w http.ResponseWriter, r *http.Request, blocks *coregeoip.IPBlocks) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpGlobalControl)
	if !ok || !h.browserGuard(w, r, r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		writeJSON(w, http.StatusOK, blocks.List())
		return
	}
	prefix, err := coregeoip.ParseIPBlock(r.PathValue("key"))
	if err != nil {
		h.auditIPBlock(grant, r.Method, netip.Prefix{}, "invalid-prefix", false)
		writeCategory(w, http.StatusBadRequest, "invalid-prefix")
		return
	}
	if r.Method == http.MethodDelete {
		var removed, reasonSupplied bool
		if mutations, ok := h.coord.(ipBlockMutator); ok {
			removed, reasonSupplied, err = mutations.DeleteIPBlock(r.Context(), prefix)
		} else {
			removed, reasonSupplied = blocks.Delete(prefix)
		}
		if err != nil {
			h.auditIPBlock(grant, r.Method, prefix, "unavailable", false)
			writeCategory(w, http.StatusServiceUnavailable, "admin-state-unavailable")
			return
		}
		if !removed {
			h.auditIPBlock(grant, r.Method, prefix, "not-found", false)
			writeCategory(w, http.StatusNotFound, "not-found")
			return
		}
		h.auditIPBlock(grant, r.Method, prefix, "removed", reasonSupplied)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var input struct {
		Reason        string               `json:"reason"`
		TTL           jsoncodec.RawMessage `json:"ttl"`
		TerminateLive bool                 `json:"terminate_live"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(body) > 4096 {
		h.auditIPBlock(grant, r.Method, prefix, "invalid-body", false)
		writeCategory(w, http.StatusBadRequest, "invalid-body")
		return
	}
	if text := strings.TrimSpace(string(body)); text != "" {
		dec := jsoncodec.NewDecoder(strings.NewReader(text))
		dec.DisallowUnknownFields()
		if !strings.HasPrefix(text, "{") || dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF {
			h.auditIPBlock(grant, r.Method, prefix, "invalid-body", false)
			writeCategory(w, http.StatusBadRequest, "invalid-body")
			return
		}
	}
	var ttl time.Duration
	if input.TTL != nil {
		var text string
		if jsoncodec.Unmarshal(input.TTL, &text) != nil {
			writeCategory(w, http.StatusBadRequest, "invalid-ttl")
			return
		}
		ttl, err = time.ParseDuration(text)
		if err != nil || ttl <= 0 {
			h.auditIPBlock(grant, r.Method, prefix, "invalid-ttl", input.Reason != "")
			writeCategory(w, http.StatusBadRequest, "invalid-ttl")
			return
		}
	}
	var row coregeoip.IPBlock
	if mutations, ok := h.coord.(ipBlockMutator); ok {
		row, err = mutations.PutIPBlock(r.Context(), prefix, ttl, input.Reason)
	} else {
		row, err = blocks.Put(prefix, ttl, input.Reason)
	}
	if err != nil {
		status := http.StatusBadRequest
		cat := "invalid-block"
		if errors.Is(err, coregeoip.ErrIPBlockCapacity) {
			status = http.StatusConflict
			cat = "block-capacity"
		} else if !errors.Is(err, coregeoip.ErrInvalidIPBlock) {
			h.auditIPBlock(grant, r.Method, prefix, "unavailable", input.Reason != "")
			writeCategory(w, http.StatusServiceUnavailable, "admin-state-unavailable")
			return
		}
		h.auditIPBlock(grant, r.Method, prefix, "rejected", input.Reason != "")
		writeCategory(w, status, cat)
		return
	}
	if !input.TerminateLive {
		h.auditIPBlock(grant, r.Method, prefix, "installed", input.Reason != "")
		writeJSON(w, http.StatusOK, row)
		return
	}
	var result leglifecycle.TerminationResult
	outcome := "installed"
	if t, ok := h.coord.(ipBlockTerminator); ok {
		result, err = t.TerminateIPBlock(context.WithoutCancel(r.Context()), prefix)
		if err != nil || result.Partial {
			outcome = "installed-termination-incomplete"
		}
	} else {
		outcome = "installed-termination-incomplete"
	}
	h.auditIPBlock(grant, r.Method, prefix, outcome, input.Reason != "")
	writeJSON(w, http.StatusOK, map[string]any{"rule": row, "termination": result, "outcome": outcome})
}

func (h *Handler) auditIPBlock(grant management.Grant, action string, prefix netip.Prefix, outcome string, hasReason bool) {
	if p, ok := h.coord.(interface{ Logger() *slog.Logger }); ok && p.Logger() != nil {
		p.Logger().Info("admin IP block mutation", append(grantAuditAttrs(grant, h.opts.AuthMode), "action", action, "prefix", prefix.String(), "outcome", outcome, "reason_supplied", hasReason)...)
	}
}
