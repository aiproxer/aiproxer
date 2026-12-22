package usageevidence

import "testing"

// A provider-reported independent leg whose V1 evidence carries no token
// counters or cost, but whose sealed carrier reports positive counted
// images, has billable evidence and must validate.
func TestValidateIndependentLeg_ImageOnlyProviderLeg(t *testing.T) {
	t.Parallel()
	rec := testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-image-only")
	rec.AttemptSeq = 1
	rec.Evidence.InputTokens = Quantity{}
	rec.Evidence.OutputTokens = Quantity{}
	rec.Evidence.CacheReadTokens = Quantity{}
	rec.Evidence.CacheWriteTokens = Quantity{}
	rec.Evidence.ReasoningTokens = Quantity{}
	rec.Evidence.TotalTokens = Quantity{}
	rec.Evidence.Cost = MoneyEvidence{}
	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Family: "openai.chat.v2",
		Counted: map[string]Quantity{
			CountedImageOut: legQ(2, true),
		},
	}
	if err := ValidateIndependentLeg(rec); err != nil {
		t.Fatalf("ValidateIndependentLeg(image-only provider leg) = %v, want nil", err)
	}

	rec.LegUsage = &LegUsage{Source: LegUsageSourceProvider, Family: "openai.chat.v2"}
	if err := ValidateIndependentLeg(rec); err == nil {
		t.Fatal("ValidateIndependentLeg(provider leg without any evidence) = nil, want error")
	}
}

// The same counted-only rule covers the other counted media disjoint
// from the V1 token counters: positive audio seconds or video
// seconds/frames are billable evidence for a provider leg.
func TestValidateIndependentLeg_CountedMediaOnlyProviderLeg(t *testing.T) {
	t.Parallel()
	stripEvidence := func(rec *CallLegUsageRecord) {
		rec.AttemptSeq = 1
		rec.Evidence.InputTokens = Quantity{}
		rec.Evidence.OutputTokens = Quantity{}
		rec.Evidence.CacheReadTokens = Quantity{}
		rec.Evidence.CacheWriteTokens = Quantity{}
		rec.Evidence.ReasoningTokens = Quantity{}
		rec.Evidence.TotalTokens = Quantity{}
		rec.Evidence.Cost = MoneyEvidence{}
	}

	rec := testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-video-only")
	stripEvidence(&rec)
	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Family: "openai.chat.v2",
		Counted: map[string]Quantity{
			CountedVideoInSeconds: legQ(9, true),
			CountedVideoOutFrames: legQ(120, true),
		},
	}
	if err := ValidateIndependentLeg(rec); err != nil {
		t.Fatalf("ValidateIndependentLeg(video-only provider leg) = %v, want nil", err)
	}

	rec = testCallLegUsageRecord(BillingCallID("bc_0123456789abcdef0123456789abcdef"), "b-audio-only")
	stripEvidence(&rec)
	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Family: "openai.chat.v2",
		Counted: map[string]Quantity{
			CountedAudioIn: legQ(12, true),
		},
	}
	if err := ValidateIndependentLeg(rec); err != nil {
		t.Fatalf("ValidateIndependentLeg(audio-only provider leg) = %v, want nil", err)
	}

	rec.LegUsage = &LegUsage{
		Source: LegUsageSourceProvider,
		Family: "openai.chat.v2",
		Counted: map[string]Quantity{
			CountedVideoInSeconds: legQ(0, true),
		},
	}
	if err := ValidateIndependentLeg(rec); err == nil {
		t.Fatal("ValidateIndependentLeg(zero-only counted provider leg) = nil, want error")
	}
}
