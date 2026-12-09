package proxymemorystore_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// Transaction-boundary evidence (crash safety CS10, review rework).
//
// The store owns the connection that carries a transaction, so a recovered panic
// at ANY boundary — the BEGIN statement, the body, COMMIT, or the cleanup
// itself — must leave the single-connection pool usable and must not leave a
// half-open transaction behind. These cases drive the real publication
// transaction on real SQLite, because only the real engine can prove that the
// locks are released.

const txPanicSecret = "proxy-memory-tx-panic-secret-NEVER-IN-LOGS"

// txBoundaryHook panics on the first statement that matches one class. It fires
// once, so the write that proves the pool still works afterwards reaches the store
// instead of meeting the same fault again.
type txBoundaryHook struct {
	match  func(string) bool
	before bool

	mu    sync.Mutex
	fires int
	armed bool
}

func (h *txBoundaryHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.before && h.match(event.Query) {
		h.fire()
	}
	return ctx
}

func (h *txBoundaryHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !h.before && h.match(event.Query) {
		h.fire()
	}
}

func (h *txBoundaryHook) fire() {
	h.mu.Lock()
	if h.fires > 0 {
		h.mu.Unlock()
		return
	}
	h.fires++
	h.armed = true
	h.mu.Unlock()
	panic(txPanicSecret)
}

func (h *txBoundaryHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fires
}

// txStatement matches one exact statement (BEGIN, COMMIT, ROLLBACK).
func txStatement(name string) func(string) bool {
	return func(query string) bool { return strings.TrimSpace(query) == name }
}

// txContains matches a statement fragment.
func txContains(fragment string) func(string) bool {
	return func(query string) bool { return strings.Contains(query, fragment) }
}

// requireTxPanic asserts one bounded transaction-boundary classification: a typed
// worker-boundary panic error naming the static operation, with no payload.
func requireTxPanic(t *testing.T, err error, wantOperation string) {
	t.Helper()
	require.Error(t, err, "the panicking transaction must be reported")
	panicErr, ok := errorsAsPanic(err)
	require.True(t, ok, "the transaction panic must be a typed classification, got %T: %v", err, err)
	assert.Equal(t, safety.BoundaryWorker, panicErr.Boundary())
	assert.Equal(t, wantOperation, panicErr.Operation())
	assert.NotContains(t, err.Error(), txPanicSecret, "the panic payload must never surface")
}

// errorsAsPanic unwraps one safety.PanicError.
func errorsAsPanic(err error) (*safety.PanicError, bool) {
	return asPanicError(err)
}

// requirePoolServes proves the store still serves a write on its pool: with a
// single-connection pool this can only pass when no connection is stranded.
func requirePoolServes(t *testing.T, f *claimPanicFixture, owner proxymemory.Owner, noteID string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.st.AddNote(ctx, owner, proxymemory.Note{NoteID: noteID, Text: "after the panic", CreatedAtMS: f.band(100)}),
		"the pool must serve the next write after a panicking transaction")
	assert.Contains(t, noteIDs(t, f.db, owner), noteID, "the next write must be durable")
}

// TestTransactionBeginPanicLeavesThePoolUsable covers the boundary that had no
// cleanup at all: the BEGIN statement panics after the connection was acquired.
// The owned connection is rolled back (or discarded), and the single-connection
// pool still serves the next write.
func TestTransactionBeginPanicLeavesThePoolUsable(t *testing.T) {
	f := newClaimPanicFixture(t, "tx_begin")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)
	noteID := "note_" + f.runID
	seedNote(t, f.db, owner, noteID, "pending note", f.band(0))

	hook := &txBoundaryHook{match: txStatement("BEGIN"), before: true}
	f.db.AddQueryHook(hook)

	err := f.st.AddNote(ctx, owner, proxymemory.Note{NoteID: "note2_" + f.runID, Text: "x", CreatedAtMS: f.band(1)})
	requireTxPanic(t, err, "proxy_memory_add_note_begin")
	require.Equal(t, 1, hook.count(), "the BEGIN boundary must have panicked once")

	// The pool has one connection: this can only pass when BEGIN's panic released
	// the connection it had already acquired.
	requirePoolServes(t, f, owner, "note3_"+f.runID)
}

