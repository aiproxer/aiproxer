package runtime

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/frontendid"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	management "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	reload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type capturedVisibilityReader struct {
	*leglifecycle.Coordinator
	view *leglifecycle.VisibilityView
}

func (r capturedVisibilityReader) Reload(context.Context, reload.Trigger) reload.Result {
	return reload.Result{}
}
func (r capturedVisibilityReader) Status() reload.Status              { return reload.Status{} }
func (r capturedVisibilityReader) FixedSourcePath() string            { return "" }
func (r capturedVisibilityReader) LiveCalls() []leglifecycle.LiveCall { return r.Snapshot() }
func (r capturedVisibilityReader) CallVisibility(ctx context.Context, _ bool) (leglifecycle.VisibilityView, error) {
	if r.view != nil {
		return *r.view, nil
	}
	return r.Visibility(ctx)
}

func TestLiveFacts_OptionalScopePresenceSeparatesSessions(t *testing.T) {
	for _, dimension := range []string{"tenant", "department"} {
		for _, local := range []bool{false, true} {
			for _, active := range []string{"neither", "unknown", "empty"} {
				t.Run(dimension+"/local="+map[bool]string{false: "false", true: "true"}[local]+"/active="+active, func(t *testing.T) {
					now := time.Now().UTC()
					c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: func() time.Time { return now }})
					e := &Executor{}
					e.Now = func() time.Time { return now }
					for i, label := range []string{"unknown", "empty", "literal"} {
						view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("key")}
						optional := scope.Unknown()
						switch label {
						case "empty":
							optional = scope.Known("")
						case "literal":
							optional = scope.Known("unknown")
						}
						if dimension == "tenant" {
							view.TenantID = optional
						} else {
							view.DepartmentID = optional
						}
						admitted, err := coreauth.BuildScope(coreauth.ScopeBuildInput{Decision: sdkauth.Decision{Outcome: sdkauth.OutcomeAllow, Scope: &view}})
						if err != nil {
							t.Fatal(err)
						}
						facts := e.liveFacts(frontendid.With(t.Context(), "http"), admitted.Scope, aipapi.Invocation{})
						facts.ClientIP = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}[i]
						if facts.TenantKnown != view.TenantID.IsKnown() || facts.DepartmentKnown != view.DepartmentID.IsKnown() {
							t.Fatalf("original admitted presence not captured: %+v", facts)
						}
						var end func()
						if local {
							o := c.ObserveLocalCall("same-server-a-leg", facts)
							end = func() { o.End() }
						} else {
							a := c.StartObservedALeg("same-server-a-leg", false, facts)
							end = func() { a.End() }
						}
						t.Cleanup(end)
						beforeEnd, err := c.Visibility(t.Context())
						if err != nil {
							t.Fatal(err)
						}
						for _, v := range beforeEnd.Sources[0].Observations {
							if v.Call.ClientIP == facts.ClientIP && (v.Call.TenantKnown != facts.TenantKnown || v.Call.DepartmentKnown != facts.DepartmentKnown || !v.EndedAt.IsZero()) {
								t.Fatalf("live value lost presence before End: %+v", v)
							}
						}
						if label != active {
							end()
						}
					}
					captured, err := c.Visibility(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					encoded, err := json.Marshal(captured)
					if err != nil {
						t.Fatal(err)
					}
					var replay leglifecycle.VisibilityView
					if err := json.Unmarshal(encoded, &replay); err != nil {
						t.Fatal(err)
					}
					// Mutating a detached value must not change the retained identity.
					captured.Sources[0].Observations[0].Call.LiveFacts = leglifecycle.LiveFacts{}
					for _, reader := range []capturedVisibilityReader{{Coordinator: c}, {Coordinator: c, view: &replay}} {
						h, err := management.NewHandler(management.Options{Address: "127.0.0.1:0", AuthMode: management.AuthModeBearer, BearerToken: "testtesttesttesttest"}, reader)
						if err != nil {
							t.Fatal(err)
						}
						read := func(path string) []byte {
							t.Helper()
							req := httptest.NewRequest("GET", path, nil)
							req.Header.Set("Authorization", "Bearer testtesttesttesttest")
							w := httptest.NewRecorder()
							h.ServeHTTP(w, req)
							if w.Code != 200 {
								t.Fatalf("%s: %d %s", path, w.Code, w.Body)
							}
							return w.Body.Bytes()
						}
						var page struct {
							Sessions []struct {
								Activity string
								Turns    []map[string]any
							}
						}
						body := read("/calls/sessions?view=recent")
						if err := json.Unmarshal(body, &page); err != nil {
							t.Fatal(err)
						}
						if len(page.Sessions) != 3 {
							t.Fatalf("optional knownness coalesced: %s", body)
						}
						for i, row := range page.Sessions {
							if len(row.Turns) != 1 {
								t.Fatalf("joined unrelated metadata: %s", body)
							}
							turn := row.Turns[0]
							ip := turn["client_ip"]
							if ip != []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}[i] {
								t.Fatalf("presence missing from deterministic group order: %s", body)
							}
							known, value, activity := false, "unknown", "idle"
							if ip == "192.0.2.2" {
								known, value = true, ""
							}
							if ip == "192.0.2.3" {
								known = true
							}
							if active == "unknown" && ip == "192.0.2.1" || active == "empty" && ip == "192.0.2.2" {
								activity = "active"
							}
							if turn[dimension+"_known"] != known || (value == "" && turn[dimension] != nil && turn[dimension] != "") || (value != "" && turn[dimension] != value) || row.Activity != activity {
								t.Fatalf("presence/activity lost: row=%d %s", i, body)
							}
						}
						body = read("/calls/sessions?view=idle")
						if err := json.Unmarshal(body, &page); err != nil {
							t.Fatal(err)
						}
						want := 3
						if active != "neither" {
							want = 2
						}
						if len(page.Sessions) != want {
							t.Fatalf("different knownness suppressed idle: %s", body)
						}
						var legacy []struct{ Turns []map[string]any }
						body = read("/calls")
						if err := json.Unmarshal(body, &legacy); err != nil {
							t.Fatal(err)
						}
						for _, row := range legacy {
							for _, turn := range row.Turns {
								if _, ok := turn["tenant_known"]; ok {
									t.Fatalf("rich presence leaked into legacy: %s", body)
								}
								if _, ok := turn["department_known"]; ok {
									t.Fatalf("rich presence leaked into legacy: %s", body)
								}
							}
						}
					}
				})
			}
		}
	}
}
