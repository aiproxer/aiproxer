package memory_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

func retentionRecord(label string) domain.CreateRecord {
	var fp domain.TokenFingerprint
	copy(fp[:], label)
	return domain.CreateRecord{
		SessionID:         domain.SessionID("s-" + label),
		ResumeFingerprint: fp,
		Owner:             domain.PrincipalRef{ID: "owner"},
		Workspace:         domain.WorkspaceRef{ID: "workspace"},
		Policy:            domain.PolicyMetadata{TranscriptEnabled: true},
		ALegID:            "a-" + label,
		ResumeEligible:    true,
		CreatedAt:         time.Unix(1, 0),
	}
}

func TestMemoryStore_RetentionCapEvictsLeastRecentlyUsedSessionAndIndexes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var evicted atomic.Int32
	store := memory.New(memory.Options{
		MaxSessions: 2,
		OnRetentionEvent: func(kind string) {
			if kind == memory.RetentionSessionEvicted {
				evicted.Add(1)
			}
		},
	})
	first := retentionRecord("first")
	second := retentionRecord("second")
	third := retentionRecord("third")
	for _, rec := range []domain.CreateRecord{first, second} {
		if _, err := store.Create(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.TouchActivity(ctx, first.SessionID, time.Unix(3, 0), domain.ActivityClientRequest); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(ctx, third); err != nil {
		t.Fatal(err)
	}

	if got := evicted.Load(); got != 1 {
		t.Fatalf("evictions: got %d want 1", got)
	}
	if _, err := store.LoadByID(ctx, second.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("evicted session by id: got %v want ErrSessionNotFound", err)
	}
	if _, err := store.LoadByResumeFingerprint(ctx, second.ResumeFingerprint); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("evicted session by fingerprint: got %v want ErrSessionNotFound", err)
	}
	if _, err := store.LoadByALegID(ctx, second.ALegID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("evicted session by A-leg: got %v want ErrSessionNotFound", err)
	}
	for _, id := range []domain.SessionID{first.SessionID, third.SessionID} {
		if _, err := store.LoadByID(ctx, id); err != nil {
			t.Fatalf("retained session %q: %v", id, err)
		}
	}
	summaries, err := store.Summary(ctx, domain.SummaryQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 {
		t.Fatalf("retained sessions: got %d want 2", len(summaries))
	}
}

func TestMemoryStore_ReleasedSessionUsesLatestActivityForEviction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxSessions: 3})
	resumed := retentionRecord("z-resumed")
	olderIdle := retentionRecord("b-older")
	newerIdle := retentionRecord("c-newer")
	tied := retentionRecord("d-tied")
	olderIdle.CreatedAt = resumed.CreatedAt.Add(time.Second)
	newerIdle.CreatedAt = resumed.CreatedAt.Add(2 * time.Second)
	tied.CreatedAt = resumed.CreatedAt.Add(3 * time.Second)
	for _, rec := range []domain.CreateRecord{resumed, olderIdle, newerIdle} {
		if _, err := store.Create(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	release, err := store.RetainTurn(ctx, resumed.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := store.Create(ctx, tied); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByID(ctx, olderIdle.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("eviction while oldest session is retained: %v", err)
	}
	if err := store.TouchActivity(ctx, resumed.SessionID, tied.CreatedAt, domain.ActivityRemoteEvent); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchActivity(ctx, resumed.SessionID, olderIdle.CreatedAt, domain.ActivityClientRequest); err != nil {
		t.Fatal(err)
	}
	release()

	for i, evicted := range []domain.CreateRecord{newerIdle, tied} {
		next := retentionRecord(fmt.Sprintf("next-%d", i))
		next.CreatedAt = tied.CreatedAt.Add(time.Second)
		if _, err := store.Create(ctx, next); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LoadByID(ctx, evicted.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
			t.Fatalf("eviction after release, step %d, session %q: %v", i, evicted.SessionID, err)
		}
	}
	if _, err := store.LoadByID(ctx, resumed.SessionID); err != nil {
		t.Fatalf("session with the higher ID and equal activity should survive: %v", err)
	}
}

func TestMemoryStore_EvictionAfterActivitySwitchesClockDomain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxSessions: 1})
	now := time.Now()
	touched := retentionRecord("touched")
	touched.CreatedAt = now.Add(-time.Second).Round(0)
	if _, err := store.Create(ctx, touched); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchActivity(ctx, touched.SessionID, now, domain.ActivityClientRequest); err != nil {
		t.Fatal(err)
	}
	next := retentionRecord("next")
	next.CreatedAt = now.Add(time.Second)
	if _, err := store.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByID(ctx, touched.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("eviction after clock domain change: %v", err)
	}
}

