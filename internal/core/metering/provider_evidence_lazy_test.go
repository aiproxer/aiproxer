package metering

import "testing"

// TestProviderEvidenceBufferStartsLazy pins the #3049 per-stream footprint
// contract: a buffer is created for every backend stream, including streams
// that never emit usage evidence, so construction must retain no maps. The
// maps are allocated lazily by Add/Drain on first use.
func TestProviderEvidenceBufferStartsLazy(t *testing.T) {
	t.Parallel()

	b := NewProviderEvidenceBuffer()
	if b.lastFingerprint != nil || b.lastRevision != nil || b.lastObservation != nil || b.anchorSizes != nil || b.lossCauses != nil {
		t.Fatalf("new buffer must start with nil maps, got fingerprint=%v revision=%v observation=%v anchors=%v loss=%v",
			b.lastFingerprint != nil, b.lastRevision != nil, b.lastObservation != nil, b.anchorSizes != nil, b.lossCauses != nil)
	}
	if b.drafts != nil || b.lossDrafts != nil {
		t.Fatalf("new buffer must start with nil slices, got drafts=%v lossDrafts=%v", b.drafts != nil, b.lossDrafts != nil)
	}

	// First use allocates what it needs and still drains a valid
	// observation through the trusted binding.
	b.BindEconomicEvidence(testObservationIdentity())
	b.AddUsageEvent(providerUsageEvent(3, 2), "test.provider.v2")
	if got := b.DrainEconomicObservations(); len(got) != 1 {
		t.Fatalf("drained observations = %d, want 1", len(got))
	}
}
