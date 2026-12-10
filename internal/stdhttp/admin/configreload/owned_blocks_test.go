package configreload

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type ownedAuthorizer func(management.Operation) (management.Grant, error)

func (a ownedAuthorizer) Authorize(_ *http.Request, op management.Operation) (management.Grant, error) {
	return a(op)
}

func ownedHandler(t *testing.T, coord ReloadCoordinator, grant management.Grant) *Handler {
	t.Helper()
	return tableHandler(t, coord, ownedAuthorizer(func(management.Operation) (management.Grant, error) { return grant, nil }))
}

func ownedRequest(h *Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.Mux().ServeHTTP(w, r)
	return w
}

func forgedRuleHandle(kind, id, tenant, department string) string {
	raw, _ := json.Marshal([]string{kind, id, tenant, department})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func TestOwnedIdentity_ContainmentHandlesAndExactDefaults(t *testing.T) {
	c := identityLiveCoordinator{Coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), set: coreauth.NewBlockSet(nil, nil)}
	grants := []management.Grant{
		{Actor: "global-ops"},
		{Actor: "a-ops", Scope: scope.Qualifier{Tenant: scope.Known("a")}},
		{Actor: "ad-ops", Scope: scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("d")}},
		{Actor: "b-ops", Scope: scope.Qualifier{Tenant: scope.Known("b"), Department: scope.Known("d")}},
	}
	handlers := make([]*Handler, len(grants))
	handles := make([]string, len(grants))
	for i, grant := range grants {
		h := ownedHandler(t, c, grant)
		handlers[i] = h
		w := ownedRequest(h, "PUT", PrincipalBlocksPath+"/alice", `{"kind":"principal","ttl":"1h"}`)
		var rule identityRuleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rule) != nil || rule.Qualifier != grant.Scope || rule.ExpiresAt == nil {
			t.Fatalf("creation must freeze grant %d: %d %s", i, w.Code, w.Body)
		}
		handles[i] = rule.RuleHandle
		if (i == 0) != (rule.RuleHandle == "") {
			t.Fatalf("only qualified rows carry handles: %s", w.Body)
		}
	}
	for i, count := range []int{4, 2, 1, 1} {
		w := ownedRequest(handlers[i], "GET", PrincipalBlocksPath, "")
		var rows []identityRuleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != count {
			t.Fatalf("contained list %d: %d %s", i, w.Code, w.Body)
		}
		for _, row := range rows {
			if !grants[i].Scope.Contains(row.Qualifier) {
				t.Fatalf("foreign row exposed: %+v", row)
			}
		}
		w = ownedRequest(handlers[i], "GET", PrincipalBlocksPath+"/alice?kind=principal", "")
		var row identityRuleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil || row.Qualifier != grants[i].Scope {
			t.Fatalf("omitted handle must select exact grant namespace %d: %d %s", i, w.Code, w.Body)
		}
	}
	for _, handle := range []string{handles[0], handles[1], handles[3], forgedRuleHandle("principal", "alice", "", ""), forgedRuleHandle("principal", "alice", "absent", "d")} {
		path := PrincipalBlocksPath + "/alice?kind=principal"
		if handle != "" {
			path += "&rule_handle=" + handle
		}
		// The omitted handle addresses the department rule and is tested above.
		if handle == "" {
			continue
		}
		for _, method := range []string{"GET", "DELETE"} {
			w := ownedRequest(handlers[2], method, path, "")
			if w.Code != 404 || strings.TrimSpace(w.Body.String()) != `{"category":"block-not-found"}` || len(c.set.List()) != 4 {
				t.Fatalf("foreign/broader/global/absent must not disclose or mutate: %d %s", w.Code, w.Body)
			}
		}
	}
	base := PrincipalBlocksPath + "/alice?kind=principal&rule_handle="
	for _, query := range []string{
		"!", strings.Repeat("a", maxRuleHandle+1), handles[2] + "&rule_handle=" + handles[2], handles[2] + "&extra=x",
		forgedRuleHandle("credential", "alice", "a", "d"), forgedRuleHandle("principal", "other", "a", "d"),
		forgedRuleHandle("principal", "alice", "", "d"),
	} {
		if w := ownedRequest(handlers[1], "DELETE", base+query, ""); w.Code != 400 || len(c.set.List()) != 4 {
			t.Fatalf("invalid selector mutated or disclosed: %d %s", w.Code, w.Body)
		}
	}
	for _, path := range []string{PrincipalBlocksPath + "?rule_handle=" + handles[2], PrincipalBlocksPath + "/alice?kind=principal&kind=principal", PrincipalBlocksPath + "/alice?kind=session"} {
		if w := ownedRequest(handlers[1], "GET", path, ""); w.Code != 400 {
			t.Fatalf("invalid query accepted: %d %s", w.Code, w.Body)
		}
	}
	if w := ownedRequest(handlers[1], "PUT", base+handles[2], `{"kind":"principal"}`); w.Code != 400 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(handlers[1], "PUT", PrincipalBlocksPath+"/forged", `{"kind":"principal","qualifier":{"Tenant":{"Known":true,"Value":"b"}}}`); w.Code != 400 || len(c.set.List()) != 4 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(handlers[1], "GET", base+handles[2], ""); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(handlers[1], "DELETE", base+handles[2], ""); w.Code != 204 || len(c.set.List()) != 3 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(handlers[1], "DELETE", PrincipalBlocksPath+"/alice?kind=principal", ""); w.Code != 204 || len(c.set.List()) != 2 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(handlers[0], "GET", PrincipalBlocksPath+"/alice?kind=principal", ""); w.Code != 200 || strings.Contains(w.Body.String(), "qualifier") || strings.Contains(w.Body.String(), "rule_handle") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestOwnedIdentity_LiveWithdrawalKeepsOriginalNamespaceAndKnownness(t *testing.T) {
	for _, kind := range []coreauth.BlockKind{coreauth.PrincipalBlock, coreauth.CredentialBlock, coreauth.TenantBlock, coreauth.DepartmentBlock} {
		t.Run(string(kind), func(t *testing.T) {
			c := identityLiveCoordinator{Coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), set: coreauth.NewBlockSet(nil, nil)}
			grant := management.Grant{Actor: "a-ops", Scope: scope.Qualifier{Tenant: scope.Known("target")}}
			facts := leglifecycle.LiveFacts{Principal: "target", Credential: "target", Tenant: "target", Department: "target", TenantKnown: true, DepartmentKnown: true}
			own := c.StartObservedALeg("shared", false, facts)
			defer own.End()
			// A namespace sibling has the same target bytes in every OTHER field.
			siblingFacts := facts
			switch kind {
			case coreauth.PrincipalBlock:
				siblingFacts.Principal = "other"
			case coreauth.CredentialBlock:
				siblingFacts.Credential = "other"
			case coreauth.TenantBlock:
				siblingFacts.Tenant, siblingFacts.TenantKnown = "other", true
			case coreauth.DepartmentBlock:
				siblingFacts.DepartmentKnown = false
			}
			sibling := c.StartObservedALeg("shared", false, siblingFacts)
			defer sibling.End()
			unknownFacts := facts
			unknownFacts.TenantKnown = false
			unknown := c.StartObservedALeg("shared", false, unknownFacts)
			defer unknown.End()
			w := ownedRequest(ownedHandler(t, c, grant), "PUT", PrincipalBlocksPath+"/target", `{"kind":"`+string(kind)+`","terminate_live":true}`)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"scopes":1`) || !errors.Is(own.Err(), leglifecycle.ErrOperatorTerminated) || sibling.Err() != nil || unknown.Err() != nil {
				t.Fatalf("namespace/knownness selection: %d %s own=%v sibling=%v unknown=%v", w.Code, w.Body, own.Err(), sibling.Err(), unknown.Err())
			}
		})
	}
}

func TestOwnedOperation_SecondaryDenialOrGrantChangeNeverWrites(t *testing.T) {
	frozen := management.Grant{Actor: "a-ops", Scope: scope.Qualifier{Tenant: scope.Known("a")}}
	for _, change := range []string{"denied", "actor", "scope"} {
		for _, identity := range []bool{true, false} {
			t.Run(change+"/"+map[bool]string{true: "identity", false: "session"}[identity], func(t *testing.T) {
				c := &identityMutationCoordinator{set: coreauth.NewBlockSet(nil, nil)}
				lifecycle := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
				live := lifecycle.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true})
				defer live.End()
				primary := management.OpManageIdentity
				if !identity {
					primary = management.OpWithdrawCalls
				}
				authorizer := ownedAuthorizer(func(op management.Operation) (management.Grant, error) {
					if op == primary {
						return frozen, nil
					}
					changed := frozen
					switch change {
					case "denied":
						return frozen, management.ErrForbidden
					case "actor":
						changed.Actor = "replacement-actor"
					case "scope":
						changed.Scope = scope.Qualifier{Tenant: scope.Known("b")}
					}
					return changed, nil
				})
				var coord ReloadCoordinator = c
				if !identity {
					coord = terminationTestCoordinator{Coordinator: lifecycle}
				}
				h := tableHandler(t, coord, authorizer)
				var logs bytes.Buffer
				h.log = slog.New(slog.NewJSONHandler(&logs, nil))
				method, path, body := "PUT", PrincipalBlocksPath+"/alice", `{"kind":"principal","terminate_live":true}`
				if !identity {
					method, path, body = "POST", "/calls/shared/terminate", `{"block_session":true}`
				}
				w := ownedRequest(h, method, path, body)
				if w.Code != 403 || c.calls != 0 || len(c.set.List()) != 0 || len(lifecycle.SessionBlocks()) != 0 || live.Err() != nil {
					t.Fatalf("secondary authorization mutated: %d %s writes=%d", w.Code, w.Body, c.calls)
				}
				if !strings.Contains(logs.String(), `"actor":"a-ops"`) || !strings.Contains(logs.String(), `"tenant":"a"`) || strings.Contains(logs.String(), "replacement-actor") {
					t.Fatal("denial lost frozen attribution", logs.String())
				}
			})
		}
	}
}

func TestOwnedSessions_QualifiedConsumerPreservesSiblingAndExactRemoval(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	own, foreign := seedSharedALeg(t, c)
	defer own.End()
	defer foreign.End()
	grant := delegatedWithdrawGrant()
	h := ownedHandler(t, terminationTestCoordinator{Coordinator: c}, grant)
	w := ownedRequest(h, "POST", "/calls/shared/terminate", `{"block_session":true,"ttl":"1h","reason":"private-reason"}`)
	if w.Code != 200 || !errors.Is(own.Err(), leglifecycle.ErrOperatorTerminated) || foreign.Err() != nil {
		t.Fatalf("session consumer widened withdrawal: %d %s", w.Code, w.Body)
	}
	blocks := c.SessionBlocks()
	if len(blocks) != 1 || blocks[0].Qualifier != grant.Scope || blocks[0].Reason != "provided" || c.SessionBlocked("shared") {
		t.Fatal("session consumer used global authority", blocks)
	}
	w = ownedRequest(h, "GET", SessionBlocksPath+"/shared", "")
	var row sessionRuleResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil || row.RuleHandle == "" {
		t.Fatal(w.Code, w.Body)
	}
	for _, handle := range []string{forgedRuleHandle("session", "shared", "t2", ""), forgedRuleHandle("session", "shared", "", ""), forgedRuleHandle("session", "shared", "missing", "")} {
		for _, method := range []string{"GET", "DELETE"} {
			w = ownedRequest(h, method, SessionBlocksPath+"/shared?rule_handle="+url.QueryEscape(handle), "")
			if w.Code != 404 || strings.TrimSpace(w.Body.String()) != `{"category":"not-found"}` || len(c.SessionBlocks()) != 1 {
				t.Fatal(w.Code, w.Body)
			}
		}
	}
	for _, query := range []string{"rule_handle=!", "rule_handle=" + row.RuleHandle + "&rule_handle=" + row.RuleHandle, "kind=session", "extra=x", "rule_handle=" + forgedRuleHandle("principal", "shared", "t1", "")} {
		if w := ownedRequest(h, "DELETE", SessionBlocksPath+"/shared?"+query, ""); w.Code != 400 {
			t.Fatal(w.Code, w.Body)
		}
	}
	if w := ownedRequest(h, "DELETE", SessionBlocksPath+"/shared", ""); w.Code != 204 || len(c.SessionBlocks()) != 0 || foreign.Err() != nil {
		t.Fatal(w.Code, w.Body)
	}
	for _, body := range []string{`{"block_session":true,"tenant":"t2"}`} {
		if w := ownedRequest(h, "POST", "/calls/shared/terminate", body); w.Code != 400 || foreign.Err() != nil {
			t.Fatal(w.Code, w.Body)
		}
	}
}

// Prove the existing mutation interface cannot be reached by unauthenticated
// identity requests, even when the owner is unavailable.
func TestOwnedIdentity_AuthenticationPrecedesOwnerAccess(t *testing.T) {
	h := tableHandler(t, &identityMutationCoordinator{}, ownedAuthorizer(func(management.Operation) (management.Grant, error) {
		return management.Grant{}, management.ErrNotAuthenticated
	}))
	w := ownedRequest(h, "PUT", PrincipalBlocksPath+"/alice", strings.Repeat("x", 5000))
	if w.Code != 401 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Body)
	}
}
