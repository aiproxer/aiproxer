package configreload

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Handler serves management paths against a ReloadCoordinator and supported host capabilities.
type Handler struct {
	opts  Options
	coord ReloadCoordinator
	log   *slog.Logger
	// readFence bounds simultaneous session reads and watches for this
	// handler incarnation. It is immutable after construction and shared
	// by JSON session reads and watches; Task 6 installs a fresh
	// incarnation fence on successful Start after prior joins.
	readFence *sessionReadFence
}

// NewHandler constructs the management HTTP handler. opts must already Validate.
func NewHandler(opts Options, coord ReloadCoordinator) (*Handler, error) {
	if coord == nil {
		return nil, errors.New("configreload management: nil ReloadCoordinator")
	}
	resolved := opts.resolved()
	if err := resolved.Validate(); err != nil {
		return nil, err
	}
	h := &Handler{opts: resolved, coord: coord, log: slog.Default()}
	h.readFence = newSessionReadFence()
	return h, nil
}

// ServeHTTP routes the fixed management paths.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, PolicyAutomationPath) {
		h.handlePolicyAutomation(w, r)
		return
	}
	switch r.URL.Path {
	case ReloadPath:
		h.handleReload(w, r)
	case StatusPath:
		h.handleStatus(w, r)
	case CallsPath:
		h.handleCalls(w, r)
	case CallSessionsPath:
		h.handleCallSessions(w, r)
	case CallsWatchPath:
		h.handleCallsWatch(w, r)
	case BackendsPath:
		h.handleBackends(w, r)
	default:
		h.Mux().ServeHTTP(w, r)
	}
}

