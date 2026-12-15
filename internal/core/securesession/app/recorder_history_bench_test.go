package app_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// seededSessionStore builds an in-memory secure-session store whose single
// session already carries rows of audit and, optionally, transcript history. A
// long-lived agent session accumulates one audit row per client-facing stream
// event, so this is the steady-state shape a recorder sees late in a session
// rather than the empty-session first turn.
func seededSessionStore(b *testing.B, rows int, transcript bool) (app.Store, domain.SessionID) {
	b.Helper()
	st := memory.New(benchRetentionOptions)
	sid := domain.SessionID("bench-seeded")
	fp := domain.TokenFingerprint{}
	fp[7] = 0x33
	pol := domain.PolicyMetadata{PolicyVersion: "1", TranscriptEnabled: transcript, AuditMode: "optional", RedactionProfile: "standard"}
	if _, err := st.Create(context.Background(), domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
		Policy: pol, ALegID: "a-bench", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	}); err != nil {
		b.Fatal(err)
	}
	base := time.Unix(1000, 0)
	ctx := context.Background()
	for i := range rows {
		if err := st.AppendAudit(ctx, domain.AuditItem{
			SessionID: sid, TurnID: "t-prior", Seq: int64(i + 1),
			Action: "stream_post_hook", Result: "ok", CreatedAt: base.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			b.Fatal(err)
		}
		if !transcript {
			continue
		}
		if err := st.AppendTranscript(ctx, domain.TranscriptItem{
			SessionID: sid, TurnID: "t-prior", Seq: int64(i + 1),
			EventKind: "canonical.stream", PayloadRef: "{", CreatedAt: base.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			b.Fatal(err)
		}
	}
	return st, sid
}

// BenchmarkRecorder_PostHookStream_sessionHistory measures the per-event
// recorder cost late in a session: one canonical stream slice recorded against
// a session that already holds a realistic amount of audit and transcript
// history. The rows label is the initial history size. Each iteration grows the
// history, so compare revisions at identical fixed counts (e.g. -benchtime=1000x).
func BenchmarkRecorder_PostHookStream_sessionHistory(b *testing.B) {
	for _, rows := range []int{1024, 4096} {
		b.Run(fmt.Sprintf("auditOnly/rows=%d", rows), func(b *testing.B) {
			st, sid := seededSessionStore(b, rows, false)
			rec, err := app.NewRecorder(st)
			if err != nil {
				b.Fatal(err)
			}
			pol := domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "optional", RedactionProfile: "standard"}
			in := app.StreamEventRecordInput{
				SessionID: sid, TurnID: "t-bench", BLegID: "b1", BackendID: "bk",
				Policy: pol, EventKind: "text_delta", EventPayloadJSON: `{"k":"v","n":1}`,
			}
			ctx := context.Background()
			base := time.Unix(10_000, 0)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				in.Now = base.Add(time.Duration(i) * time.Millisecond)
				if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("transcriptAndAudit/rows=%d", rows), func(b *testing.B) {
			st, sid := seededSessionStore(b, rows, true)
			rec, err := app.NewRecorder(st)
			if err != nil {
				b.Fatal(err)
			}
			pol := domain.PolicyMetadata{TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard"}
			in := app.StreamEventRecordInput{
				SessionID: sid, TurnID: "t-bench", BLegID: "b1", BackendID: "bk",
				Policy: pol, EventKind: "text_delta", EventPayloadJSON: `{"k":"v","n":1}`,
			}
			ctx := context.Background()
			base := time.Unix(10_000, 0)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				in.Now = base.Add(time.Duration(i) * time.Millisecond)
				if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
