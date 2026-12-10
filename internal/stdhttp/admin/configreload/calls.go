package configreload

import (
	"cmp"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

const CallsPath = "/calls"

type liveCallsReader interface {
	LiveCalls() []leglifecycle.LiveCall
}

type callRow struct {
	ALegID    string     `json:"a_leg_id"`
	StartedAt time.Time  `json:"started_at"`
	State     string     `json:"state"`
	Turns     []callTurn `json:"turns"`
}

type callTurn struct {
	StartedAt  time.Time  `json:"started_at"`
	Frontend   string     `json:"frontend,omitempty"`
	Agent      string     `json:"agent"`
	ClientIP   string     `json:"client_ip,omitempty"`
	Principal  string     `json:"principal,omitempty"`
	Credential string     `json:"credential_id,omitempty"`
	Tenant     string     `json:"tenant,omitempty"`
	Department string     `json:"department,omitempty"`
	State      string     `json:"state"`
	BLegs      []callBLeg `json:"b_legs"`
}

type callBLeg struct {
	ID      string `json:"b_leg_id"`
	Backend string `json:"backend"`
	Model   string `json:"model"`
	State   string `json:"state"`
}

func (h *Handler) handleCalls(w http.ResponseWriter, r *http.Request) {
	reader, ok := h.coord.(liveCallsReader)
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
	w.Header().Set("X-AIProxer-Inventory-Scope", "local")
	filters, limit, ok := parseReadCallFilters(r.URL.RawQuery)
	if !ok {
		writeCategory(w, http.StatusBadRequest, "invalid-filter")
		return
	}
	writeJSON(w, http.StatusOK, listCalls(qualifyLiveCalls(reader.LiveCalls(), grant), filters, limit))
}

func parseReadCallFilters(raw string) (url.Values, int, bool) {
	if len(raw) > 4096 {
		return nil, 0, false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, 0, false
	}
	read := make(url.Values)
	for key, values := range q {
		if len(values) != 1 || values[0] == "" || len(values[0]) > 512 ||
			!utf8.ValidString(values[0]) || strings.ContainsFunc(values[0], unicode.IsControl) {
			return nil, 0, false
		}
		switch key {
		case "agent":
			if values[0] != inventoryAgent(values[0]) {
				return nil, 0, false
			}
			fallthrough
		case "credential", "frontend":
			read[key] = values
			delete(q, key)
		}
	}
	base, limit, ok := parseCallFilters(q.Encode())
	if !ok {
		return nil, 0, false
	}
	for key, values := range read {
		base[key] = values
	}
	return base, limit, true
}

func inventoryAgent(value string) string {
	switch agentfacts.Family(value) {
	case agentfacts.FamilyCodex, agentfacts.FamilyRoo, agentfacts.FamilyOpenCode,
		agentfacts.FamilyPi, agentfacts.FamilyDroid, agentfacts.FamilyHermes:
		return value
	default:
		return "unknown"
	}
}

func inventoryKnown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func parseCallFilters(raw string) (url.Values, int, bool) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, 0, false
	}
	limit := 100
	for k, values := range q {
		if len(values) != 1 || values[0] == "" {
			return nil, 0, false
		}
		v := values[0]
		switch k {
		case "principal", "tenant", "department", "backend", "model":
		case "client_ip":
			addr, err := netip.ParseAddr(v)
			if err != nil || addr.Zone() != "" {
				return nil, 0, false
			}
			q.Set(k, addr.Unmap().String())
		case "state":
			if v != "unbridged" && v != "bridged" {
				return nil, 0, false
			}
		case "limit":
			limit, err = strconv.Atoi(v)
			if err != nil || limit < 1 || limit > 500 {
				return nil, 0, false
			}
		default:
			return nil, 0, false
		}
	}
	return q, limit, true
}

func listCalls(calls []leglifecycle.LiveCall, q url.Values, limit int) []callRow {
	groups := make(map[string]*callRow)
	for _, call := range calls {
		state, ok := matchingTurn(call, q)
		if !ok {
			continue
		}
		turn := projectCallTurn(call, state)
		row := groups[call.ALegID]
		if row == nil {
			row = &callRow{ALegID: call.ALegID, StartedAt: call.StartedAt, State: "unbridged"}
			groups[call.ALegID] = row
		}
		if call.StartedAt.After(row.StartedAt) {
			row.StartedAt = call.StartedAt
		}
		if turn.State == "bridged" {
			row.State = turn.State
		}
		row.Turns = append(row.Turns, turn)
	}
	rows := make([]callRow, 0, len(groups))
	for _, row := range groups {
		slices.SortFunc(row.Turns, compareTurns)
		rows = append(rows, *row)
	}
	slices.SortFunc(rows, func(a, b callRow) int {
		return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.ALegID, b.ALegID))
	})
	return rows[:min(len(rows), limit)]
}

func matchingTurn(call leglifecycle.LiveCall, q url.Values) (string, bool) {
	if !match(q.Get("principal"), call.Principal) || !match(q.Get("tenant"), call.Tenant) ||
		!match(q.Get("department"), call.Department) || !match(q.Get("client_ip"), call.ClientIP) ||
		!match(q.Get("credential"), call.Credential) || !match(q.Get("agent"), inventoryAgent(call.Agent)) || !match(q.Get("frontend"), inventoryKnown(call.Frontend)) {
		return "", false
	}
	state := "unbridged"
	backend, model := q.Get("backend"), q.Get("model")
	found := backend == "" && model == ""
	for _, b := range call.BLegs {
		if b.State == "bridged" {
			state = "bridged"
		}
		if match(backend, b.Backend) && match(model, b.Model) {
			found = true
		}
	}
	return state, found && match(q.Get("state"), state)
}

func projectCallTurn(call leglifecycle.LiveCall, state string) callTurn {
	turn := callTurn{
		StartedAt: call.StartedAt, Frontend: call.Frontend, Agent: inventoryAgent(call.Agent),
		ClientIP: call.ClientIP, Principal: call.Principal, Credential: call.Credential,
		Tenant: call.Tenant, Department: call.Department,
		State: state, BLegs: make([]callBLeg, 0, len(call.BLegs)),
	}
	for _, b := range call.BLegs {
		turn.BLegs = append(turn.BLegs, callBLeg{ID: b.ID, Backend: b.Backend, Model: b.Model, State: b.State})
	}
	slices.SortFunc(turn.BLegs, func(a, b callBLeg) int { return cmp.Compare(a.ID, b.ID) })
	return turn
}

func match(filter, value string) bool { return filter == "" || filter == value }

func compareTurns(a, b callTurn) int {
	return cmp.Or(b.StartedAt.Compare(a.StartedAt),
		cmp.Compare(a.Principal, b.Principal), cmp.Compare(a.Credential, b.Credential),
		cmp.Compare(a.Tenant, b.Tenant), cmp.Compare(a.Department, b.Department),
		cmp.Compare(a.ClientIP, b.ClientIP), cmp.Compare(a.Frontend, b.Frontend),
		cmp.Compare(a.State, b.State),
		slices.CompareFunc(a.BLegs, b.BLegs, func(a, b callBLeg) int { return cmp.Compare(a.ID, b.ID) }),
		cmp.Compare(a.Agent, b.Agent))
}
