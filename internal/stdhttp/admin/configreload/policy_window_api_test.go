package configreload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/internal/testkit"
)

const windowBody = `{"start":"2000-01-01T00:00:00Z","end":"2000-01-02T00:00:00Z","identities":[{"kind":"credential","id":"key","tenant":"tenant","department":"dept"}],"sessions":[{"id":"absent","tenant":"tenant"}],"backends":["present","missing"]}`

type windowCoord struct {
	policyCoord
	query   func(context.Context) ([]BackendPolicyExclusion, error)
	queries int
}

func (c *windowCoord) BackendPolicyExclusions(ctx context.Context) ([]BackendPolicyExclusion, error) {
	c.queries++
	if c.query == nil {
		return nil, errors.New("inventory-secret")
	}
	return c.query(ctx)
}

func TestPolicyWindows_StrictCRUDCapacityAndAudit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		installs := 0
		service, err := policyautomation.New(policyautomation.Inputs{Now: func() time.Time { return time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC) }, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("critical") }, ValidateTargets: func(policyautomation.Contributions) error { return nil }, Publish: func(policyautomation.Contributions) error { installs++; return nil }, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = service.Close() }()
		c := &windowCoord{policyCoord: policyCoord{serve: NewPolicyAutomationHandler(service)}}
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, c)
		if err != nil {
			t.Fatal(err)
		}
		route := PolicyAutomationPath + "/windows/combined"
		policyCall(t, h, http.MethodGet, route, "", 404)
		policyCall(t, h, http.MethodGet, PolicyAutomationPath+"/windows", "", 200)
		invalid := []string{"null", "[]", "{}", windowBody + ` {}`, strings.Replace(windowBody, `"start":`, `"unknown":1,"start":`, 1), strings.Replace(windowBody, `"start":`, `"start":"2000-01-01T00:00:00Z","start":`, 1), strings.Replace(windowBody, `"kind":"credential"`, `"kind":"credential","kind":"principal"`, 1), strings.Replace(windowBody, `"tenant":"tenant"`, `"tenant":""`, 1), strings.Replace(windowBody, `"tenant":"tenant"`, `"tenant":null`, 1), strings.Replace(windowBody, `"kind":"credential"`, `"Kind":"credential"`, 1), strings.Replace(windowBody, `"tenant":"tenant",`, ``, 1), strings.Replace(windowBody, `"kind":"credential"`, `"kind":"source"`, 1), strings.Replace(windowBody, `"id":"key"`, `"id":""`, 1), strings.Replace(windowBody, `2000-01-02T00:00:00Z`, `2000-03-02T00:00:00Z`, 1), strings.Replace(windowBody, `2000-01-02T00:00:00Z`, `2000-01-01T00:00:00Z`, 1), strings.Replace(windowBody, `2000-01-01T00:00:00Z`, `2000-01-01T01:00:00+01:00`, 1), strings.Repeat(" ", 4097) + windowBody}
		for _, body := range invalid {
			policyCall(t, h.Mux(), http.MethodPut, route, body, 400)
		}
		if installs != 0 || len(service.Snapshot().Windows) != 0 || c.queries != 0 {
			t.Fatal("invalid request changed or queried owners", installs, c.queries)
		}
		for _, path := range []string{route + "?", route + "?id=a&id=a", route + "/extra", PolicyAutomationPath + "/windows/", PolicyAutomationPath + "//windows/a", PolicyAutomationPath + "/windows/%61", PolicyAutomationPath + "/windows/..", PolicyAutomationPath + "/windows/api_key=canary", PolicyAutomationPath + "/windows/" + strings.Repeat("a", 129)} {
			policyCall(t, h.Mux(), http.MethodPut, path, windowBody, 400)
		}
		w := policyCall(t, h, http.MethodPut, route, windowBody, 200)
		var row map[string]any
		if json.Unmarshal(w.Body.Bytes(), &row) != nil || row["actor"] != "frozen-operator" || row["applied"] != true || row["status"] != "degraded" || row["outcome"] != "backend-unavailable" {
			t.Fatalf("dishonest accepted status: %s", w.Body)
		}
		before := installs
		policyCall(t, h, http.MethodPut, route, windowBody, 200)
		if installs != before {
			t.Fatal("identical PUT republished")
		}
		root := policyCall(t, h, http.MethodGet, PolicyAutomationPath, "", 200).Body.String()
		for _, part := range []string{`"lifetime":"process_local"`, `"max_windows":32`, `"max_window_targets":64`, `"max_automatic_targets_per_family":256`, `"windows":[`, `"sources":[]`} {
			if !strings.Contains(root, part) {
				t.Fatal("root missing bounded combined status", part, root)
			}
		}
		policyCall(t, h, http.MethodGet, route, "unexpected", 400)
		policyCall(t, h, http.MethodPost, route, windowBody, 405)
		policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/windows", windowBody, 405)
		policyCall(t, h, http.MethodDelete, route, "", 204)
		policyCall(t, h, http.MethodGet, route, "", 404)
		policyCall(t, h, http.MethodDelete, route, "", 404)
		for i := range 32 {
			policyCall(t, h, http.MethodPut, fmt.Sprintf("%s/windows/w%d", PolicyAutomationPath, i), windowBody, 200)
		}
		policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/windows/overflow", windowBody, 409)
		if err := service.Close(); err != nil {
			t.Fatal(err)
		}
		policyCall(t, h, http.MethodPut, route, windowBody, 503)
		policyCall(t, h, http.MethodDelete, route, "", 503)
		if !strings.Contains(logs.String(), "actor=frozen-operator") || !strings.Contains(logs.String(), "event=removed") {
			t.Fatal("missing safe window audits", logs.String())
		}
		for _, secret := range []string{"inventory-secret", "Bearer ", "https://", `id=key`} {
			if strings.Contains(logs.String(), secret) {
				t.Fatal("unsafe audit", logs.String())
			}
		}
	})
}

