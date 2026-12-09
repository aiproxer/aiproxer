package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

func TestManager_MemoryRetentionEvictsIdleSessionAndPreservesLiveResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	key := testFingerprintKey(t)
	owner := domain.PrincipalRef{ID: "owner"}
	store := memory.New(memory.Options{MaxSessions: 2, MaxItemsPerSession: 2})
	manager := testManager(t, store, &countingLineage{}, app.ManagerConfig{FingerprintKey: key})
	input := func(now int64) app.BeginInput {
		return app.BeginInput{
			Now:                time.Unix(now, 0),
			Principal:          owner,
			Workspace:          domain.WorkspaceRef{ID: "workspace"},
			GlobalPolicy:       domain.PolicyMetadata{TranscriptEnabled: true},
			FirstMessageDigest: "first-message",
		}
	}

	first, err := manager.BeginTurn(ctx, input(100))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendTranscript(ctx, domain.TranscriptItem{
		SessionID: first.Record.SessionID, TurnID: first.TurnID, Seq: 1, EventKind: "client.input",
	}); err != nil {
		t.Fatal(err)
	}
	idle, err := manager.BeginTurn(ctx, input(200))
	if err != nil {
		t.Fatal(err)
	}
	resume := func(now int64, sessionID domain.SessionID, token domain.ResumeToken) {
		t.Helper()
		in := input(now)
		in.Session = app.SessionWire{SessionID: string(sessionID), ResumeToken: string(token)}
		if _, err := manager.BeginTurn(ctx, in); err != nil {
			t.Fatalf("resume live session: %v", err)
		}
	}
	resume(300, first.Record.SessionID, first.Response.ResumeToken)
	if _, err := manager.BeginTurn(ctx, input(400)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadByID(ctx, idle.Record.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("idle session: got %v want ErrSessionNotFound", err)
	}
	resume(500, first.Record.SessionID, first.Response.ResumeToken)

	if err := store.AppendAudit(ctx, domain.AuditItem{
		SessionID: first.Record.SessionID, TurnID: first.TurnID, Seq: 1, Action: "stream_post_hook",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendTranscript(ctx, domain.TranscriptItem{
		SessionID: first.Record.SessionID, TurnID: first.TurnID, Seq: 2, EventKind: "canonical.stream",
	}); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("append at item cap: got %v want ErrStorageUnavailable", err)
	}
	resume(600, first.Record.SessionID, first.Response.ResumeToken)
}
