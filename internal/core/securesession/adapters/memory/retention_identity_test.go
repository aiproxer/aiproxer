package memory_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// TestAppendReportsRetentionByIdentity pins that the retention observer is
// driven by errors.Is, matching every other consumer of
// ErrEvidenceRetentionLimit.
//
// ErrEvidenceRetentionLimit wraps ErrStorageUnavailable, so it is a sentinel
// whose identity survives wrapping. Callers and the app recorder already match
// it with errors.Is (internal/core/securesession/app/recorder.go); the append
// path compared values instead, so any future wrapping or joining on the way out
// would silently stop the rejected-evidence telemetry the operator is meant to
// observe.
func TestAppendReportsRetentionByIdentity(t *testing.T) {
	t.Parallel()

	var rejected atomic.Int32
	store := memory.New(memory.Options{
		MaxItemsPerSession: 2,
		OnRetentionEvent: func(kind string) {
			if kind == memory.RetentionItemRejected {
				rejected.Add(1)
			}
		},
	})
	ctx := context.Background()
	rec := domain.CreateRecord{
		SessionID:      domain.SessionID("s-identity"),
		Owner:          domain.PrincipalRef{ID: "owner"},
		Workspace:      domain.WorkspaceRef{ID: "workspace"},
		Policy:         domain.PolicyMetadata{TranscriptEnabled: true},
		ALegID:         "a-identity",
		ResumeEligible: true,
		CreatedAt:      time.Unix(1, 0),
	}
	if _, err := store.Create(ctx, rec); err != nil {
		t.Fatalf("create: %v", err)
	}
	for seq := int64(1); seq <= 2; seq++ {
		if err := store.AppendTranscript(ctx, domain.TranscriptItem{
			SessionID: rec.SessionID, TurnID: "t", Seq: seq, EventKind: "client.input",
		}); err != nil {
			t.Fatalf("seed transcript %d: %v", seq, err)
		}
	}

	err := store.AppendAudit(ctx, domain.AuditItem{
		SessionID: rec.SessionID, TurnID: "t", Seq: 3, Action: "stream_post_hook",
	})
	if err == nil {
		t.Fatal("append beyond the item cap reported success")
	}
	if !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("append beyond cap error = %v, want ErrEvidenceRetentionLimit reachable", err)
	}
	if got := rejected.Load(); got == 0 {
		t.Fatal("retention observer did not report the rejected evidence")
	}
}
