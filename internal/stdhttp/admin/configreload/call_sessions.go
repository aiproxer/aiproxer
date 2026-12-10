package configreload

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	CallSessionsPath = CallsPath + "/sessions"
	sessionPageBytes = 2 << 20
)

type callVisibilityReader interface {
	CallVisibility(context.Context, bool) (leglifecycle.VisibilityView, error)
}

type sessionPage struct {
	Scope           string            `json:"scope"`
	Coverage        string            `json:"coverage"`
	Status          string            `json:"status"`
	AsOf            time.Time         `json:"as_of"`
	Truncated       bool              `json:"truncated"`
	ActivityUnknown bool              `json:"activity_unknown"`
	Instances       []sessionInstance `json:"instances"`
	Sessions        []sessionRow      `json:"sessions"`
}
type sessionInstance struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	AgeMS    int64  `json:"age_ms"`
	Status   string `json:"status"`
}
type sessionTurn struct {
	callTurn
	Source                 string     `json:"source"`
	ObservationID          uint64     `json:"observation_id"`
	EndedAt                *time.Time `json:"ended_at,omitempty"`
	CandidatesLastObserved bool       `json:"candidates_last_observed"`
	Truncated              bool       `json:"truncated"`
	Redacted               bool       `json:"redacted"`
	TenantKnown            bool       `json:"tenant_known"`
	DepartmentKnown        bool       `json:"department_known"`
}
type sessionRow struct {
	ALegID         string        `json:"a_leg_id"`
	Activity       string        `json:"activity"`
	Attribution    string        `json:"attribution"`
	LastActivityAt time.Time     `json:"last_activity_at"`
	EndedAt        *time.Time    `json:"ended_at,omitempty"`
	Turns          []sessionTurn `json:"turns"`
	key            sessionKey
}
type sessionKey struct {
	Scope         [8]string // A-leg, frontend and admitted scope/presence; never client labels
	Source        string    // only unknown-attribution observations are source-local
	ObservationID uint64
}

func parseSessionFilters(raw string) (url.Values, int, string, string, bool) {
	if len(raw) > 4096 {
		return nil, 0, "", "", false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, 0, "", "", false
	}
	view, scope, aleg := "active", "local", ""
	for _, key := range []string{"view", "scope", "a_leg_id"} {
		values, exists := q[key]
		if !exists {
			continue
		}
		if len(values) != 1 || values[0] == "" || len(values[0]) > 512 || !utf8.ValidString(values[0]) || strings.ContainsFunc(values[0], unicode.IsControl) {
			return nil, 0, "", "", false
		}
		switch key {
		case "view":
			view = values[0]
		case "scope":
			scope = values[0]
		case "a_leg_id":
			aleg = values[0]
		}
		delete(q, key)
	}
	if view != "active" && view != "recent" && view != "idle" || scope != "local" && scope != "cluster" {
		return nil, 0, "", "", false
	}
	filters, limit, ok := parseReadCallFilters(q.Encode())
	if ok && aleg != "" {
		filters.Set("a_leg_id", aleg)
	}
	return filters, limit, view, scope, ok
}

