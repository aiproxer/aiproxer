package controlplane

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	concurrencyapp "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	concurrencydomain "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

type dispatchQueries struct {
	cp.Queries
	calls    []any
	contexts []context.Context
}

func (q *dispatchQueries) record(ctx context.Context, v any) {
	q.calls = append(q.calls, v)
	q.contexts = append(q.contexts, ctx)
}

func (q *dispatchQueries) Status(ctx context.Context) (cp.CapabilityStatus, error) {
	q.record(ctx, "status")
	return cp.CapabilityStatus{}, nil
}

func (q *dispatchQueries) Sessions(ctx context.Context, v cp.SessionQuery) (cp.Page[cp.SessionSummary], error) {
	q.record(ctx, v)
	return cp.Page[cp.SessionSummary]{}, nil
}

func (q *dispatchQueries) Attempts(ctx context.Context, v cp.AttemptQuery) (cp.Page[cp.AttemptRow], error) {
	q.record(ctx, v)
	return cp.Page[cp.AttemptRow]{}, nil
}

func (q *dispatchQueries) Usage(ctx context.Context, v cp.UsageQuery) (cp.Page[cp.UsageRow], error) {
	q.record(ctx, v)
	return cp.Page[cp.UsageRow]{}, nil
}

func (q *dispatchQueries) UsageAggregate(ctx context.Context, v cp.UsageAggregateQuery) (cp.Page[cp.UsageAggregate], error) {
	q.record(ctx, v)
	return cp.Page[cp.UsageAggregate]{}, nil
}

func (q *dispatchQueries) PolicyAudit(ctx context.Context, v cp.EvidenceQuery) (cp.Page[cp.PolicyAuditRow], error) {
	q.record(ctx, v)
	return cp.Page[cp.PolicyAuditRow]{}, nil
}

func (q *dispatchQueries) Events(ctx context.Context, v cp.EventQuery) (cp.Page[cp.Event], error) {
	q.record(ctx, v)
	return cp.Page[cp.Event]{}, nil
}

type dispatchReadiness struct{ calls int }

func (q *dispatchReadiness) Report(context.Context) (cp.ReadinessReport, error) {
	q.calls++
	return cp.ReadinessReport{}, nil
}

type dispatchAccounting struct{ calls []any }

func (q *dispatchAccounting) Status(context.Context) (cp.AccountingAuthorityStatus, error) {
	q.calls = append(q.calls, "status")
	return cp.AccountingAuthorityStatus{}, nil
}

func (q *dispatchAccounting) Limits(_ context.Context, v cp.AccountingLimitStatusQuery) (LimitStatusResult, error) {
	q.calls = append(q.calls, v)
	return LimitStatusResult{State: QueryStateReady}, nil
}

func (q *dispatchAccounting) Decisions(_ context.Context, v cp.AccountingDecisionQuery) (DecisionHistoryResult, error) {
	q.calls = append(q.calls, v)
	return DecisionHistoryResult{State: QueryStateReady}, nil
}

type dispatchConcurrency struct{ calls []string }

func (q *dispatchConcurrency) ReadinessDomain(context.Context) (concurrencydomain.Readiness, error) {
	q.calls = append(q.calls, "readiness")
	return concurrencydomain.Readiness{}, nil
}

func (q *dispatchConcurrency) RulesSnapshot(context.Context) (concurrencyapp.RuleSnapshot, error) {
	q.calls = append(q.calls, "rules")
	return concurrencyapp.RuleSnapshot{}, nil
}

func (*dispatchConcurrency) Query(context.Context, concurrencyapp.QueryCommand) (concurrencyapp.QueryResult, error) {
	panic("no rules")
}

type dispatchLeases struct {
	authority.ConcurrencyProvider
	calls []authority.LeaseQuery
}

func (q *dispatchLeases) QueryLeases(_ context.Context, v authority.LeaseQuery) (authority.LeasePage, error) {
	q.calls = append(q.calls, v)
	return authority.LeasePage{}, nil
}

