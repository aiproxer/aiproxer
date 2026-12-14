package anthropicmessages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

// Targets accumulate one per cache-evidenced turn and are normally released
// by the keepwarm consumer; with that consumer absent they must still be
// bounded, evicting the oldest handle (which then renews as stale).
func TestCacheController_TargetsBoundedEvictsOldest(t *testing.T) {
	t.Parallel()
	controller, err := NewCacheController(CacheControllerConfig{BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	controller.maxTargets = 3
	read := int64(100)
	total := int64(100)
	issue := func() promptcache.Observation {
		t.Helper()
		observation, err := controller.IssueTarget(CacheTarget{
			ALegID: "a", BLegID: "b", BackendInstanceID: "anthropic", TargetID: "target", GenerationID: "generation", Model: "claude", TTL: "5m",
			Renewal:   RenewalSnapshot{RawRequest: json.RawMessage(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`)},
			Evidence:  promptcache.CacheEvidence{CacheReadTokens: &read, TotalTokens: &total},
			AccountID: "c0",
		}, time.Unix(100, 0).UTC())
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}
	var observations []promptcache.Observation
	for range 5 {
		observations = append(observations, issue())
	}
	if got := controller.TargetCount(); got != 3 {
		t.Fatalf("TargetCount = %d, want bound 3", got)
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: observations[0].Handle, OperationID: "keepwarm:test:1"})
	if !errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatalf("oldest handle renew err = %v, want ErrStaleHandle after eviction", err)
	}
	// The newest handle survives eviction: renewal reaches the HTTP call and
	// fails on connection, not on stale-handle grounds.
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: observations[4].Handle, OperationID: "keepwarm:test:1"})
	if errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatal("newest handle must survive eviction")
	}
}

// Renewal reuses the same handle with sliding expiry, so a successfully
// renewed handle is recently active and must not be the eviction victim
// ahead of never-renewed handles issued after it.
func TestCacheController_RenewedHandleSurvivesEviction(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":1,"output_tokens":0,"cache_read_input_tokens":100}}`))
	}))
	defer server.Close()

	controller, err := NewCacheController(CacheControllerConfig{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	controller.maxTargets = 3
	read := int64(100)
	total := int64(100)
	issue := func() promptcache.Observation {
		t.Helper()
		observation, err := controller.IssueTarget(CacheTarget{
			ALegID: "a", BLegID: "b", BackendInstanceID: "anthropic", TargetID: "target", GenerationID: "generation", Model: "claude", TTL: "5m",
			Renewal:   RenewalSnapshot{RawRequest: json.RawMessage(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`)},
			Evidence:  promptcache.CacheEvidence{CacheReadTokens: &read, TotalTokens: &total},
			AccountID: "c0",
		}, time.Unix(100, 0).UTC())
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}
	first := issue()
	second := issue()
	issue()

	resp, err := controller.Renew(context.Background(), promptcache.RenewRequest{Handle: first.Handle, OperationID: "keepwarm:test:1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Result.Status != promptcache.Renewed {
		t.Fatalf("renew status = %q, want %q", resp.Result.Status, promptcache.Renewed)
	}

	issue()
	if got := controller.TargetCount(); got != 3 {
		t.Fatalf("TargetCount = %d, want bound 3", got)
	}
	// The renewed handle survives; the never-renewed second handle is evicted.
	resp, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: first.Handle, OperationID: "keepwarm:test:2"})
	if err != nil {
		t.Fatalf("renewed handle renew err = %v, want renewal, not eviction", err)
	}
	if resp.Result.Status != promptcache.Renewed {
		t.Fatalf("renewed handle status = %q, want %q", resp.Result.Status, promptcache.Renewed)
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: second.Handle, OperationID: "keepwarm:test:3"})
	if !errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatalf("never-renewed handle renew err = %v, want ErrStaleHandle after eviction", err)
	}
}

func TestCacheController_MaxTargetsFromConfig(t *testing.T) {
	t.Parallel()
	controller, err := NewCacheController(CacheControllerConfig{BaseURL: "http://127.0.0.1:9", MaxTargets: 2})
	if err != nil {
		t.Fatal(err)
	}
	read := int64(100)
	total := int64(100)
	for range 3 {
		_, err := controller.IssueTarget(CacheTarget{
			ALegID: "a", BLegID: "b", BackendInstanceID: "anthropic", TargetID: "target", GenerationID: "generation", Model: "claude", TTL: "5m",
			Renewal:   RenewalSnapshot{RawRequest: json.RawMessage(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`)},
			Evidence:  promptcache.CacheEvidence{CacheReadTokens: &read, TotalTokens: &total},
			AccountID: "c0",
		}, time.Unix(100, 0).UTC())
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := controller.TargetCount(); got != 2 {
		t.Fatalf("TargetCount = %d, want config bound 2", got)
	}
}

// The count and per-target bounds alone would allow 2048 x 1 MiB of retained
// snapshots; the total byte budget bounds aggregate heap and evicts oldest-first.
func TestCacheController_TotalBytesBoundEvictsOldest(t *testing.T) {
	t.Parallel()
	raw := `{"model":"claude","messages":[{"role":"user","content":"hi"}]}`
	controller, err := NewCacheController(CacheControllerConfig{
		BaseURL: "http://127.0.0.1:9", MaxTotalBytes: len(raw)*2 - 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	read := int64(100)
	total := int64(100)
	issue := func() promptcache.Observation {
		t.Helper()
		observation, err := controller.IssueTarget(CacheTarget{
			ALegID: "a", BLegID: "b", BackendInstanceID: "anthropic", TargetID: "target", GenerationID: "generation", Model: "claude", TTL: "5m",
			Renewal:   RenewalSnapshot{RawRequest: json.RawMessage(raw)},
			Evidence:  promptcache.CacheEvidence{CacheReadTokens: &read, TotalTokens: &total},
			AccountID: "c0",
		}, time.Unix(100, 0).UTC())
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}
	var observations []promptcache.Observation
	for range 3 {
		observations = append(observations, issue())
	}
	if got := controller.TargetCount(); got != 1 {
		t.Fatalf("TargetCount = %d, want byte bound to retain 1", got)
	}
	controller.mu.Lock()
	retained := controller.totalBytes
	controller.mu.Unlock()
	if retained != len(raw) {
		t.Fatalf("retained snapshot bytes = %d, want %d", retained, len(raw))
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: observations[0].Handle, OperationID: "keepwarm:test:1"})
	if !errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatalf("evicted handle renew err = %v, want ErrStaleHandle", err)
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: observations[2].Handle, OperationID: "keepwarm:test:1"})
	if errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatal("newest handle must survive byte eviction")
	}
}

// Targets past their sliding expiry are swept on issue instead of being
// retained until LRU eviction or release.
func TestCacheController_ExpiredTargetsSweptOnIssue(t *testing.T) {
	t.Parallel()
	controller, err := NewCacheController(CacheControllerConfig{BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	read := int64(100)
	total := int64(100)
	issueAt := func(at time.Time) promptcache.Observation {
		t.Helper()
		observation, err := controller.IssueTarget(CacheTarget{
			ALegID: "a", BLegID: "b", BackendInstanceID: "anthropic", TargetID: "target", GenerationID: "generation", Model: "claude", TTL: "5m",
			Renewal:   RenewalSnapshot{RawRequest: json.RawMessage(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`)},
			Evidence:  promptcache.CacheEvidence{CacheReadTokens: &read, TotalTokens: &total},
			AccountID: "c0",
		}, at)
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}
	t0 := time.Unix(100, 0).UTC()
	first := issueAt(t0)
	second := issueAt(t0.Add(6 * time.Minute))
	if got := controller.TargetCount(); got != 1 {
		t.Fatalf("TargetCount = %d, want expired target swept", got)
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: first.Handle, OperationID: "keepwarm:test:1"})
	if !errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatalf("expired handle renew err = %v, want ErrStaleHandle", err)
	}
	_, err = controller.Renew(context.Background(), promptcache.RenewRequest{Handle: second.Handle, OperationID: "keepwarm:test:1"})
	if errors.Is(err, promptcache.ErrStaleHandle) {
		t.Fatal("unexpired handle must survive expiry sweep")
	}
}
