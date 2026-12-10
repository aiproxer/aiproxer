package configreload

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestIdentityValidation_RejectionsAuditOnceWithoutInput(t *testing.T) {
	for _, grant := range []management.Grant{{Actor: "global-ops"}, {Actor: "department-ops", Scope: scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("dept-a")}}} {
		for _, tc := range []struct {
			name, method, query, body string
			status                    int
			outcome                   string
		}{
			{"body", "PUT", "", `{"secret-input-canary":true}`, 400, "invalid-block-body"},
			{"oversize", "PUT", "", strings.Repeat("secret-input-canary", 300), 400, "invalid-block-body"},
			{"ttl", "PUT", "", `{"kind":"principal","ttl":"secret-input-canary"}`, 400, "invalid-block-ttl"},
			{"query", "PUT", "?secret-input-canary=x", `{"kind":"principal"}`, 400, "invalid-query"},
			{"selector", "DELETE", "?kind=principal&rule_handle=secret-input-canary", "", 400, "invalid-block"},
			{"installed", "PUT", "", `{"kind":"principal"}`, 200, "installed"},
			{"missing", "DELETE", "?kind=principal", "", 404, "not-found"},
		} {
			t.Run(grant.Actor+"/"+tc.name, func(t *testing.T) {
				c := &identityMutationCoordinator{set: coreauth.NewBlockSet(nil, nil)}
				h := ownedHandler(t, c, grant)
				var logs bytes.Buffer
				h.log = slog.New(slog.NewJSONHandler(&logs, nil))
				w := ownedRequest(h, tc.method, PrincipalBlocksPath+"/alice"+tc.query, tc.body)
				if w.Code != tc.status {
					t.Fatalf("status=%d body=%s", w.Code, w.Body)
				}
				lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
				if len(lines) != 1 {
					t.Fatalf("want one audit: %s", logs.String())
				}
				var event map[string]any
				if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
					t.Fatal(err)
				}
				action := "identity-put"
				if tc.method == "DELETE" {
					action = "identity-delete"
				}
				if event["actor"] != grant.Actor || event["action"] != action || event["outcome"] != tc.outcome || strings.Contains(logs.String(), "secret-input-canary") {
					t.Fatalf("unsafe or wrong audit: %s", logs.String())
				}
				if grant.Scope.Tenant.IsKnown() && (event["tenant"] != "tenant-a" || event["department"] != "dept-a") {
					t.Fatal("lost frozen scope", logs.String())
				}
				if tc.status == 400 && (c.calls != 0 || len(c.set.List()) != 0) {
					t.Fatal("rejected input reached mutation")
				}
			})
		}
	}
}

func TestOwnedIdentity_ExactJSONNamesBeforeMutationOrWithdrawal(t *testing.T) {
	grant := management.Grant{Actor: "tenant-ops", Scope: scope.Qualifier{Tenant: scope.Known("tenant-a")}}
	for _, body := range []string{
		`{"kind":"principal","terminate_live":false,"Terminate_Live":true}`,
		`{"kind":"principal","Terminate_Live":true,"terminate_live":false}`,
		`{"Kind":"principal"}`, `{"kind":"principal","Reason":"canary"}`,
		`{"kind":"principal","TTL":"1h"}`, `{"kind":"principal","terminate_live":false,"terminate_live":true}`,
	} {
		t.Run(body, func(t *testing.T) {
			c := identityLiveCoordinator{Coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), set: coreauth.NewBlockSet(nil, nil)}
			live := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Principal: "alice", Tenant: "tenant-a", TenantKnown: true})
			defer live.End()
			w := ownedRequest(ownedHandler(t, c, grant), "PUT", PrincipalBlocksPath+"/alice", body)
			if w.Code != 400 || strings.TrimSpace(w.Body.String()) != `{"category":"invalid-block-body"}` || len(c.set.List()) != 0 || live.Err() != nil {
				t.Fatalf("ambiguous input affected work: %d %s live=%v", w.Code, w.Body, live.Err())
			}
		})
	}
	for _, tc := range []struct {
		grant management.Grant
		body  string
	}{
		{grant, `{"kind":"principal","reason":"canary","ttl":"1h","terminate_live":false}`},
		{management.Grant{Actor: "global-ops"}, `{"Kind":"principal","Reason":"canary","TTL":"1h","Terminate_Live":false}`},
	} {
		c := identityLiveCoordinator{Coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), set: coreauth.NewBlockSet(nil, nil)}
		w := ownedRequest(ownedHandler(t, c, tc.grant), "PUT", PrincipalBlocksPath+"/alice", tc.body)
		if w.Code != 200 || len(c.set.List()) != 1 {
			t.Fatalf("documented/legacy body rejected: %d %s", w.Code, w.Body)
		}
	}
}
