package configreload

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
)

func TestPolicyWindows_InactiveFullKeysAndTargetBounds(t *testing.T) {
	for _, family := range []string{"identities", "sessions", "backends"} {
		t.Run(family, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				installs := 0
				s, err := policyautomation.New(policyautomation.Inputs{ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("critical") }, ValidateTargets: func(policyautomation.Contributions) error { return nil }, Publish: func(policyautomation.Contributions) error { installs++; return nil }})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, &policyCoord{serve: NewPolicyAutomationHandler(s)})
				if err != nil {
					t.Fatal(err)
				}
				body := func(first, count int) string {
					in := map[string]any{"start": "2000-01-02T00:00:00Z", "end": "2000-01-03T00:00:00Z"}
					var targets []any
					for j := range count {
						id := fmt.Sprintf("t%d", first+j)
						switch family {
						case "identities":
							targets = append(targets, map[string]string{"kind": "credential", "id": "same", "tenant": id})
						case "sessions":
							targets = append(targets, map[string]string{"id": "same", "tenant": id})
						default:
							targets = append(targets, id)
						}
					}
					in[family] = targets
					raw, err := json.Marshal(in)
					if err != nil {
						t.Fatal(err)
					}
					return string(raw)
				}
				route := PolicyAutomationPath + "/windows/"
				// 64 distinct full qualified keys per definition; all are inactive.
				for i := range 4 {
					policyCall(t, h, http.MethodPut, fmt.Sprintf("%skeys%d", route, i), body(i*64, 64), 200)
				}
				before := installs
				policyCall(t, h, http.MethodPut, route+"overflow", body(256, 1), 409)
				policyCall(t, h, http.MethodPut, route+"too-many", body(0, 65), 400)
				if installs != before || len(s.Snapshot().Windows) != 4 {
					t.Fatal("limit rejection installed partial state", installs, before)
				}
				policyCall(t, h, http.MethodDelete, route+"keys0", "", 204)
				policyCall(t, h, http.MethodPut, route+"reused", body(256, 1), 200)
			})
		})
	}
}

func TestPolicyWindows_BoundedUnavailableAndPreparationFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refuse := false
		s, err := policyautomation.New(policyautomation.Inputs{Now: func() time.Time { return time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC) }, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("critical") }, ValidateTargets: func(policyautomation.Contributions) error { return nil }, Publish: func(policyautomation.Contributions) error {
			if refuse {
				return context.Canceled
			}
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		c := &windowCoord{policyCoord: policyCoord{serve: NewPolicyAutomationHandler(s)}, query: func(ctx context.Context) ([]BackendPolicyExclusion, error) { <-ctx.Done(); return nil, ctx.Err() }}
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, c)
		if err != nil {
			t.Fatal(err)
		}
		route := PolicyAutomationPath + "/windows/current"
		start := time.Now()
		text := policyCall(t, h, http.MethodPut, route, windowBody, 200).Body.String()
		if time.Since(start) > 2*time.Second || !strings.Contains(text, `"outcome":"backend-unavailable"`) {
			t.Fatal("inventory unbounded or falsely active", text)
		}
		refuse = true
		policyCall(t, h, http.MethodPut, route, strings.Replace(windowBody, `"id":"key"`, `"id":"replacement"`, 1), 503)
		policyCall(t, h, http.MethodDelete, route, "", 503)
		if state := s.Snapshot(); len(state.Windows) != 1 || state.Windows[0].Definition.Identities[0].ID != "key" || !state.Windows[0].Applied {
			t.Fatal("failed preparation changed accepted definition", state)
		}
	})
}