func TestMemoryStore_ItemCapRejectsTranscriptAuditAndAttemptGrowthWithoutMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name   string
		append func(*memory.Store, domain.SessionID) error
	}{
		{
			name: "transcript",
			append: func(store *memory.Store, id domain.SessionID) error {
				return store.AppendTranscript(ctx, domain.TranscriptItem{
					SessionID: id, TurnID: "turn", Seq: 2, EventKind: "canonical.stream",
				})
			},
		},
		{
			name: "audit",
			append: func(store *memory.Store, id domain.SessionID) error {
				return store.AppendAudit(ctx, domain.AuditItem{
					SessionID: id, TurnID: "turn", Seq: 2, Action: "stream_post_hook",
				})
			},
		},
		{
			name: "attempt",
			append: func(store *memory.Store, id domain.SessionID) error {
				return store.AppendAttemptTrace(ctx, domain.AttemptTrace{
					SessionID: id, TurnID: "turn", BLegID: "b-leg", AttemptSeq: 2,
				})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			rec := retentionRecord(tc.name)
			if _, err := store.Create(ctx, rec); err != nil {
				t.Fatal(err)
			}
			if err := store.AppendTranscript(ctx, domain.TranscriptItem{
				SessionID: rec.SessionID, TurnID: "turn", Seq: 1, EventKind: "client.input",
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.AppendAudit(ctx, domain.AuditItem{
				SessionID: rec.SessionID, TurnID: "turn", Seq: 1, Action: "stream_post_hook",
			}); err != nil {
				t.Fatal(err)
			}
			if err := tc.append(store, rec.SessionID); !errors.Is(err, domain.ErrStorageUnavailable) {
				t.Fatalf("append at cap: got %v want ErrStorageUnavailable", err)
			}
			if got := rejected.Load(); got != 1 {
				t.Fatalf("item rejections: got %d want 1", got)
			}
			transcript, err := store.Transcript(ctx, rec.SessionID, domain.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			audit, err := store.Audit(ctx, rec.SessionID, domain.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			attempts, err := store.ListAttemptEvidence(ctx, rec.SessionID, domain.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(transcript) != 1 || len(audit) != 1 || len(attempts) != 0 {
				t.Fatalf("retained rows after rejection: transcript=%d audit=%d attempts=%d", len(transcript), len(audit), len(attempts))
			}
			nextTranscript, err := store.NextTranscriptSeq(ctx, rec.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			nextAudit, err := store.NextAuditSeq(ctx, rec.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if nextTranscript != 2 || nextAudit != 2 {
				t.Fatalf("sequence advanced after rejection: transcript=%d audit=%d", nextTranscript, nextAudit)
			}
		})
	}
}

func TestMemoryStore_DefaultRetentionBoundsAreEnforced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := memory.New(memory.Options{})
	for i := range memory.DefaultMaxSessions + 1 {
		label := fmt.Sprintf("%05d", i)
		if _, err := store.Create(ctx, retentionRecord(label)); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, err := store.LoadByID(ctx, domain.SessionID("s-00000")); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("default session cap: got %v want oldest session evicted", err)
	}

	id := domain.SessionID(fmt.Sprintf("s-%05d", memory.DefaultMaxSessions))
	for seq := int64(1); seq <= memory.DefaultMaxItemsPerSession; seq++ {
		if err := store.AppendTranscript(ctx, domain.TranscriptItem{
			SessionID: id, TurnID: "turn", Seq: seq, EventKind: "canonical.stream",
		}); err != nil {
			t.Fatalf("append %d: %v", seq, err)
		}
	}
	if err := store.AppendAudit(ctx, domain.AuditItem{
		SessionID: id, TurnID: "turn", Seq: 1, Action: "turn_outcome",
	}); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("default item cap: got %v want ErrStorageUnavailable", err)
	}
}

func TestMemoryStore_RetainedSessionNeedsEveryTurnRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxSessions: 2})
	active, idle, next := retentionRecord("active"), retentionRecord("idle"), retentionRecord("next")
	idle.CreatedAt = active.CreatedAt.Add(time.Second)
	_, finishFirst, err := store.CreateForTurn(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	defer finishFirst()
	finishSecond, err := store.RetainTurn(ctx, active.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer finishSecond()
	if _, err := store.Create(ctx, idle); err != nil {
		t.Fatal(err)
	}
	finishFirst()
	finishFirst()
	if _, err := store.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByALegID(ctx, active.ALegID); err != nil {
		t.Fatalf("active session after first turn ended: %v", err)
	}
	if _, err := store.LoadByID(ctx, idle.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("idle session after eviction: %v", err)
	}
	finishSecond()
	if _, err := store.Create(ctx, idle); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByID(ctx, active.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("released session after eviction: %v", err)
	}
}

func TestMemoryStore_QuarantineRetainsOneDedicatedAuditRowAtCapacity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxItemsPerSession: 1, MaxEvidenceBytes: 400})
	rec, err := store.Create(ctx, retentionRecord("blocked"))
	if err != nil {
		t.Fatal(err)
	}
	item := domain.AuditItem{SessionID: rec.SessionID, TurnID: "turn", Seq: 1, Action: "first"}
	if err := store.AppendAudit(ctx, item); err != nil {
		t.Fatal(err)
	}
	q := domain.QuarantineInput{
		SessionID: rec.SessionID, TurnID: item.TurnID,
		ReasonCode: "secret_guard_block", EventID: strings.Repeat("e", 1024), At: rec.CreatedAt,
	}
	for range 2 {
		if err := store.Quarantine(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	item.Seq++
	if err := store.AppendAudit(ctx, item); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("regular append at cap: %v", err)
	}
	rows, err := store.Audit(ctx, rec.SessionID, domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Action != "first" || rows[1].Action != domain.QuarantineAuditActionSecretGuard {
		t.Fatalf("audit rows = %+v", rows)
	}
	retained, err := store.LoadByID(ctx, rec.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !retained.Status.IsQuarantined() || retained.ResumeEligible ||
		!strings.HasPrefix(retained.QuarantineEventID, "sha256:") || len(retained.QuarantineEventID) != len("sha256:")+64 {
		t.Fatal("quarantine state or bounded event correlation was lost")
	}
}

func TestMemoryStore_RetainDoesNotWaitForUnrelatedApproval(t *testing.T) {
	t.Parallel()
	for _, cap := range []int{2, 3} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			store := memory.New(memory.Options{MaxSessions: cap})
			first, live, next := retentionRecord("first"), retentionRecord("live"), retentionRecord("next")
			live.CreatedAt = first.CreatedAt.Add(time.Second)
			if _, err := store.Create(ctx, first); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Create(ctx, live); err != nil {
				t.Fatal(err)
			}

			entered, unblock := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			unblockApproval := sync.OnceFunc(func() { close(unblock) })
			t.Cleanup(unblockApproval)
			go func() {
				_, _, err := store.CreateWithApproval(ctx, next, false, func(domain.Record) error {
					close(entered)
					<-unblock
					return nil
				})
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("create did not enter approval: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("create did not enter approval")
			}
			if _, err := store.LoadByID(ctx, next.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
				t.Fatalf("new session visible before approval: %v", err)
			}
			// A distinct create can also reach approval while recording is blocked.
			rejected := errors.New("independent approval rejected")
			createCtx, cancelCreate := context.WithTimeout(ctx, time.Second)
			defer cancelCreate()
			_, _, err := store.CreateWithApproval(createCtx, retentionRecord("independent"), false, func(domain.Record) error {
				return rejected
			})
			if !errors.Is(err, rejected) {
				t.Fatalf("independent create while approval is blocked: %v", err)
			}
			retainCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			release, err := store.RetainTurn(retainCtx, live.SessionID)
			if err != nil {
				t.Fatalf("resume while approval is blocked: %v", err)
			}
			defer release()
			unblockApproval()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if _, err := store.LoadByID(ctx, live.SessionID); err != nil {
				t.Fatalf("retained session was evicted: %v", err)
			}
		})
	}
}

func TestMemoryStore_PanickingEvictionObserverDoesNotInterruptPinHandoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var evictions int
	store := memory.New(memory.Options{
		MaxSessions: 1,
		OnRetentionEvent: func(kind string) {
			if kind == memory.RetentionSessionEvicted {
				evictions++
				panic("observer")
			}
		},
	})
	if _, err := store.Create(ctx, retentionRecord("first")); err != nil {
		t.Fatal(err)
	}
	second := retentionRecord("second")
	_, release, err := store.CreateForTurn(ctx, second)
	if err != nil || release == nil {
		t.Fatalf("create for turn: release present=%t, err=%v", release != nil, err)
	}
	if _, err := store.Create(ctx, retentionRecord("third")); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("create while pinned: %v", err)
	}
	release()
	if _, err := store.Create(ctx, retentionRecord("third")); err != nil {
		t.Fatalf("create after release: %v", err)
	}
	if evictions != 2 {
		t.Fatalf("evictions observed = %d, want 2", evictions)
	}
}

