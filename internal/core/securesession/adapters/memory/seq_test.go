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
	// Append allocates the next seq in-lock when item.Seq is not above the current
	// maximum (zero, stale, duplicate, negative); a larger explicit seq is honored.
	// Stored seqs therefore stay strictly increasing, matching durable adapters.
	var transcriptNext int64 = 1
	for _, step := range []struct{ seq, next int64 }{
		{-3, 2}, {0, 3}, {3, 4}, {1, 5}, {7, 8}, {7, 9}, {2, 10}, {9, 11},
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
	wantStored := []int64{1, 2, 3, 4, 7, 8, 9, 10}
	if audits, err := s.Audit(ctx, sid, domain.ReadOptions{}); err != nil || len(audits) != len(wantStored) {
		t.Fatalf("audit readback = (%v, %v), want %d rows", audits, err, len(wantStored))
	} else {
		for i, row := range audits {
			if row.Seq != wantStored[i] {
				t.Fatalf("audit stored seq[%d] = %d, want %d", i, row.Seq, wantStored[i])
			}
		}
	}
	if txs, err := s.Transcript(ctx, sid, domain.ReadOptions{}); err != nil || len(txs) != len(wantStored) {
		t.Fatalf("transcript readback = (%v, %v), want %d rows", txs, err, len(wantStored))
	} else {
		for i, row := range txs {
			if row.Seq != wantStored[i] {
				t.Fatalf("transcript stored seq[%d] = %d, want %d", i, row.Seq, wantStored[i])
			}
		}
	}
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
		checkNext(sid, 12, 11)
	}
	if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: sid, Seq: math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextTranscriptSeq(ctx, sid); !errors.Is(err, domain.ErrSeqOverflow) {
		t.Fatalf("next transcript seq at MaxInt64 = %v, want ErrSeqOverflow", err)
	}
	if got, err := s.NextAuditSeq(ctx, sid); err != nil || got != 12 {
		t.Fatalf("next audit seq = (%d, %v), want (12, nil)", got, err)
	}
	if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: sid, Seq: math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NextAuditSeq(ctx, sid); !errors.Is(err, domain.ErrSeqOverflow) {
		t.Fatalf("next audit seq at MaxInt64 = %v, want ErrSeqOverflow", err)
	}
}

// Once the maximum reaches MaxInt64, allocating the next seq must fail
// (matching the durable adapters) instead of wrapping to MinInt64 and
// storing a row that Seq > AfterSeq reads can never see. The explicit
// MaxInt64 honor path itself is unchanged.
func TestMemoryStore_AppendAtMaxSeqErrorsWithoutWrapping(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// Tight evidence budget: if a rejected overflow append charged evidence
	// before failing, repeated rejections would exhaust it and the final
	// legitimate append to the other session would be retention-rejected.
	s := memory.New(memory.Options{MaxEvidenceBytes: 32 << 10})
	create := func(id domain.SessionID, fingerprint byte) {
		t.Helper()
		if _, err := s.Create(ctx, domain.CreateRecord{
			SessionID: id, ResumeFingerprint: domain.TokenFingerprint{fingerprint},
			Owner: domain.PrincipalRef{ID: "o"}, Workspace: domain.WorkspaceRef{ID: "w"},
			Policy:         domain.PolicyMetadata{PolicyVersion: "1", TranscriptEnabled: true, AuditMode: "optional"},
			ResumeEligible: true, CreatedAt: time.Unix(1, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}
	const sid, other domain.SessionID = "maxseq-sess", "maxseq-other"
	create(sid, 1)
	create(other, 2)
	if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: sid, TurnID: "t1", Seq: math.MaxInt64}); err != nil {
		t.Fatalf("explicit MaxInt64 audit must be honored: %v", err)
	}
	if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: sid, TurnID: "t1", Seq: math.MaxInt64}); err != nil {
		t.Fatalf("explicit MaxInt64 transcript must be honored: %v", err)
	}
	for range 200 {
		if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: sid, TurnID: "t1"}); !errors.Is(err, domain.ErrSeqOverflow) {
			t.Fatalf("audit allocation at MaxInt64 = %v, want ErrSeqOverflow", err)
		}
	}
	if err := s.AppendTranscript(ctx, domain.TranscriptItem{SessionID: sid, TurnID: "t1"}); !errors.Is(err, domain.ErrSeqOverflow) {
		t.Fatalf("transcript allocation at MaxInt64 = %v, want ErrSeqOverflow", err)
	}
	if _, err := s.NextAuditSeq(ctx, sid); !errors.Is(err, domain.ErrSeqOverflow) {
		t.Fatalf("NextAuditSeq at MaxInt64 = %v, want ErrSeqOverflow", err)
	}
	if _, err := s.NextTranscriptSeq(ctx, sid); !errors.Is(err, domain.ErrSeqOverflow) {
		t.Fatalf("NextTranscriptSeq at MaxInt64 = %v, want ErrSeqOverflow", err)
	}
	if audits, err := s.Audit(ctx, sid, domain.ReadOptions{}); err != nil || len(audits) != 1 || audits[0].Seq != math.MaxInt64 {
		t.Fatalf("audit readback = (%v, %v), want only the MaxInt64 row", audits, err)
	}
	if txs, err := s.Transcript(ctx, sid, domain.ReadOptions{}); err != nil || len(txs) != 1 || txs[0].Seq != math.MaxInt64 {
		t.Fatalf("transcript readback = (%v, %v), want only the MaxInt64 row", txs, err)
	}
	if err := s.AppendAudit(ctx, domain.AuditItem{SessionID: other, TurnID: "t1"}); err != nil {
		t.Fatalf("legitimate append after overflow rejections: %v", err)
	}
	if audits, err := s.Audit(ctx, other, domain.ReadOptions{}); err != nil || len(audits) != 1 || audits[0].Seq != 1 {
		t.Fatalf("other-session audit readback = (%v, %v), want one row seq 1", audits, err)
	}
}