func TestQueryDispatchCharacterization_Precedence(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		q, a, ready, svc, leases := &dispatchQueries{}, &dispatchAccounting{}, &dispatchReadiness{}, &dispatchConcurrency{}, &dispatchLeases{}
		var opts Options
		var ao AuthorityOptions
		var co ConcurrencyOptions
		if enabled {
			opts = Options{Queries: q, ReadinessReport: ready}
			ao.Queries = a
			co.Provider = leases
			co.Service = svc
		}
		for _, family := range []struct {
			h     http.Handler
			paths []string
		}{
			{NewHandler(opts), []string{"/", "/status", "/readiness", "/sessions", "/attempts", "/usage", "/usage/aggregate", "/policy-audit", "/events"}},
			{NewAccountingAuthorityHandler(ao), []string{"/", "/status", "/limits", "/decision-history"}},
			{NewConcurrencyAuthorityHandler(co), []string{"/leases/status", "/leases", "/leases/capacity"}},
		} {
			for _, path := range family.paths {
				for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodGet} {
					rr := httptest.NewRecorder()
					family.h.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
					want, body, allow := 404, "{\"error\":\"disabled\"}\n", ""
					if enabled {
						want = 405
						body = "{\"error\":\"method_not_allowed\"}\n"
						allow = "GET"
						if method == http.MethodGet {
							want = 200
							body = ""
							allow = ""
						}
					}
					if rr.Code != want || rr.Header().Get("Allow") != allow || (body != "" && rr.Body.String() != body) {
						t.Fatalf("enabled=%v %s %s: %d %q %q", enabled, method, path, rr.Code, rr.Header().Get("Allow"), rr.Body.String())
					}
				}
			}
		}
		wantQ, wantA, wantReady, wantSvc, wantLeases := 0, 0, 0, 0, 0
		if enabled {
			wantQ = 7
			wantA = 3
			wantReady = 1
			wantSvc = 2
			wantLeases = 1
		}
		if len(q.calls) != wantQ || len(a.calls) != wantA || ready.calls != wantReady || len(svc.calls) != wantSvc || len(leases.calls) != wantLeases {
			t.Fatalf("unexpected calls: %v %v %v %v %v", q.calls, a.calls, ready.calls, svc.calls, leases.calls)
		}
		for _, h := range []http.Handler{NewHandler(opts), NewAccountingAuthorityHandler(ao)} {
			for _, method := range []string{"GET", "HEAD", "POST"} {
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, httptest.NewRequest(method, "/unknown", nil))
				if rr.Code != 404 || rr.Body.String() != "404 page not found\n" || rr.Header().Get("Allow") != "" {
					t.Fatalf("root fallback: %d %q", rr.Code, rr.Body.String())
				}
			}
		}
	}
}

func TestQueryDispatchCharacterization_IndependentCapabilities(t *testing.T) {
	for _, provider := range []bool{false, true} {
		for _, service := range []bool{false, true} {
			opts := ConcurrencyOptions{}
			if provider {
				opts.Provider = &dispatchLeases{}
			}
			if service {
				opts.Service = &dispatchConcurrency{}
			}
			h := NewConcurrencyAuthorityHandler(opts)
			for _, row := range []struct {
				path      string
				available bool
			}{{"/leases/status", provider || service}, {"/leases", provider}, {"/leases/capacity", service}} {
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, httptest.NewRequest("GET", row.path, nil))
				want := 404
				if row.available {
					want = 200
				}
				if rr.Code != want {
					t.Fatalf("%v/%v %s: %d", provider, service, row.path, rr.Code)
				}
			}
		}
	}
	ready := &dispatchReadiness{}
	h := NewHandler(Options{ReadinessReport: ready})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/readiness", nil))
	if rr.Code != 200 || ready.calls != 1 {
		t.Fatal("readiness must be independent of queries")
	}
}

