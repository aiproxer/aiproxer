package configreload

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const PrincipalBlocksPath = "/blocks/principals"

type identityBlockOwner interface{ IdentityBlocks() *coreauth.BlockSet }

type identityBlockMutator interface {
	PutIdentityBlock(context.Context, coreauth.BlockKey, string, time.Duration) (coreauth.BlockRule, error)
	DeleteIdentityBlock(context.Context, coreauth.BlockKey) (bool, error)
}

type blockMutation struct {
	Kind          coreauth.BlockKind   `json:"kind"`
	Reason        string               `json:"reason"`
	TTL           jsoncodec.RawMessage `json:"ttl"`
	TerminateLive bool                 `json:"terminate_live"`
}

func blockTTL(raw jsoncodec.RawMessage) (time.Duration, bool) {
	if raw == nil {
		return 0, true
	}
	var text string
	if jsoncodec.Unmarshal(raw, &text) != nil {
		return 0, false
	}
	ttl, err := time.ParseDuration(text)
	return ttl, err == nil && ttl > 0 && ttl <= coreauth.MaxBlockTTL
}

func (h *Handler) handlePrincipalBlocks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpManageIdentity)
	if !ok || !h.browserGuard(w, r, r.Method == http.MethodGet) {
		return
	}
	owner, ok := h.coord.(identityBlockOwner)
	if !ok || owner.IdentityBlocks() == nil {
		http.NotFound(w, r)
		return
	}
	set := owner.IdentityBlocks()
	if r.URL.Path == PrincipalBlocksPath {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeCategory(w, 405, "method-not-allowed")
			return
		}
		if r.URL.RawQuery != "" {
			writeCategory(w, 400, "invalid-query")
			return
		}
		rules := []identityRuleResponse{}
		for _, rule := range set.List() {
			if grant.Scope.Contains(rule.Qualifier) {
				rules = append(rules, identityResponse(rule))
			}
		}
		writeJSON(w, 200, rules)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeCategory(w, 405, "method-not-allowed")
		return
	}
	reject := func(category string) {
		if r.Method != http.MethodGet {
			h.auditRuleMutation(r, grant, "identity-"+strings.ToLower(r.Method), category)
		}
		writeCategory(w, http.StatusBadRequest, category)
	}
	key := coreauth.BlockKey{ID: strings.TrimPrefix(r.URL.Path, PrincipalBlocksPath+"/"), Qualifier: grant.Scope}
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		selected, valid := selectRule(r.URL.RawQuery, "", key.ID, grant.Scope)
		if !valid {
			reject("invalid-block")
			return
		}
		key.Kind, key.Qualifier = coreauth.BlockKind(selected.kind), selected.qualifier
		if !key.Valid() {
			reject("invalid-block")
			return
		}
		if !grant.Scope.Contains(key.Qualifier) {
			if r.Method == http.MethodDelete {
				h.auditRuleMutation(r, grant, "identity-delete", "not-found")
			}
			writeCategory(w, 404, "block-not-found")
			return
		}
		if r.Method == http.MethodGet {
			for _, rule := range set.List() {
				if rule.BlockKey == key {
					writeJSON(w, 200, identityResponse(rule))
					return
				}
			}
			writeCategory(w, 404, "block-not-found")
			return
		}
		h.deleteIdentityBlock(w, r, grant, set, key)
		return
	}
	if r.URL.RawQuery != "" {
		reject("invalid-query")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var in *blockMutation
	if err != nil {
		reject("invalid-block-body")
		return
	}
	if grant.Scope.Tenant.IsKnown() {
		if _, err := jsonshape.Preflight(raw, jsonshape.Limits{MaxBytes: 4096, RejectDuplicateNames: true}.Normalized(jsonshape.RequestEnvelopeLimits())); err != nil {
			reject("invalid-block-body")
			return
		}
		var fields map[string]jsoncodec.RawMessage
		if jsoncodec.Unmarshal(raw, &fields) != nil {
			reject("invalid-block-body")
			return
		}
		for name := range fields {
			switch name {
			case "kind", "reason", "ttl", "terminate_live":
			default:
				reject("invalid-block-body")
				return
			}
		}
	}
	dec := jsoncodec.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || in == nil || dec.Decode(new(any)) != io.EOF {
		reject("invalid-block-body")
		return
	}
	key.Kind = in.Kind
	ttl, ok := blockTTL(in.TTL)
	if !ok {
		reject("invalid-block-ttl")
		return
	}
	if in.TerminateLive && !h.authorizeAdditional(w, r, grant, management.OpWithdrawCalls) {
		return
	}
	var rule coreauth.BlockRule
	if mutations, ok := h.coord.(identityBlockMutator); ok {
		rule, err = mutations.PutIdentityBlock(r.Context(), key, in.Reason, ttl)
	} else {
		rule, err = set.Put(key, in.Reason, ttl)
	}
	if err != nil {
		status, outcome := http.StatusServiceUnavailable, "admin-state-unavailable"
		if errors.Is(err, coreauth.ErrBlockCapacity) {
			status, outcome = http.StatusConflict, "block-capacity"
		} else if errors.Is(err, coreauth.ErrInvalidBlock) {
			status, outcome = http.StatusBadRequest, "invalid-block"
		}
		auditOutcome := outcome
		if status == http.StatusServiceUnavailable {
			auditOutcome = "unavailable-or-unknown"
		}
		h.auditRuleMutation(r, grant, "identity-put", auditOutcome)
		writeCategory(w, status, outcome)
		return
	}
	outcome := "installed"
	if in.TerminateLive {
		result, err := terminateBlockedCalls(context.WithoutCancel(r.Context()), h.coord, rule.BlockKey)
		if err != nil || result.Partial {
			outcome = "installed-termination-incomplete"
		}
		h.auditRuleMutation(r, grant, "identity-put", outcome)
		writeJSON(w, 200, map[string]any{"rule": identityResponse(rule), "termination": result, "outcome": outcome})
		return
	}
	h.auditRuleMutation(r, grant, "identity-put", outcome)
	writeJSON(w, 200, identityResponse(rule))
}

