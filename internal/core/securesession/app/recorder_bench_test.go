package app_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// benchRetentionOptions lifts the memory store's production
// retention caps for benchmarks: every recorded event is retained
// for the whole bench run by design, so the default 10k-item /
// 64MiB limits fail the bench (storage unavailable) long before
// benchtime elapses instead of measuring the recording path.
var benchRetentionOptions = memory.Options{
	MaxItemsPerSession: 1_000_000_000,
	MaxEvidenceBytes:   1 << 60,
}

// BenchmarkRecorder_PostHookStream_fullPolicy exercises transcript, usage touch, and audit paths
// (operator audit row per event) in per-delta mode. Expect bounded allocations: one stream event does store I/O
// (touch, transcript append, audit append, optional usage); seqs allocate inside the appends.
func BenchmarkRecorder_PostHookStream_fullPolicy(b *testing.B) {
	ctx := context.Background()
	st := memory.New(benchRetentionOptions)
	sid := domain.SessionID("bench-sess-full")
	fp := domain.TokenFingerprint{}
	fp[5] = 0x11
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
		Policy: domain.PolicyMetadata{
			PolicyVersion: "1", TranscriptEnabled: true, AuditMode: "optional",
			RedactionProfile: "standard",
		},
		ALegID: "a-bench", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		b.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		b.Fatal(err)
	}
	pol := domain.PolicyMetadata{
		TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard",
	}
	base := time.Unix(10_000, 0)
	in := app.StreamEventRecordInput{
		SessionID: sid, TurnID: "t-bench", BLegID: "b1", BackendID: "bk",
		Policy: pol, EventKind: "text_delta", EventPayloadJSON: `{"k":"v","n":1}`,
	}
	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		in.Now = base.Add(time.Duration(i) * time.Millisecond)
		if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRecorder_PostHookStream_boundaryDeltas is the boundary-mode hot
// path: a coalesced content delta must create no store operations. The
// runtime pipeline normally skips the recorder call entirely; this pins the
// recorder-side guard used by direct callers.
func BenchmarkRecorder_PostHookStream_boundaryDeltas(b *testing.B) {
	ctx := context.Background()
	st := memory.New(memory.Options{})
	sid := domain.SessionID("bench-sess-boundary")
	fp := domain.TokenFingerprint{}
	fp[5] = 0x33
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
		Policy: domain.PolicyMetadata{
			PolicyVersion: "1", TranscriptEnabled: true, AuditMode: "optional",
			RedactionProfile: "standard",
		},
		ALegID: "a-bench-boundary", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		b.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		b.Fatal(err)
	}
	in := app.StreamEventRecordInput{
		SessionID: sid, TurnID: "t-bench", BLegID: "b1", BackendID: "bk",
		Policy: domain.PolicyMetadata{
			TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard",
		},
		EventKind: "text_delta", EventPayloadJSON: `{"k":"v","n":1}`,
	}
	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		in.Now = time.Unix(10_000+int64(i), 0)
		if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRecorder_PostHookStream_boundaryFinish measures one boundary-mode
// terminal row carrying a full accumulated snapshot (1500 x 40B deltas).
// Each iteration retains ~120KB of evidence, so compare revisions at an
// identical fixed count (e.g. -benchtime=100x).
func BenchmarkRecorder_PostHookStream_boundaryFinish(b *testing.B) {
	ctx := context.Background()
	st := memory.New(benchRetentionOptions)
	sid := domain.SessionID("bench-sess-finish")
	fp := domain.TokenFingerprint{}
	fp[5] = 0x44
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
		Policy: domain.PolicyMetadata{
			PolicyVersion: "1", TranscriptEnabled: true, AuditMode: "optional",
			RedactionProfile: "standard",
		},
		ALegID: "a-bench-finish", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		b.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		b.Fatal(err)
	}
	in := app.StreamEventRecordInput{
		SessionID: sid, TurnID: "t-bench", BLegID: "b1", BackendID: "bk",
		Policy: domain.PolicyMetadata{
			TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard",
		},
		EventKind: "response_finished", IsUsageEvent: true,
		EventPayloadJSON:     `{"finish_reason":"stop","kind":"response_finished","message_index":0}`,
		AccumulatedText:      accumulatedTextForBench(),
		AccumulatedToolArgs:  `{"q":"needle"}`,
		AccumulatedReasoning: "reasoning",
	}
	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		in.Now = time.Unix(20_000+int64(i), 0)
		if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func accumulatedTextForBench() string {
	var sb strings.Builder
	for i := 0; i < 1500; i++ {
		sb.WriteString(deltaText(i))
	}
	return sb.String()
}

// BenchmarkDigestJSONFields_typicalWire measures the audit digest for the
// steady-state text-delta wire payload shape recorded per stream event.
func BenchmarkDigestJSONFields_typicalWire(b *testing.B) {
	raw := `{"delta":"0123456789abcdefghijklmnopqrstuvwxyzABCD","kind":"text_delta","message_index":0}`
	pol := domain.PolicyMetadata{RedactionProfile: "standard"}
	b.ReportAllocs()
	for b.Loop() {
		if got := app.DigestJSONFields(raw, pol); got == "" {
			b.Fatal("empty digest")
		}
	}
}

// BenchmarkRecorder_PostHookStream_minimalPolicy is transcript-disabled, audit-optional light path:
// touch skipped for pure-usage events without EventKind; this variant uses only usage + audit meta.
func BenchmarkRecorder_PostHookStream_minimalPolicy(b *testing.B) {
	ctx := context.Background()
	st := memory.New(benchRetentionOptions)
	sid := domain.SessionID("bench-sess-min")
	fp := domain.TokenFingerprint{}
	fp[6] = 0x22
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
		Policy: domain.PolicyMetadata{PolicyVersion: "1", TranscriptEnabled: false, AuditMode: "optional"},
		ALegID: "a-min", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		b.Fatal(err)
	}
	rec, err := app.NewRecorder(st)
	if err != nil {
		b.Fatal(err)
	}
	pol := domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "optional"}
	base := time.Unix(20_000, 0)
	in := app.StreamEventRecordInput{
		SessionID: sid, TurnID: "t-min", BLegID: "b1", BackendID: "bk",
		Policy: pol, EventKind: "usage_delta", IsUsageEvent: true,
		InputTokens: 2, OutputTokens: 3,
	}
	b.ReportAllocs()

	for i := 0; b.Loop(); i++ {
		in.Now = base.Add(time.Duration(i) * time.Millisecond)
		if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}