func TestMemoryStore_AggregateEvidenceLimitAccountsForPayloadAndReclaimsOnEviction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxSessions: 2, MaxEvidenceBytes: 4 << 10})
	first, second, third := retentionRecord("first"), retentionRecord("second"), retentionRecord("third")
	second.CreatedAt = first.CreatedAt.Add(time.Second)
	for _, rec := range []domain.CreateRecord{first, second} {
		if _, err := store.Create(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	payload := strings.Repeat("x", 3<<10)
	if err := store.AppendTranscript(ctx, domain.TranscriptItem{
		SessionID: first.SessionID, TurnID: "turn", Seq: 1, PayloadRef: payload,
	}); err != nil {
		t.Fatal(err)
	}
	item := domain.AuditItem{SessionID: second.SessionID, TurnID: "turn", Seq: 1, Result: payload}
	if err := store.AppendAudit(ctx, item); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("aggregate bytes across sessions: %v", err)
	}
	if _, err := store.Create(ctx, third); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAudit(ctx, item); err != nil {
		t.Fatalf("append after eviction reclaims evidence budget: %v", err)
	}
}

func TestMemoryStore_ApprovalPanicReleasesReservedKeysAndCapacity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxSessions: 1})
	existing, next := retentionRecord("existing"), retentionRecord("next")
	if _, err := store.Create(ctx, existing); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if got := recover(); got != "approval" {
				t.Fatalf("approval panic = %v", got)
			}
		}()
		_, _, _ = store.CreateWithApproval(ctx, next, false, func(domain.Record) error {
			waitCtx, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := store.RetainTurn(waitCtx, existing.SessionID); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled retain during approval: %v", err)
			}
			panic("approval")
		})
	}()

	resumeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	release, err := store.RetainTurn(resumeCtx, existing.SessionID)
	if err != nil {
		t.Fatalf("retain after approval panic: %v", err)
	}
	release()
	if _, err := store.Create(resumeCtx, next); err != nil {
		t.Fatalf("create after approval panic: %v", err)
	}
}