func TestQueryDispatchCharacterization_PageArguments(t *testing.T) {
	common := cp.CommonFilters{BackendID: "be", Model: "m", SessionID: "session"}
	cursor := cp.Cursor{Token: "next"}
	vis := cp.Visibility("custom")
	for _, row := range []struct {
		path string
		want any
	}{
		{"/sessions", cp.SessionQuery{Common: common, Limit: 7, Cursor: cursor, Visibility: vis}},
		{"/attempts", cp.AttemptQuery{Common: common, Surfaced: "yes", Limit: 7, Cursor: cursor, Visibility: vis}},
		{"/usage", cp.UsageQuery{Common: common, Plane: "reported", Availability: "known", Limit: 7, Cursor: cursor, Visibility: vis}},
		{"/usage/aggregate", cp.UsageAggregateQuery{Common: common, GroupBy: []string{"model", "backend"}, Limit: 7, Cursor: cursor, Visibility: vis}},
		{"/policy-audit", cp.EvidenceQuery{Common: common, Effect: "allow", Category: "audit", Limit: 7, Cursor: cursor, Visibility: vis}},
		{"/events", cp.EventQuery{Common: common, Category: "audit", Limit: 7, Cursor: cursor, Visibility: vis}},
	} {
		q := &dispatchQueries{}
		h := NewHandler(Options{Queries: q})
		req := httptest.NewRequest("GET", row.path+"?limit=7&cursor=+next+&visibility=custom&backend_id=+be+&model=m&session_id=session&surfaced=+yes+&plane=reported&availability=known&group_by=model,,+backend&effect=allow&category=audit", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != 200 || len(q.calls) != 1 || !reflect.DeepEqual(q.calls[0], row.want) || q.contexts[0] != req.Context() {
			t.Fatalf("%s: %d calls=%+v want=%+v", row.path, rr.Code, q.calls, row.want)
		}
		for _, limit := range []string{"", "0", "-1", "bad"} {
			before := len(q.calls)
			rr = httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest("GET", row.path+"?limit="+limit, nil))
			want := 200
			delta := 1
			if limit == "-1" || limit == "bad" {
				want = 400
				delta = 0
			}
			if rr.Code != want || len(q.calls) != before+delta {
				t.Fatalf("%s limit=%q: %d calls=%d", row.path, limit, rr.Code, len(q.calls)-before)
			}
		}
	}
	for _, path := range []string{"/limits", "/decision-history"} {
		q := &dispatchAccounting{}
		h := NewAccountingAuthorityHandler(AuthorityOptions{Queries: q, DefaultPageSize: 3, MaxPageSize: 7})
		for _, limit := range []string{"", "0", "7", "8", "-1", "bad"} {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest("GET", path+"?limit="+limit+"&rule_id=+rule+&cursor=+next+&visibility=custom&backend_id=be&model=m&session_id=session", nil))
			if limit == "8" || limit == "-1" || limit == "bad" {
				code := "invalid_query"
				if limit == "8" {
					code = "too_broad"
				}
				if rr.Code != 400 || rr.Body.String() != fmt.Sprintf("{\"error\":%q}\n", code) {
					t.Fatalf("authority %s %s: %d %s", path, limit, rr.Code, rr.Body.String())
				}
				continue
			}
			n := 3
			if limit == "7" {
				n = 7
			}
			var want any = cp.AccountingLimitStatusQuery{Common: common, RuleID: "rule", Limit: n, Cursor: cursor, Visibility: vis}
			if path == "/decision-history" {
				want = cp.AccountingDecisionQuery{Common: common, RuleID: "rule", Limit: n, Cursor: cursor, Visibility: vis}
			}
			if rr.Code != 200 || !reflect.DeepEqual(q.calls[len(q.calls)-1], want) {
				t.Fatalf("authority %s: %d %+v want=%+v", path, rr.Code, q.calls, want)
			}
		}
		if len(q.calls) != 3 {
			t.Fatalf("authority calls=%d", len(q.calls))
		}
	}
	leases := &dispatchLeases{}
	h := NewConcurrencyAuthorityHandler(ConcurrencyOptions{Provider: leases, DefaultPageSize: 3, MaxPageSize: 7})
	for _, query := range []string{"request_id=+req+&lease_id=+lease+&rule_id=+rule+&state=active&cursor=+next+", "limit=7", "limit=8", "limit=bad", "from=x&limit=bad"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("GET", "/leases?"+query, nil))
		if query == "from=x&limit=bad" && rr.Body.String() != "{\"error\":\"unsupported_filter\",\"filter\":\"from\"}\n" {
			t.Fatalf("filter precedence: %s", rr.Body.String())
		}
	}
	want := []authority.LeaseQuery{{RequestID: "req", LeaseID: "lease", RuleID: "rule", State: "active", Limit: 3, Cursor: "next"}, {Limit: 7}}
	if !reflect.DeepEqual(leases.calls, want) {
		t.Fatalf("leases=%+v", leases.calls)
	}
}