// TestTransactionBodyPanicRollsBackAndKeepsTheConnection proves a panicking body
// statement rolls the transaction back on the same owned connection: the bank's
// version, lease and consumed note are unchanged, and the pool serves the next
// write without a reconnect.
func TestTransactionBodyPanicRollsBackAndKeepsTheConnection(t *testing.T) {
	f := newClaimPanicFixture(t, "tx_body")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)
	noteID := "note_" + f.runID
	seedNote(t, f.db, owner, noteID, "pending note", f.band(0))

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(1))
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	hook := &txBoundaryHook{match: txContains("UPDATE proxy_memory_banks"), before: true}
	f.db.AddQueryHook(hook)
	err = f.st.PublishBank(ctx, claimed[0], proxymemory.Publication{
		MemorySummary:   "attempt",
		ConsumedNoteIDs: []string{noteID},
		PublishedAtMS:   f.band(4_100),
	})
	requireTxPanic(t, err, "proxy_memory_publish_bank_body")

	row := mustBank(t, f.db, owner)
	assert.Equal(t, int64(1), row.Version, "a panicked body must not publish")
	assert.Equal(t, "claimer-a", row.LeaseOwner, "the claim's lease must survive the rollback")
	assert.Contains(t, noteIDs(t, f.db, owner), noteID, "the consumed note must survive the rollback")

	requirePoolServes(t, f, owner, "note3_"+f.runID)
}

// TestTransactionRollbackPanicDiscardsTheConnectionButKeepsServing proves the
// cleanup boundary: when the ROLLBACK statement itself panics, the connection can
// no longer be classified, so it is discarded — and the pool still serves the
// next write. The original body panic stays the reported outcome: a panicking
// cleanup never replaces it.
func TestTransactionRollbackPanicDiscardsTheConnectionButKeepsServing(t *testing.T) {
	f := newClaimPanicFixture(t, "tx_rollback")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(1))
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	// The hooks are armed after the claim, so the claim's own lease UPDATE and any
	// cleanup it performs are untouched; only the publication is faulted. The body
	// matcher names the publication's statement, never the claim's lease UPDATE.
	bodyHook := &txBoundaryHook{match: txContains("SET version = version + 1"), before: true}
	f.db.AddQueryHook(bodyHook)
	rollbackHook := &txBoundaryHook{match: txStatement("ROLLBACK"), before: true}
	f.db.AddQueryHook(rollbackHook)

	err = f.st.PublishBank(ctx, claimed[0], proxymemory.Publication{
		MemorySummary: "attempt",
		PublishedAtMS: f.band(4_100),
	})
	requireTxPanic(t, err, "proxy_memory_publish_bank_body")
	require.Equal(t, 1, bodyHook.count())
	require.Equal(t, 1, rollbackHook.count(), "the cleanup must have attempted the rollback")

	assert.Equal(t, int64(1), mustBank(t, f.db, owner).Version, "the publication must not have landed")
	requirePoolServes(t, f, owner, "note-after-discard_"+f.runID)
}

// TestTransactionStalledWriteCannotOutliveItsBudget proves the shutdown-shaped
// bound of a transaction: a store write waiting on a foreground context whose
// cancellation arrives mid-statement ends as a cancelled statement, the
// transaction is rolled back on the owned connection, and the pool serves the
// next write.
func TestTransactionStalledWriteCannotOutliveItsBudget(t *testing.T) {
	f := newClaimPanicFixture(t, "tx_budget")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)
	noteID := "note_" + f.runID
	seedNote(t, f.db, owner, noteID, "pending note", f.band(0))

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(1))
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	deadlineCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	hook := &txBoundaryHook{
		before: true,
		match: func(query string) bool {
			if !strings.Contains(query, "UPDATE proxy_memory_banks") {
				return false
			}
			// Let the deadline pass while the statement is in flight; the driver
			// then refuses it and the transaction rolls back.
			<-deadlineCtx.Done()
			return false
		},
	}
	f.db.AddQueryHook(hook)

	err = f.st.PublishBank(deadlineCtx, claimed[0], proxymemory.Publication{
		MemorySummary:   "attempt",
		ConsumedNoteIDs: []string{noteID},
		PublishedAtMS:   f.band(4_100),
	})
	require.Error(t, err, "a statement past its deadline must fail")
	assert.Equal(t, int64(1), mustBank(t, f.db, owner).Version, "an expired write must not publish")

	requirePoolServes(t, f, owner, "note3_"+f.runID)
}