func TestMemoryStore_EvidenceBytesBoundAttemptUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := memory.New(memory.Options{MaxEvidenceBytes: 8 << 10})
	rec, err := store.Create(ctx, retentionRecord("attempt"))
	if err != nil {
		t.Fatal(err)
	}
	trace := domain.AttemptTrace{SessionID: rec.SessionID, TurnID: "turn", BLegID: "leg"}
	trace.Settings.ToolSummary = []string{strings.Repeat("x", 8<<10)}
	if err := store.AppendAttemptTrace(ctx, trace); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("trace tool metadata at byte cap: %v", err)
	}
	trace.Settings.ToolSummary = []string{"tool"}
	if err := store.AppendAttemptTrace(ctx, trace); err != nil {
		t.Fatal(err)
	}

	outcome := domain.AttemptOutcome{SessionID: rec.SessionID, TurnID: trace.TurnID, BLegID: trace.BLegID}
	outcome.DebugReason = strings.Repeat("x", 8<<10)
	if err := store.UpdateAttemptOutcome(ctx, outcome); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("outcome at byte cap: %v", err)
	}
	outcome.DebugReason = "completed"
	if err := store.UpdateAttemptOutcome(ctx, outcome); err != nil {
		t.Fatal(err)
	}

	delta := domain.UsageDelta{SessionID: rec.SessionID, TurnID: trace.TurnID, BLegID: trace.BLegID, InputTokens: 7}
	delta.RawUsageJSON = strings.Repeat("x", 4<<10)
	if err := store.AddUsage(ctx, delta); !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("accounting at byte cap: %v", err)
	}
	delta.RawUsageJSON = strings.Repeat("x", 2<<10)
	for i := range 2 {
		if err := store.AddUsage(ctx, delta); err != nil {
			t.Fatalf("accounting update %d: %v", i, err)
		}
	}
	in, _, err := store.UsageTokenTotals(ctx, rec.SessionID)
	if err != nil || in != 14 {
		t.Fatalf("usage after accepted and rejected updates = %d, %v", in, err)
	}
}