// Mux mounts the fixed management paths, guarding policy selectors before
// ServeMux can redirect a noncanonical path into a different selector.
func (h *Handler) Mux() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(ReloadPath, http.HandlerFunc(h.handleReload))
	mux.Handle(StatusPath, http.HandlerFunc(h.handleStatus))
	if _, ok := h.coord.(liveCallsReader); ok {
		mux.Handle(CallsPath, http.HandlerFunc(h.handleCalls))
	}
	if _, ok := h.coord.(callVisibilityReader); ok {
		mux.HandleFunc(CallSessionsPath, h.handleCallSessions)
		mux.HandleFunc(CallsWatchPath, h.handleCallsWatch)
	}
	if _, ok := h.coord.(liveTerminator); ok {
		mux.Handle(CallsPath+"/{id}/terminate", http.HandlerFunc(h.handleTerminate))
	}
	if _, ok := h.coord.(liveBLegTerminator); ok {
		mux.HandleFunc(CallsPath+"/{id}/b-legs/{b_leg_id}/terminate", h.handleBLegTerminate)
	}
	if _, ok := h.coord.(liveExecutionTerminator); ok {
		mux.HandleFunc(CallsPath+"/terminate", h.handleBulkTerminate)
	}
	if _, ok := h.coord.(identityBlockOwner); ok {
		mux.HandleFunc(PrincipalBlocksPath, h.handlePrincipalBlocks)
		mux.HandleFunc(PrincipalBlocksPath+"/", h.handlePrincipalBlocks)
	}

	h.mountIPBlocks(mux)
	mux.HandleFunc(PolicyAutomationPath, h.handlePolicyAutomation)
	mux.HandleFunc(PolicyAutomationPath+"/", h.handlePolicyAutomation)

	if _, ok := h.coord.(backendStateManager); ok {
		mux.HandleFunc(BackendsPath, h.handleBackends)
		mux.HandleFunc(BackendsPath+"/", h.handleBackends)
	}
	if _, ok := h.coord.(backendExclusionManager); ok {
		mux.HandleFunc(BackendExclusionsPath, h.handleBackendExclusions)
	}
	if _, ok := h.coord.(sessionBlockReader); ok {
		mux.HandleFunc(SessionBlocksPath, h.handleSessionBlocks)
		mux.HandleFunc(SessionBlocksPath+"/{id}", h.handleSessionBlocks)
	}
	if h.opts.ControlHandler != nil {
		mux.Handle("/", h.guardControlFallback(h.opts.ControlHandler))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, PolicyAutomationPath) {
			h.handlePolicyAutomation(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

const PolicyAutomationPath = "/policy/automation"

// PolicyAutomationHandler accepts only the protected controller's frozen grant.
// The projection retains the source service, never a Host or process facade.
type PolicyAutomationHandler func(http.ResponseWriter, *http.Request, management.Grant, ...BackendPolicyReader)

type policyAutomationProvider interface {
	PolicyAutomation() PolicyAutomationHandler
}

func (h *Handler) handlePolicyAutomation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpGlobalControl)
	if !ok || !h.browserGuard(w, r, r.Method == http.MethodGet) {
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.EscapedPath() != r.URL.Path {
		writeCategory(w, 400, "invalid-policy-selector")
		return
	}
	p, ok := h.coord.(policyAutomationProvider)
	if ok {
		if serve := p.PolicyAutomation(); serve != nil {
			reader, _ := h.coord.(BackendPolicyReader)
			serve(w, r, grant, reader)
			return
		}
	}
	writeCategory(w, 503, "policy-unavailable")
}

type sourceDefinitionDTO struct {
	URL             string   `json:"url"`
	Mode            string   `json:"mode"`
	RefreshInterval string   `json:"refresh_interval"`
	MaxStale        string   `json:"max_stale"`
	Countries       []string `json:"countries,omitempty"`
	PromotionTTL    string   `json:"promotion_ttl,omitempty"`
}

type promotionDTO struct {
	Prefix    string    `json:"prefix"`
	ExpiresAt time.Time `json:"expires_at"`
}

type sourceStateDTO struct {
	ID         string              `json:"id"`
	Definition sourceDefinitionDTO `json:"definition"`
	Actor      string              `json:"actor"`
	Status     string              `json:"status"`
	Pending    bool                `json:"pending"`
	Outcome    string              `json:"outcome,omitempty"`
	FreshUntil time.Time           `json:"fresh_until"`
	Prefixes   []string            `json:"prefixes"`
	Promotions []promotionDTO      `json:"promotions,omitempty"`
}

func sourceDTO(state policyautomation.SourceState) sourceStateDTO {
	prefixes := make([]string, 0, len(state.Prefixes))
	for _, prefix := range state.Prefixes {
		prefixes = append(prefixes, prefix.String())
	}
	var promotions []promotionDTO
	for _, rule := range state.Promotions {
		promotions = append(promotions, promotionDTO{Prefix: rule.Prefix.String(), ExpiresAt: rule.ExpiresAt})
	}
	ttl := ""
	if state.Definition.Mode == "geoip_hosts" {
		ttl = state.Definition.PromotionTTL.String()
	}
	return sourceStateDTO{ID: state.ID, Promotions: promotions, Definition: sourceDefinitionDTO{
		Countries: state.Definition.Countries, PromotionTTL: ttl,
		URL: state.Definition.URL, Mode: state.Definition.Mode,
		RefreshInterval: state.Definition.RefreshInterval.String(), MaxStale: state.Definition.MaxStale.String(),
	}, Actor: state.Actor, Status: state.Status, Pending: state.Pending, Outcome: state.Outcome, FreshUntil: state.FreshUntil, Prefixes: prefixes}
}

// NewPolicyAutomationHandler projects a process-owned service after its closer
// has been registered. HTTP/schema/security stay in this controller.
func NewPolicyAutomationHandler(service *policyautomation.Service) PolicyAutomationHandler {
	if service == nil {
		return nil
	}
	return func(w http.ResponseWriter, r *http.Request, grant management.Grant, readers ...BackendPolicyReader) {
		w.Header().Set("Cache-Control", "no-store")
		if !grant.Valid() || grant.Scope != (scope.Qualifier{}) {
			writeCategory(w, 403, "forbidden")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.EscapedPath() != r.URL.Path {
			writeCategory(w, 400, "invalid-policy-selector")
			return
		}
		var reader BackendPolicyReader
		if len(readers) != 0 {
			reader = readers[0]
		}
		if strings.HasPrefix(r.URL.Path, PolicyAutomationPath+"/windows") {
			servePolicyWindows(service, w, r, grant, reader)
			return
		}
		servePolicyAutomation(service, w, r, grant, reader)
	}
}

func servePolicyAutomation(service *policyautomation.Service, w http.ResponseWriter, r *http.Request, grant management.Grant, reader BackendPolicyReader) {
	const sources = PolicyAutomationPath + "/sources"
	id := strings.TrimPrefix(r.URL.Path, sources+"/")
	collection := r.URL.Path == PolicyAutomationPath || r.URL.Path == sources
	if !collection && (!strings.HasPrefix(r.URL.Path, sources+"/") || !scope.IsSafeScopeID(id) || id == "." || id == ".." || coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(id)}) != nil) {
		writeCategory(w, 400, "invalid-policy-selector")
		return
	}
	if r.Method != http.MethodGet && (collection || r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		w.Header().Set("Allow", "GET")
		if !collection {
			w.Header().Set("Allow", "GET, PUT, DELETE")
		}
		writeCategory(w, 405, "method-not-allowed")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || r.Method != http.MethodPut && len(raw) != 0 {
		writeCategory(w, 400, "invalid-policy-body")
		return
	}
	if r.Method == http.MethodPut {
		definition, ok := decodeSourceDefinition(raw)
		if !ok {
			writeCategory(w, 400, "invalid-policy-body")
			return
		}
		state, err := service.PutSource(r.Context(), id, definition, grant)
		if err != nil {
			writePolicyError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, sourceDTO(state))
		return
	}
	if r.Method == http.MethodDelete {
		removed, err := service.DeleteSource(r.Context(), id, grant)
		if err != nil {
			writePolicyError(w, err)
			return
		}
		if !removed {
			writeCategory(w, 404, "source-not-found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	state := service.Snapshot()
	rows := make([]sourceStateDTO, 0, len(state.Sources))
	for _, source := range state.Sources {
		row := sourceDTO(source)
		if !collection && row.ID == id {
			writeJSON(w, 200, row)
			return
		}
		rows = append(rows, row)
	}
	if !collection {
		writeCategory(w, 404, "source-not-found")
		return
	}
	if r.URL.Path == sources {
		writeJSON(w, 200, rows)
		return
	}
	writeJSON(w, 200, struct {
		Lifetime            string           `json:"lifetime"`
		Closed              bool             `json:"closed"`
		Outcome             string           `json:"outcome,omitempty"`
		MaxSources          int              `json:"max_sources"`
		MaxPrefixes         int              `json:"max_automatic_prefixes"`
		MaxWindows          int              `json:"max_windows"`
		MaxWindowTargets    int              `json:"max_window_targets"`
		MaxAutomaticTargets int              `json:"max_automatic_targets_per_family"`
		Sources             []sourceStateDTO `json:"sources"`
		Windows             []windowStateDTO `json:"windows"`
	}{state.Lifetime, state.Closed, state.Outcome, policyautomation.MaxSources, policyautomation.MaxAutomaticPrefixes, policyautomation.MaxWindows, policyautomation.MaxWindowTargets, policyautomation.MaxAutomaticTargets, rows, windowDTOs(r, state.Windows, reader, service.Now)})
}

func decodeSourceDefinition(raw []byte) (policyautomation.SourceDefinition, bool) {
	if _, err := jsonshape.Preflight(raw, jsonshape.Limits{MaxBytes: 4096, RejectDuplicateNames: true}.Normalized(jsonshape.RequestEnvelopeLimits())); err != nil {
		return policyautomation.SourceDefinition{}, false
	}
	var fields map[string]jsoncodec.RawMessage
	var in sourceDefinitionDTO
	if jsoncodec.Unmarshal(raw, &fields) != nil || fields == nil || jsoncodec.Unmarshal(raw, &in) != nil {
		return policyautomation.SourceDefinition{}, false
	}
	for name := range fields {
		switch name {
		case "url", "mode", "refresh_interval", "max_stale", "countries", "promotion_ttl":
		default:
			return policyautomation.SourceDefinition{}, false
		}
	}
	var ttl time.Duration
	if in.Mode == "geoip_hosts" {
		var err error
		ttl, err = time.ParseDuration(in.PromotionTTL)
		if err != nil {
			return policyautomation.SourceDefinition{}, false
		}
	} else if fields["countries"] != nil || fields["promotion_ttl"] != nil {
		return policyautomation.SourceDefinition{}, false
	}
	refresh, e1 := time.ParseDuration(in.RefreshInterval)
	stale, e2 := time.ParseDuration(in.MaxStale)
	return policyautomation.SourceDefinition{URL: in.URL, Mode: in.Mode, RefreshInterval: refresh, MaxStale: stale, Countries: in.Countries, PromotionTTL: ttl}, e1 == nil && e2 == nil
}

func writePolicyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, policyautomation.ErrInvalidWindow):
		writeCategory(w, 400, "invalid-window")
	case errors.Is(err, policyautomation.ErrWindowCapacity):
		writeCategory(w, 409, "window-capacity")
	case errors.Is(err, policyautomation.ErrInvalidSource):
		writeCategory(w, 400, "invalid-source")
	case errors.Is(err, policyautomation.ErrSourceCapacity):
		writeCategory(w, 409, "source-capacity")
	case errors.Is(err, management.ErrForbidden):
		writeCategory(w, 403, "forbidden")
	default:
		writeCategory(w, 503, "policy-unavailable")
	}
}

// BackendPolicyReader is consumed synchronously by the protected controller,
// after authorization and mutation. Neither the projection nor Service retains it.
type BackendPolicyReader interface {
	BackendPolicyExclusions(context.Context) ([]BackendPolicyExclusion, error)
}

type windowIdentityDTO struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	Tenant     string `json:"tenant,omitempty"`
	Department string `json:"department,omitempty"`
}
type windowSessionDTO struct {
	ID         string `json:"id"`
	Tenant     string `json:"tenant,omitempty"`
	Department string `json:"department,omitempty"`
}
type windowDefinitionDTO struct {
	Start      time.Time           `json:"start"`
	End        time.Time           `json:"end"`
	Identities []windowIdentityDTO `json:"identities,omitempty"`
	Sessions   []windowSessionDTO  `json:"sessions,omitempty"`
	Backends   []string            `json:"backends,omitempty"`
}
type windowBackendDTO struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}
type windowStateDTO struct {
	ID         string              `json:"id"`
	Definition windowDefinitionDTO `json:"definition"`
	Actor      string              `json:"actor"`
	Status     string              `json:"status"`
	Outcome    string              `json:"outcome,omitempty"`
	Applied    bool                `json:"applied"`
	Backends   []windowBackendDTO  `json:"backends"`
}