func (h *Handler) handleCallSessions(w http.ResponseWriter, r *http.Request) {
	reader, ok := h.coord.(callVisibilityReader)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpReadCalls)
	if !ok || !h.browserGuard(w, r, true) {
		return
	}
	q, limit, view, scope, ok := parseSessionFilters(r.URL.RawQuery)
	if !ok {
		writeCategory(w, http.StatusBadRequest, "invalid-filter")
		return
	}
	if _, explicit := r.URL.Query()["scope"]; !explicit {
		if configured, ok := h.coord.(interface{ ClusterVisibilityConfigured() bool }); ok && configured.ClusterVisibilityConfigured() {
			scope = "cluster"
		}
	}
	fence := h.readFence
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	claim, admitted, closing := fence.admitClaim(cancel, w)
	if closing {
		writeCategory(w, http.StatusServiceUnavailable, "visibility-unavailable")
		return
	}
	if !admitted {
		w.Header().Set("Retry-After", watchRetryAfter)
		writeCategory(w, http.StatusTooManyRequests, "visibility-read-capacity")
		return
	}
	defer fence.releaseClaim(claim)
	values, err := reader.CallVisibility(ctx, scope == "cluster")
	if err != nil {
		category := "visibility-unavailable"
		if errors.Is(err, leglifecycle.ErrVisibilityClusterNotConfigured) {
			category = "cluster-not-configured"
		}
		writeCategory(w, http.StatusServiceUnavailable, category)
		return
	}
	// Authority prunes original observations before grouping/activity.
	values = qualifyVisibilityView(values, grant)
	w.Header().Set("X-AIProxer-Inventory-Scope", values.Scope)
	page := listCallSessions(values, q, limit, view, time.Now().UTC())
	body, err := encodeSessionPage(page)
	if err != nil {
		writeCategory(w, http.StatusServiceUnavailable, "visibility-unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	status := http.StatusOK
	if page.Status == "unavailable" {
		status = http.StatusServiceUnavailable
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func observationSessionKey(source string, v leglifecycle.ObservationValue) sessionKey {
	f := v.Call.LiveFacts
	key := sessionKey{Scope: [8]string{v.Call.ALegID, f.Frontend, f.Principal, f.Credential, f.Tenant, f.Department, strconv.FormatBool(f.TenantKnown), strconv.FormatBool(f.DepartmentKnown)}}
	if v.ScopeRedacted || v.Call.ALegID == "" || f.Principal == "" || f.Credential == "" || f.Frontend == "" || f.Frontend == "unknown" {
		key.Source, key.ObservationID = source, v.ID
	}
	return key
}

func retainedAt(v leglifecycle.ObservationValue, now time.Time) bool {
	return v.EndedAt.IsZero() || now.Before(v.ExpiresAt)
}

func listCallSessions(values leglifecycle.VisibilityView, q url.Values, limit int, view string, now time.Time) sessionPage {
	page := sessionPage{Scope: values.Scope, Coverage: values.Coverage, Status: values.Status, AsOf: values.AsOf, Instances: []sessionInstance{}, Sessions: []sessionRow{}}
	active := make(map[sessionKey]bool)
	page.ActivityUnknown = values.Status != "ok"
	// Compute presence across the entire trusted group before ANY user predicate.
	for _, s := range values.Sources {
		page.Instances = append(page.Instances, sessionInstance{ID: s.ID, Revision: s.Revision, AgeMS: s.Age.Milliseconds(), Status: s.Status})
		page.Truncated = page.Truncated || s.Truncated
		page.ActivityUnknown = page.ActivityUnknown || s.ActivityUnknown || s.Truncated || s.Status != "fresh"
		if s.Status != "fresh" {
			continue
		}
		for _, v := range s.Observations {
			if v.EndedAt.IsZero() {
				active[observationSessionKey(s.ID, v)] = true
			}
		}
	}
	predicates := make(url.Values, len(q))
	for k, v := range q {
		if k != "state" {
			predicates[k] = v
		}
	}
	groups := make(map[sessionKey]*sessionRow)
	for _, s := range values.Sources {
		if s.Status == "expired" {
			continue
		}
		for _, v := range s.Observations {
			if !retainedAt(v, now) || !match(q.Get("a_leg_id"), v.Call.ALegID) {
				continue
			}
			live := v.EndedAt.IsZero()
			if view == "active" && (!live || s.Status != "fresh") {
				continue
			}
			key := observationSessionKey(s.ID, v)
			activity, attribution := "idle", "known"
			if active[key] {
				activity = "active"
			}
			if key.ObservationID != 0 {
				attribution = "unknown"
			}
			if attribution == "unknown" || activity != "active" && page.ActivityUnknown {
				activity = "unknown"
			}
			if view == "idle" && (live || activity != "idle") {
				continue
			}
			if q.Get("state") != "" && (!live || q.Get("state") != v.State) {
				continue
			}
			state, ok := matchingTurn(v.Call, predicates)
			if !ok {
				continue
			}
			turn := projectCallTurn(v.Call, state)
			turn.State = v.State
			turn.Frontend = inventoryKnown(turn.Frontend)
			if !v.Call.TenantKnown {
				turn.Tenant = inventoryKnown(turn.Tenant)
			}
			if !v.Call.DepartmentKnown {
				turn.Department = inventoryKnown(turn.Department)
			}
			projected := sessionTurn{callTurn: turn, Source: s.ID, ObservationID: v.ID, CandidatesLastObserved: true, Truncated: v.Truncated, Redacted: v.Redacted, TenantKnown: v.Call.TenantKnown, DepartmentKnown: v.Call.DepartmentKnown}
			last := v.Call.StartedAt
			if !live {
				projected.EndedAt = &v.EndedAt
				last = v.EndedAt
			}
			row := groups[key]
			if row == nil {
				row = &sessionRow{ALegID: v.Call.ALegID, Activity: activity, Attribution: attribution, key: key}
				groups[key] = row
			}
			if len(row.Turns) == 0 || last.After(row.LastActivityAt) || last.Equal(row.LastActivityAt) && live {
				row.LastActivityAt = last
				if activity != "active" {
					row.EndedAt = projected.EndedAt
				}
			}
			row.Turns = append(row.Turns, projected)
		}
	}
	for _, row := range groups {
		slices.SortFunc(row.Turns, func(a, b sessionTurn) int {
			return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.Source, b.Source), cmp.Compare(a.ObservationID, b.ObservationID))
		})
		page.Sessions = append(page.Sessions, *row)
	}
	slices.SortFunc(page.Sessions, func(a, b sessionRow) int {
		return cmp.Or(b.LastActivityAt.Compare(a.LastActivityAt), cmp.Compare(a.ALegID, b.ALegID), slices.Compare(a.key.Scope[:], b.key.Scope[:]), cmp.Compare(a.key.Source, b.key.Source), cmp.Compare(a.key.ObservationID, b.key.ObservationID))
	})
	if len(page.Sessions) > limit {
		page.Truncated = true
		page.Sessions = page.Sessions[:limit]
	}
	if (page.Truncated || page.ActivityUnknown) && page.Status == "ok" {
		page.Status = "partial"
	}
	return page
}

func encodeSessionPage(page sessionPage) ([]byte, error) {
	encoded, _, err := encodeBoundedSessionPage(&page, sessionPageBytes, func(p sessionPage) ([]byte, error) {
		return jsoncodec.Marshal(p)
	})
	return encoded, err
}

// encodeBoundedSessionPage reports byte-budget truncation on the caller's page.
func encodeBoundedSessionPage(page *sessionPage, budget int, marshalHeader func(sessionPage) ([]byte, error)) ([]byte, []byte, error) {
	headerPage := *page
	headerPage.Sessions = []sessionRow{}
	header, err := marshalHeader(headerPage)
	if err != nil {
		return nil, nil, err
	}
	if len(header)+16 > budget {
		return nil, nil, errors.New("visibility page too large")
	}
	body := make([]byte, 0, min(budget, len(header)+4096))
	for _, row := range page.Sessions {
		before := len(body)
		body, err = appendSessionRow(body, row, budget-len(header)-16)
		if err != nil {
			return nil, nil, err
		}
		if len(body) == before {
			page.Truncated = true
			if page.Status == "ok" {
				page.Status = "partial"
			}
			break
		}
	}
	headerPage.Truncated, headerPage.Status = page.Truncated, page.Status
	header, err = marshalHeader(headerPage)
	if err != nil {
		return nil, nil, err
	}
	out := make([]byte, 0, len(header)+len(body))
	out = append(out, header[:len(header)-2]...)
	out = append(out, body...)
	out = append(out, ']', '}')
	return out, body, nil
}

// A cross-instance group can exceed an entire page. Encode turns individually
// and roll back the whole row on overflow, rather than marshal a fleet-sized row.
func appendSessionRow(dst []byte, row sessionRow, budget int) ([]byte, error) {
	start := len(dst)
	turns := row.Turns
	row.Turns = []sessionTurn{}
	header, err := jsoncodec.Marshal(row)
	if err != nil {
		return nil, err
	}
	if len(dst)+len(header)+1 > budget {
		return dst, nil
	}
	if start != 0 {
		dst = append(dst, ',')
	}
	dst = append(dst, header[:len(header)-2]...)
	for i, turn := range turns {
		encoded, err := jsoncodec.Marshal(turn)
		if err != nil {
			return nil, err
		}
		if len(dst)+len(encoded)+3 > budget {
			return dst[:start], nil
		}
		if i != 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, encoded...)
	}
	return append(dst, ']', '}'), nil
}
