package policyautomation_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func ownerPublisher(owner *coregeoip.IPBlocks) func(policyautomation.Contributions) error {
	return func(in policyautomation.Contributions) error {
		rules := make([]coregeoip.IPBlock, 0, len(in.IPBlocks))
		for _, rule := range in.IPBlocks {
			deadline := rule.ExpiresAt
			rules = append(rules, coregeoip.IPBlock{Prefix: rule.Prefix, ExpiresAt: &deadline})
		}
		prepared, err := coregeoip.PrepareAutomaticIPBlocks(rules)
		if err != nil {
			return err
		}
		owner.InstallAutomatic(prepared)
		return nil
	}
}

func TestService_InstallThenPanicIsTerminalNotNoInstall(t *testing.T) {
	owner := coregeoip.NewIPBlocks(time.Now)
	deadline := time.Now().Add(time.Hour)
	prepared, err := coregeoip.PrepareAutomaticIPBlocks([]coregeoip.IPBlock{{Prefix: netip.MustParsePrefix("198.51.100.1/32"), ExpiresAt: &deadline}})
	if err != nil {
		t.Fatal(err)
	}
	owner.InstallAutomatic(prepared)
	service, err := policyautomation.New(policyautomation.Inputs{
		CriticalFailure: func() {},
		ParseIPBlock:    coregeoip.ParseIPBlock,
		Publish: func(in policyautomation.Contributions) error {
			if err := ownerPublisher(owner)(in); err != nil {
				return err
			}
			panic("private publication payload")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer closeService(t, service)
	// Only the initial RED uses a test-boundary recovery: no worker has started.
	escaped := false
	var putErr error
	func() {
		defer func() { escaped = recover() != nil }()
		_, putErr = service.PutSource(context.Background(), "a", definition("a"), actor)
	}()
	if escaped || !errors.Is(putErr, policyautomation.ErrCritical) {
		t.Fatalf("publication must return safe critical failure, escaped=%t error=%v", escaped, putErr)
	}
	assertDenied(t, owner, "198.51.100.1", false)
	if !service.Snapshot().Closed {
		t.Fatal("install-then-panic left service open despite unknown publication")
	}
}

var actor = management.Grant{Actor: "management-api"}

func definition(path string) policyautomation.SourceDefinition {
	return policyautomation.SourceDefinition{URL: "https://feed.invalid/" + path, Mode: "reputation", RefreshInterval: time.Minute, MaxStale: 2 * time.Minute}
}

func TestService_TwoSourcesComposeWithActualManualOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		if _, err := owner.Put(netip.MustParsePrefix("192.0.2.0/24"), 0, ""); err != nil {
			t.Fatal(err)
		}
		bodyA := "198.51.100.1\n203.0.113.1\n"
		client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/a" {
				return response(bodyA), nil
			}
			return response("203.0.113.1\n198.51.100.2\n"), nil
		})}
		service, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, Now: time.Now, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(owner), HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, service)
		if _, err := service.PutSource(context.Background(), "a", definition("a"), actor); err != nil {
			t.Fatal(err)
		}
		if _, err := service.PutSource(context.Background(), "b", definition("b"), actor); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for _, addr := range []string{"192.0.2.9", "198.51.100.1", "198.51.100.2", "203.0.113.1"} {
			if !owner.Denied(netip.MustParseAddr(addr)) {
				t.Fatalf("actual IPBlocks owner did not deny independent contribution %s", addr)
			}
		}
		shared := netip.MustParsePrefix("203.0.113.1/32")
		if _, err := owner.Put(shared, 0, "manual after automatic"); err != nil {
			t.Fatal(err)
		}
		bodyA = "198.51.100.3\n203.0.113.1\n"
		<-time.After(time.Minute) // Advance the synctest clock to the refresh boundary.
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "198.51.100.3", true)
		assertDenied(t, owner, "198.51.100.2", true)
		if removed, err := service.DeleteSource(context.Background(), "a", actor); err != nil || !removed {
			t.Fatalf("delete a: %v %v", removed, err)
		}
		assertDenied(t, owner, "198.51.100.3", false)
		assertDenied(t, owner, "203.0.113.1", true)
		owner.Delete(shared)
		assertDenied(t, owner, "203.0.113.1", true)
		if err := owner.ApplySnapshot(10, []coregeoip.IPBlockRule{{IPBlock: coregeoip.IPBlock{Prefix: netip.MustParsePrefix("192.0.2.0/24")}}}); err != nil {
			t.Fatal(err)
		}
		assertDenied(t, owner, "203.0.113.1", true)
		if removed, err := service.DeleteSource(context.Background(), "b", actor); err != nil || !removed {
			t.Fatalf("delete b: %v %v", removed, err)
		}
		assertDenied(t, owner, "203.0.113.1", false)
		assertDenied(t, owner, "198.51.100.2", false)
		assertDenied(t, owner, "192.0.2.9", true)
		if len(owner.List()) != 1 {
			t.Fatal("automatic operations changed manual view")
		}
	})
}