func windowDTO(in policyautomation.WindowState, rows []BackendPolicyExclusion, available bool, asOf time.Time) windowStateDTO {
	d := in.Definition
	if in.Outcome == "" && in.Status != "expired" && !asOf.Before(d.End) {
		// The admission owners already stopped at the absolute end, so report
		// the expiry even when the recorded status predates the periodic
		// reevaluation or the inventory read straddled the deadline.
		in.Status, in.Applied = "expired", false
	}
	out := windowStateDTO{ID: in.ID, Actor: in.Actor, Status: in.Status, Outcome: in.Outcome, Applied: in.Applied, Definition: windowDefinitionDTO{Start: d.Start, End: d.End, Backends: d.Backends}, Backends: []windowBackendDTO{}}
	for _, key := range d.Identities {
		out.Definition.Identities = append(out.Definition.Identities, windowIdentityDTO{Kind: key.Kind, ID: key.ID, Tenant: key.Qualifier.Tenant.Value, Department: key.Qualifier.Department.Value})
	}
	for _, key := range d.Sessions {
		out.Definition.Sessions = append(out.Definition.Sessions, windowSessionDTO{ID: key.ID, Tenant: key.Qualifier.Tenant.Value, Department: key.Qualifier.Department.Value})
	}
	for _, id := range d.Backends {
		status := "unobserved"
		if !available {
			status = "unavailable"
		} else {
			for _, row := range rows {
				if row.ID == id && !row.ExpiresAt.Before(d.End) {
					status = "missing"
					if row.Present {
						status = "active"
					}
					break
				}
			}
		}
		// Inactive definitions have no inventory row of their own; overlapping
		// active intent cannot certify their future applicability either.
		if !in.Applied || in.Status == "scheduled" || in.Status == "expired" {
			status = "unobserved"
		}
		if in.Applied && (status == "unavailable" || status == "unobserved") && out.Outcome == "" {
			out.Status, out.Outcome = "degraded", "backend-unavailable"
		}
		out.Backends = append(out.Backends, windowBackendDTO{ID: id, Status: status})
	}
	return out
}

