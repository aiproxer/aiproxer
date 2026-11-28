package proxymemorystore_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// Deferral-fault evidence (crash safety CS10, review rework).
//
// The exclusion of an isolated candidate must never depend on its durable
// deferral write. A dependency that panics in BOTH the claim statement and the
// deferral statement must still leave the candidate excluded for the rest of the
// call, and the healthy candidates behind it must still be claimed. The repeat
// hook fires on every matching statement, so it models exactly that fault.

// deferralFaultHook panics on every deferral statement that carries the poisoned
// candidate's identity.
type deferralFaultHook struct {
	link repeatClaimFaultLink

	mu    sync.Mutex
	fires int
}

func (h *deferralFaultHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if !strings.Contains(event.Query, "next_attempt_ms = CASE WHEN next_attempt_ms <") {
		return ctx
	}
	carrier := &repeatClaimFaultHook{link: h.link}
	if !carrier.carries(event.Query) {
		return ctx
	}
	h.mu.Lock()
	h.fires++
	h.mu.Unlock()
	panic(claimPanicPayload)
}

func (h *deferralFaultHook) AfterQuery(context.Context, *bun.QueryEvent) {}

func (h *deferralFaultHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fires
}

// TestDeferralPanicNeverEndsTheClaimCall proves the exclusion is recorded before
// the deferral is attempted: with a session candidate whose claim AND deferral
// both panic, the same call still claims the healthy candidate behind it, and the
// isolation is reported without a failure of its own.
func TestDeferralPanicNeverEndsTheClaimCall(t *testing.T) {
	f := newClaimPanicFixture(t, "deferral_panic_session")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
	healthy := f.session("healthy", f.owner("bob", "q"), f.activity(5))

	claimFault := &repeatClaimFaultHook{
		statement: "attempts = attempts + 1\n\t\t\tWHERE a_leg_id",
		link:      repeatClaimFaultLink{aLegID: poisoned},
	}
	f.db.AddQueryHook(claimFault)
	deferralFault := &deferralFaultHook{link: repeatClaimFaultLink{aLegID: poisoned}}
	f.db.AddQueryHook(deferralFault)

	query := f.sessionQuery(2)
	query.DeferIsolatedUntilMS = f.band(50_000)
	claimed, err := f.st.ClaimSessions(ctx, query)
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "the poisoned candidate must be reported as an isolation: %v", err)
	assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs(),
		"the isolation must name the poisoned candidate even when its deferral panicked")
	require.NoError(t, isolation.Unwrap(),
		"a panicking deferral write is not a failure of the claim call")
	require.Equal(t, 1, deferralFault.count(), "the deferral statement must have panicked")
	assert.NotContains(t, isolation.Error(), claimPanicPayload)

	require.Len(t, claimed, 1,
		"the healthy candidate must still be claimed when the poisoned candidate's deferral panics")
	assert.Equal(t, healthy, claimed[0].ALegID)
	assert.Equal(t, f.band(0), readSession(t, f.db, poisoned).NextAttemptMS,
		"the failed deferral leaves the scheduling untouched; the exclusion alone must carry the call")
}

// TestDeferralPanicNeverEndsTheBankClaimCall is the bank half: a poisoned bank
// whose claim and deferral both panic is still excluded, and the healthy bank of
// another owner is still claimed by the same call.
func TestDeferralPanicNeverEndsTheBankClaimCall(t *testing.T) {
	f := newClaimPanicFixture(t, "deferral_panic_bank")
	ctx := context.Background()
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	f.bank(poisoned, bankDirty+1)
	f.bank(healthy, bankDirty)

	claimFault := &repeatClaimFaultHook{
		statement: "attempts = attempts + 1\n\t\t\tWHERE tenant_id",
		link:      repeatClaimFaultLink{projectKey: poisoned.ProjectKey},
	}
	f.db.AddQueryHook(claimFault)
	deferralFault := &deferralFaultHook{link: repeatClaimFaultLink{projectKey: poisoned.ProjectKey}}
	f.db.AddQueryHook(deferralFault)

	query := f.bankQuery(2)
	query.DeferIsolatedUntilMS = f.band(50_000)
	claimed, err := f.st.ClaimBanks(ctx, query)
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "the poisoned bank must be reported as an isolation: %v", err)
	assert.Equal(t, []proxymemory.Owner{poisoned}, isolation.IsolatedBankOwners())
	require.NoError(t, isolation.Unwrap(), "a panicking deferral write is not a failure of the claim call")
	require.Equal(t, 1, deferralFault.count())

	require.Len(t, claimed, 1, "the healthy bank must still be claimed")
	assert.Equal(t, healthy, claimed[0].Owner)
	assert.Equal(t, f.band(0), mustBank(t, f.db, poisoned).NextAttemptMS,
		"the failed deferral leaves the scheduling untouched")
}
