package aipruntime_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipruntime"
)

func TestServeWithManagement_OptInAndDrain(t *testing.T) {
	cfgPath, dataAddr := writeServeTestConfig(t)
	managementAddr := reserveServeTestAddress(t)
	t.Setenv("AIP_RELOAD_MANAGEMENT_ADDRESS", managementAddr)
	t.Setenv("AIP_RELOAD_MANAGEMENT_TOKEN", "management-canary-test-123456")
	rt, err := aipruntime.Build(t.Context(), aipruntime.Options{ConfigPath: cfgPath, LogWriter: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(t.Context()) })
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()
	if _, err := client.Get("http://" + managementAddr + "/calls"); err == nil {
		t.Fatal("Build started management without a serve opt-in")
	}
	serveCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.ServeWithManagement(serveCtx) }()
	awaitPublicServeReady(t, client, dataAddr)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+managementAddr+"/calls", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer management-canary-test-123456")
	resp, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("management response: %d %s (%v)", resp.StatusCode, body, err)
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
	if _, err := client.Get("http://" + managementAddr + "/calls"); err == nil {
		t.Fatal("management listener survived host shutdown")
	}
}