func windowDTOs(r *http.Request, states []policyautomation.WindowState, reader BackendPolicyReader, now func() time.Time) []windowStateDTO {
	var rows []BackendPolicyExclusion
	available := false
	if reader != nil && slices.ContainsFunc(states, func(w policyautomation.WindowState) bool { return w.Applied && len(w.Definition.Backends) > 0 }) {
		var err error
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		rows, err = reader.BackendPolicyExclusions(ctx)
		available = err == nil
	}
	// Read the evaluation clock after the inventory observation: a slow read
	// can straddle a window end, and the status must report that expiry.
	asOf := time.Now()
	if now != nil {
		asOf = now()
	}
	out := make([]windowStateDTO, 0, len(states))
	for _, state := range states {
		out = append(out, windowDTO(state, rows, available, asOf))
	}
	return out
}

func servePolicyWindows(service *policyautomation.Service, w http.ResponseWriter, r *http.Request, grant management.Grant, reader BackendPolicyReader) {
	const path = PolicyAutomationPath + "/windows"
	collection := r.URL.Path == path
	id := strings.TrimPrefix(r.URL.Path, path+"/")
	if !collection && (!strings.HasPrefix(r.URL.Path, path+"/") || !scope.IsSafeScopeID(id) || id == "." || id == ".." || coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(id)}) != nil) {
		writeCategory(w, 400, "invalid-policy-selector")
		return
	}
	if r.Method != http.MethodGet && (collection || r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		w.Header().Set("Allow", "GET")
		if !collection {
			w.Header().Set("Allow", "GET, PUT, DELETE")
		}
		writeCategory(w, 405, "method-not-allowed")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || r.Method != http.MethodPut && len(raw) != 0 {
		writeCategory(w, 400, "invalid-policy-body")
		return
	}
	if r.Method == http.MethodPut {
		definition, ok := decodeWindowDefinition(raw)
		if !ok {
			writeCategory(w, 400, "invalid-policy-body")
			return
		}
		state, err := service.PutWindow(r.Context(), id, definition, grant)
		if err != nil {
			writePolicyError(w, err)
			return
		}
		writeJSON(w, 200, windowDTOs(r, []policyautomation.WindowState{state}, reader, service.Now)[0])
		return
	}
	if r.Method == http.MethodDelete {
		removed, err := service.DeleteWindow(r.Context(), id, grant)
		if err != nil {
			writePolicyError(w, err)
			return
		}
		if !removed {
			writeCategory(w, 404, "window-not-found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	states := service.Snapshot().Windows
	if !collection {
		for _, state := range states {
			if state.ID == id {
				writeJSON(w, 200, windowDTOs(r, []policyautomation.WindowState{state}, reader, service.Now)[0])
				return
			}
		}
		writeCategory(w, 404, "window-not-found")
		return
	}
	writeJSON(w, 200, windowDTOs(r, states, reader, service.Now))
}

func windowFields(raw []byte, allowed ...string) (map[string]jsoncodec.RawMessage, bool) {
	var fields map[string]jsoncodec.RawMessage
	if jsoncodec.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return nil, false
		}
	}
	return fields, true
}

func windowQualifier(fields map[string]jsoncodec.RawMessage) (scope.Qualifier, bool) {
	var q scope.Qualifier
	for _, name := range []string{"tenant", "department"} {
		if raw, ok := fields[name]; ok {
			var id string
			if jsoncodec.Unmarshal(raw, &id) != nil || !scope.IsSafeScopeID(id) {
				return q, false
			}
			if name == "tenant" {
				q.Tenant = scope.Known(id)
			} else {
				q.Department = scope.Known(id)
			}
		}
	}
	return q, q.Valid() && coreauth.SanitizeScope(scope.PrincipalScopeView{TenantID: q.Tenant, DepartmentID: q.Department}) == nil
}

func decodeWindowDefinition(raw []byte) (policyautomation.WindowDefinition, bool) {
	var out policyautomation.WindowDefinition
	if _, err := jsonshape.Preflight(raw, jsonshape.Limits{MaxBytes: 4096, RejectDuplicateNames: true}.Normalized(jsonshape.RequestEnvelopeLimits())); err != nil {
		return out, false
	}
	if _, ok := windowFields(raw, "start", "end", "identities", "sessions", "backends"); !ok {
		return out, false
	}
	var in struct {
		Start      string                 `json:"start"`
		End        string                 `json:"end"`
		Identities []jsoncodec.RawMessage `json:"identities"`
		Sessions   []jsoncodec.RawMessage `json:"sessions"`
		Backends   []string               `json:"backends"`
	}
	if jsoncodec.Unmarshal(raw, &in) != nil {
		return out, false
	}
	var err error
	out.Start, err = time.Parse(time.RFC3339, in.Start)
	if err != nil {
		return out, false
	}
	out.End, err = time.Parse(time.RFC3339, in.End)
	if err != nil {
		return out, false
	}
	for _, raw := range in.Identities {
		fields, ok := windowFields(raw, "kind", "id", "tenant", "department")
		if !ok {
			return out, false
		}
		var key windowIdentityDTO
		if jsoncodec.Unmarshal(raw, &key) != nil {
			return out, false
		}
		q, ok := windowQualifier(fields)
		if !ok || !(coreauth.BlockKey{Kind: coreauth.BlockKind(key.Kind), ID: key.ID, Qualifier: q}).Valid() {
			return out, false
		}
		out.Identities = append(out.Identities, policyautomation.IdentityTarget{Kind: key.Kind, ID: key.ID, Qualifier: q})
	}
	for _, raw := range in.Sessions {
		fields, ok := windowFields(raw, "id", "tenant", "department")
		if !ok {
			return out, false
		}
		var key windowSessionDTO
		if jsoncodec.Unmarshal(raw, &key) != nil || key.ID == "" || strings.TrimSpace(key.ID) != key.ID || strings.ContainsFunc(key.ID, unicode.IsControl) || coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(key.ID)}) != nil {
			return out, false
		}
		q, ok := windowQualifier(fields)
		if !ok {
			return out, false
		}
		out.Sessions = append(out.Sessions, policyautomation.SessionTarget{ID: key.ID, Qualifier: q})
	}
	for _, id := range in.Backends {
		if id == "" || len(id) > 256 || !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) || coreauth.SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(id)}) != nil {
			return out, false
		}
	}
	out.Backends = in.Backends
	return out, true
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := h.authorizeOp(w, r, management.OpGlobalControl); !ok || !h.browserGuard(w, r, true) {
		return
	}
	writeJSON(w, http.StatusOK, statusDTO(h.coord.Status(), h.coord.FixedSourcePath()))
}

