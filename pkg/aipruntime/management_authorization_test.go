package aipruntime_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipruntime"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// task1DenyAuthorizer mirrors the Enterprise Task-1 posture for the runtime
// attachment proof: the global bearer keeps full authority, a recognized
// delegated credential authenticates to a valid scoped grant and is denied.
type task1DenyAuthorizer struct {
	global string
	token  string
}

func (a task1DenyAuthorizer) Authorize(r *http.Request, _ management.Operation) (management.Grant, error) {
	const prefix = "Bearer "
	got := r.Header.Get("Authorization")
	if len(got) <= len(prefix) || got[:len(prefix)] != prefix {
		return management.Grant{}, management.ErrNotAuthenticated
	}
	switch got[len(prefix):] {
	case a.global:
		return management.Grant{Actor: "management-api"}, nil
	case a.token:
		return management.Grant{Actor: "tenant-a-ops", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}, management.ErrForbidden
	default:
		return management.Grant{}, management.ErrNotAuthenticated
	}
}

func TestServeWithManagementAuthorization_AttachedListener(t *testing.T) {
	cfgPath, dataAddr := writeServeTestConfig(t)
	managementAddr := reserveServeTestAddress(t)
	const global = "management-canary-test-123456"
	const delegated = "delegate-canary-token-abcdef"
	t.Setenv("AIP_RELOAD_MANAGEMENT_ADDRESS", managementAddr)
	t.Setenv("AIP_RELOAD_MANAGEMENT_TOKEN", global)
	rt, err := aipruntime.Build(t.Context(), aipruntime.Options{ConfigPath: cfgPath, LogWriter: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(t.Context()) })
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	serveCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	authorizer := task1DenyAuthorizer{global: global, token: delegated}
	go func() { done <- rt.ServeWithManagementAuthorization(serveCtx, authorizer) }()
	awaitPublicServeReady(t, client, dataAddr)
	get := func(token string) int {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+managementAddr+"/admin/config/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := get(global); got != http.StatusOK {
		t.Fatalf("global bearer with attached authorizer: got %d, want 200", got)
	}
	if got := get(delegated); got != http.StatusForbidden {
		t.Fatalf("recognized delegate with attached authorizer: got %d, want 403", got)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("management serve did not drain")
	}
}

func TestServeWithManagementAuthorization_NilContext(t *testing.T) {
	rt := &aipruntime.Runtime{}
	if err := rt.ServeWithManagementAuthorization(nil, task1DenyAuthorizer{}); err != aipruntime.ErrServeNilContext { //nolint:staticcheck // Verifies the public nil-context rejection contract.
		t.Fatalf("nil context: got %v, want ErrServeNilContext", err)
	}
}