func (h *Handler) deleteIdentityBlock(w http.ResponseWriter, r *http.Request, grant management.Grant, set *coreauth.BlockSet, key coreauth.BlockKey) {
	var found bool
	if mutations, ok := h.coord.(identityBlockMutator); ok {
		var err error
		found, err = mutations.DeleteIdentityBlock(r.Context(), key)
		if err != nil {
			h.auditRuleMutation(r, grant, "identity-delete", "unavailable-or-unknown")
			writeCategory(w, 503, "admin-state-unavailable")
			return
		}
	} else {
		found = set.Delete(key)
	}
	if !found {
		h.auditRuleMutation(r, grant, "identity-delete", "not-found")
		writeCategory(w, 404, "block-not-found")
		return
	}
	h.auditRuleMutation(r, grant, "identity-delete", "removed")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) auditRuleMutation(r *http.Request, grant management.Grant, action, outcome string) {
	h.log.InfoContext(r.Context(), "management rule mutation", append(grantAuditAttrs(grant, h.opts.AuthMode), "action", action, "outcome", outcome)...)
}

const maxRuleHandle = 8192

// A handle selects one complete normalized key. It carries no authority.
type ruleSelector struct {
	kind      string
	id        string
	qualifier scope.Qualifier
}

func (s ruleSelector) valid() bool {
	if s.kind != "session" {
		return (coreauth.BlockKey{Kind: coreauth.BlockKind(s.kind), ID: s.id, Qualifier: s.qualifier}).Valid()
	}
	return s.qualifier.Valid() && s.id != "" && len(s.id) <= 256 && utf8.ValidString(s.id) && strings.TrimSpace(s.id) == s.id && !strings.ContainsFunc(s.id, unicode.IsControl)
}

func (s ruleSelector) handle() string {
	if s.qualifier == (scope.Qualifier{}) {
		return ""
	}
	return s.encode()
}

func (s ruleSelector) encode() string {
	raw, _ := jsoncodec.Marshal([4]string{s.kind, s.id, s.qualifier.Tenant.Value, s.qualifier.Department.Value})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeRuleHandle(text string) (ruleSelector, bool) {
	if text == "" || len(text) > maxRuleHandle {
		return ruleSelector{}, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil {
		return ruleSelector{}, false
	}
	var fields []string
	if jsoncodec.Unmarshal(raw, &fields) != nil || len(fields) != 4 {
		return ruleSelector{}, false
	}
	s := ruleSelector{kind: fields[0], id: fields[1]}
	if fields[2] != "" {
		s.qualifier.Tenant = scope.Known(fields[2])
	}
	if fields[3] != "" {
		s.qualifier.Department = scope.Known(fields[3])
	}
	return s, s.valid() && s.encode() == text
}

func selectRule(rawQuery, kind, id string, qualifier scope.Qualifier) (ruleSelector, bool) {
	if len(rawQuery) > 3*maxRuleHandle {
		return ruleSelector{}, false
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ruleSelector{}, false
	}
	for name, values := range q {
		if len(values) != 1 || (name != "rule_handle" && name != "kind") || (name == "kind" && kind != "") {
			return ruleSelector{}, false
		}
	}
	if kind == "" {
		kind = q.Get("kind")
	}
	selected := ruleSelector{kind: kind, id: id, qualifier: qualifier}
	if values, ok := q["rule_handle"]; ok {
		var valid bool
		selected, valid = decodeRuleHandle(values[0])
		if !valid || selected.kind != kind || selected.id != id {
			return ruleSelector{}, false
		}
	}
	return selected, selected.valid()
}

type identityRuleResponse struct {
	coreauth.BlockRule
	RuleHandle string `json:"rule_handle,omitempty"`
}

func identityResponse(rule coreauth.BlockRule) identityRuleResponse {
	return identityRuleResponse{BlockRule: rule, RuleHandle: (ruleSelector{kind: string(rule.Kind), id: rule.ID, qualifier: rule.Qualifier}).handle()}
}
