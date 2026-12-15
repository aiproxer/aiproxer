package backendplugin

import (
	"context"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func negotiationTestServer() *GRPCServer {
	return NewGRPCServer(ProtocolOffer{
		Major: ProtocolMajorV2, Minor: ProtocolMinorOrderedItems, DisableTransportRetries: true,
		Features: []Feature{{Name: FeatureOrderedItems}, {Name: "count_tokens"}},
	}, nil)
}

func negotiateDirect(t *testing.T, s *GRPCServer) string {
	t.Helper()
	resp, err := s.Negotiate(context.Background(), &backendpluginv1.NegotiateRequest{
		HostMajor: ProtocolMajorV2, HostMinor: ProtocolMinorOrderedItems, DisableTransportRetries: true,
		HostFeatures: []*backendpluginv1.Feature{{Name: FeatureOrderedItems}, {Name: "count_tokens"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetCompatible() || resp.GetNegotiationToken() == "" {
		t.Fatalf("want compatible token, got %+v", resp)
	}
	return resp.GetNegotiationToken()
}

// Orphaned tokens (no Configure) must not accumulate without bound.
func TestGRPCServer_NegotiatePendingBounded(t *testing.T) {
	t.Parallel()
	s := negotiationTestServer()
	for range maxPendingNegotiations + 10 {
		negotiateDirect(t, s)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.negotiations) > maxPendingNegotiations {
		t.Fatalf("pending negotiations = %d, want <= %d", len(s.negotiations), maxPendingNegotiations)
	}
}

// When pending tokens exceed the cap, the oldest minted tokens are the
// ones evicted; the newest remain redeemable.
func TestGRPCServer_NegotiateEvictsOldestPendingFirst(t *testing.T) {
	t.Parallel()
	s := negotiationTestServer()
	const extra = 10
	var tokens []string
	for range maxPendingNegotiations + extra {
		tokens = append(tokens, negotiateDirect(t, s))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.negotiations) != maxPendingNegotiations {
		t.Fatalf("pending negotiations = %d, want %d", len(s.negotiations), maxPendingNegotiations)
	}
	for _, tok := range tokens[:extra] {
		if _, ok := s.negotiations[tok]; ok {
			t.Fatalf("oldest token %q must be evicted", tok)
		}
	}
	if _, ok := s.negotiations[tokens[extra]]; !ok {
		t.Fatalf("token %q (first retained) must still be pending", tokens[extra])
	}
	if _, ok := s.negotiations[tokens[len(tokens)-1]]; !ok {
		t.Fatalf("newest token %q must still be pending", tokens[len(tokens)-1])
	}
}

// Eviction must follow mint order even when two tokens share a mintedAt
// timestamp (coarse clocks): the later-minted token must not be evicted
// merely because its random token text sorts first.
func TestGRPCServer_NegotiateEvictsOldestMintedOnTimestampTie(t *testing.T) {
	t.Parallel()
	s := negotiationTestServer()
	// Find a pair whose mint order and token-text order disagree: the
	// second-minted token sorts before the first.
	var oldest, newer string
	for range 100 {
		a, b := negotiateDirect(t, s), negotiateDirect(t, s)
		if b < a {
			oldest, newer = a, b
			break
		}
	}
	if oldest == "" {
		t.Fatal("could not mint a token pair with reversed text order")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Keep only the pair, at one identical mint time.
	fresh := s.negotiations[oldest]
	fresh.mintedAt = time.Now()
	later := s.negotiations[newer]
	later.mintedAt = fresh.mintedAt
	s.negotiations = map[string]pendingNegotiation{
		oldest: fresh,
		newer:  later,
	}
	s.evictOldestNegotiationLocked()
	if _, ok := s.negotiations[oldest]; ok {
		t.Fatal("oldest minted token must be evicted on a timestamp tie")
	}
	if _, ok := s.negotiations[newer]; !ok {
		t.Fatal("newer token must survive eviction on a timestamp tie")
	}
}

// An expired token left below the cap is pruned by a later Negotiate call,
// not only refused at Configure.
func TestGRPCServer_NegotiatePrunesExpiredPendingBelowCap(t *testing.T) {
	t.Parallel()
	s := negotiationTestServer()
	stale := negotiateDirect(t, s)
	s.mu.Lock()
	pending := s.negotiations[stale]
	pending.mintedAt = time.Now().Add(-pendingNegotiationTTL - time.Minute)
	s.negotiations[stale] = pending
	s.mu.Unlock()

	fresh := negotiateDirect(t, s)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.negotiations[stale]; ok {
		t.Fatal("expired token must be pruned on Negotiate")
	}
	if _, ok := s.negotiations[fresh]; !ok {
		t.Fatal("fresh token must be pending after Negotiate")
	}
	if len(s.negotiations) != 1 {
		t.Fatalf("pending negotiations = %d, want 1", len(s.negotiations))
	}
}

func TestGRPCServer_ExpiredNegotiationTokenRejected(t *testing.T) {
	t.Parallel()
	s := negotiationTestServer()
	token := negotiateDirect(t, s)
	s.mu.Lock()
	pending := s.negotiations[token]
	pending.mintedAt = time.Now().Add(-pendingNegotiationTTL - time.Minute)
	s.negotiations[token] = pending
	s.mu.Unlock()

	_, err := s.Configure(context.Background(), &backendpluginv1.ConfigureRequest{
		InstanceId: "i1", NegotiationToken: token,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expired token Configure err = %v, want FailedPrecondition", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.negotiations) != 0 {
		t.Fatalf("expired token retained: %d pending", len(s.negotiations))
	}
}