func TestPolicyWindows_AcceptedBackendObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2000, 1, 1, 12, 0, 0, 0, time.UTC)
		published := false
		service, err := policyautomation.New(policyautomation.Inputs{Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("critical") }, ValidateTargets: func(policyautomation.Contributions) error { return nil }, Publish: func(in policyautomation.Contributions) error { published = len(in.Backends) > 0; return nil }})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = service.Close() }()
		present := true
		unavailable := false
		c := &windowCoord{policyCoord: policyCoord{serve: NewPolicyAutomationHandler(service)}}
		c.query = func(context.Context) ([]BackendPolicyExclusion, error) {
			if !published {
				t.Fatal("inventory queried before window publication")
			}
			if unavailable {
				return nil, errors.New("credentials-do-not-expose")
			}
			return []BackendPolicyExclusion{{ID: "present", Present: present, ExpiresAt: now.Add(24 * time.Hour)}, {ID: "missing", Present: false, ExpiresAt: now.Add(24 * time.Hour)}}, nil
		}
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, c)
		if err != nil {
			t.Fatal(err)
		}
		route := PolicyAutomationPath + "/windows/current"
		check := func(wantStatus, wantPresent string, method, body string) {
			t.Helper()
			text := policyCall(t, h, method, route, body, 200).Body.String()
			for _, part := range []string{`"status":"` + wantStatus + `"`, `"id":"present","status":"` + wantPresent + `"`, `"id":"missing","status":"missing"`} {
				if !strings.Contains(text, part) {
					t.Fatalf("dishonest inventory status: missing %s: %s", part, text)
				}
			}
		}
		check("active", "active", http.MethodPut, windowBody)
		present = false
		check("active", "missing", http.MethodGet, "")
		present = true
		check("active", "active", http.MethodGet, "")
		unavailable = true
		text := policyCall(t, h, http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(text, `"status":"degraded"`) || !strings.Contains(text, `"outcome":"backend-unavailable"`) || strings.Contains(text, "credentials-do-not-expose") {
			t.Fatal(text)
		}
		unavailable = false
		c.query = func(context.Context) ([]BackendPolicyExclusion, error) { return nil, nil }
		text = policyCall(t, h, http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(text, `"status":"unobserved"`) || !strings.Contains(text, `"status":"degraded"`) {
			t.Fatal("absent aggregate row fabricated presence", text)
		}
		future := strings.ReplaceAll(strings.ReplaceAll(windowBody, "2000-01-01", "2000-01-03"), "2000-01-02", "2000-01-04")
		text = policyCall(t, h, http.MethodPut, route, future, 200).Body.String()
		if !strings.Contains(text, `"status":"scheduled"`) || strings.Contains(text, `"status":"missing"`) || strings.Contains(text, `"status":"active"`) {
			t.Fatal("scheduled inventory guessed from absent row", text)
		}
	})
}

// The accepted-generation inventory read can outlive a window end; the
// projected status must still report the expiry the admission owners already
// enforce instead of a false backend-unavailable degradation.
func TestPolicyWindows_DeadlineStraddlingReadReportsExpiry(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		service, err := policyautomation.New(policyautomation.Inputs{
			Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock,
			CriticalFailure: func() { t.Error("critical") },
			ValidateTargets: func(policyautomation.Contributions) error { return nil },
			Publish:         func(policyautomation.Contributions) error { return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = service.Close() }()
		straddle := false
		c := &windowCoord{policyCoord: policyCoord{serve: NewPolicyAutomationHandler(service)}}
		c.query = func(context.Context) ([]BackendPolicyExclusion, error) {
			if straddle {
				now = base.Add(2 * time.Hour)
			}
			return nil, nil
		}
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, c)
		if err != nil {
			t.Fatal(err)
		}
		route := PolicyAutomationPath + "/windows/straddle"
		body := fmt.Sprintf(`{"start":%q,"end":%q,"backends":["present"]}`, base.Format(time.RFC3339), base.Add(time.Hour).Format(time.RFC3339))
		policyCall(t, h, http.MethodPut, route, body, 200)
		straddle = true
		text := policyCall(t, h, http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(text, `"status":"expired"`) || !strings.Contains(text, `"applied":false`) || strings.Contains(text, `"backend-unavailable"`) {
			t.Fatalf("deadline-straddling inventory read mislabeled expiry as degradation: %s", text)
		}
	})
}
