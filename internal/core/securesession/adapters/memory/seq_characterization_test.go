package memory_test

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

func TestMemoryStore_NextSeq_tracksAppendedMaxima(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := memory.New(memory.Options{})
	create := func(id domain.SessionID, fingerprint byte, transcript bool) {
		t.Helper()
		if _, err := s.Create(ctx, domain.CreateRecord{
			SessionID: id, ResumeFingerprint: domain.TokenFingerprint{fingerprint},
			Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
			Policy:         domain.PolicyMetadata{PolicyVersion: "1", TranscriptEnabled: transcript, AuditMode: "optional"},
			ResumeEligible: true, CreatedAt: time.Unix(1, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkNext := func(id domain.SessionID, wantAudit, wantTranscript int64) {
		t.Helper()
		if got, err := s.NextAuditSeq(ctx, id); err != nil || got != wantAudit {
			t.Fatalf("%s: next audit seq = (%d, %v), want (%d, nil)", id, got, err, wantAudit)
		}
		if got, err := s.NextTranscriptSeq(ctx, id); err != nil || got != wantTranscript {
			t.Fatalf("%s: next transcript seq = (%d, %v), want (%d, nil)", id, got, err, wantTranscript)
		}
	}

	const sid, other domain.SessionID = "seq-sess", "seq-other"
	create(sid, 1, true)
	create(other, 2, false)
	checkNext(sid, 1, 1)
	var transcriptNext int64 = 1
	for _, step := range []struct{ seq, next int64 }{
		{-3, 1}, {0, 1}, {3, 4}, {1, 4}, {7, 8}, {7, 8}, {2, 8}, {9, 10},
	} {
		if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: sid, TurnID: "t1", Seq: step.seq}); err != nil {
			t.Fatalf("append audit seq=%d: %v", step.seq, err)
		}
		checkNext(sid, step.next, transcriptNext)
		if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: sid, TurnID: "t1", Seq: step.seq}); err != nil {
			t.Fatalf("append transcript seq=%d: %v", step.seq, err)
		}
		transcriptNext = step.next
		checkNext(sid, step.next, transcriptNext)
	}
	checkNext(other, 1, 1)
	if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: other, Seq: 100}); !errors.Is(err, domain.ErrTranscriptDisabled) {
		t.Fatalf("append to disabled transcript = %v, want ErrTranscriptDisabled", err)
	}
	checkNext(other, 1, 1)

	in := domain.QuarantineInput{
		SessionID: sid, TurnID: "t1", ReasonCode: "secret_guard_block", EventID: "evt", At: time.Unix(2, 0).UTC(),
	}
	for range 2 {
		if err := s.Quarantine(ctx, in); err != nil {
			t.Fatal(err)
		}
		checkNext(sid, 11, 10)
	}
	if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: sid, Seq: math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	checkNext(sid, 11, math.MinInt64)
	if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: sid, Seq: math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	checkNext(sid, math.MinInt64, math.MinInt64)
}