func (h *Handler) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		// Preflight never authorizes and never triggers reload (req 12.7).
		writeCategory(w, http.StatusForbidden, "preflight-rejected")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := h.authorizeOp(w, r, management.OpGlobalControl); !ok || !h.browserGuard(w, r, false) {
		return
	}
	if err := h.validateBody(r); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, ResultDTO{
			Category:       string(sdkreload.ResultInvalid),
			ReasonCategory: err.Error(),
		})
		return
	}
	// Fixed source only: coordinator re-reads the startup path (req 1.7, 12.4).
	// Host-owned context: client cancel must not abort an accepted attempt (req 12.9).
	hostCtx := context.WithoutCancel(r.Context())
	if hostCtx == nil {
		hostCtx = context.Background()
	}
	res := h.coord.Reload(hostCtx, sdkreload.Trigger{
		Kind:       sdkreload.TriggerAPI,
		AcceptedAt: time.Now().UTC(),
		SafeActor:  "management-api",
	})
	writeJSON(w, HTTPStatusFor(res.Category), resultDTO(res))
}

func (h *Handler) validateBody(r *http.Request) error {
	ct := r.Header.Get("Content-Type")
	limit := h.opts.MaxBodyBytes
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return errors.New("body-read-failed")
	}
	if int64(len(body)) > limit {
		return errors.New("body-too-large")
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil
	}
	if ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		return errors.New("wrong-content-type")
	}
	var obj map[string]jsoncodec.RawMessage
	if err := jsoncodec.Unmarshal(body, &obj); err != nil {
		return errors.New("invalid-json")
	}
	if len(obj) == 0 {
		return nil
	}
	for _, k := range []string{"path", "config", "yaml", "url", "source", "command", "plugin", "install"} {
		if _, ok := obj[k]; ok {
			return errors.New("source-override-forbidden")
		}
	}
	return errors.New("non-empty-body")
}
