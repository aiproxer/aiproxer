package backendoverrides_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	b "github.com/aiproxer/aiproxer/internal/infra/backendoverrides"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func sqliteDB(t *testing.T, path string) *bun.DB {
	t.Helper()
	d, err := db.OpenSQLiteBun(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return d
}

func TestDBParity_SQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overrides.db")
	d := sqliteDB(t, path)
	require.NoError(t, b.Migrate(t.Context(), d))
	runContract(t, d, func(t *testing.T) *bun.DB { return sqliteDB(t, path) })
	t.Run("reopen retains inventory and receipt", runSQLiteReopen)
}

func claim(t *testing.T, s *b.Store, scope, instance string) b.Snapshot {
	t.Helper()
	v, err := s.Claim(t.Context(), scope, instance)
	require.NoError(t, err)
	require.Positive(t, v.Fence.WriterEpoch)
	return v
}

func accept(t *testing.T, s *b.Store, v b.Snapshot, op string, ids ...string) b.Snapshot {
	t.Helper()
	r, err := s.AcceptInventory(t.Context(), b.InventoryChange{Fence: v.Fence, OperationID: op, IDs: ids})
	require.NoError(t, err)
	require.Equal(t, b.Committed, r.Outcome)
	require.Equal(t, op, r.OperationID)
	require.Equal(t, v.Fence.InventoryRevision+1, r.Snapshot.Fence.InventoryRevision)
	return r.Snapshot
}

func incarnation(t *testing.T, v b.Snapshot, id string) int64 {
	t.Helper()
	n := v.Incarnations[id]
	require.Positive(t, n, "missing present incarnation %q", id)
	return n
}

func mutate(t *testing.T, s *b.Store, v b.Snapshot, id string, disabled bool, reason string) b.Snapshot {
	t.Helper()
	r, err := s.Mutate(t.Context(), b.Mutation{Fence: v.Fence, Backend: id, Incarnation: incarnation(t, v, id), Disabled: disabled, Reason: reason})
	require.NoError(t, err)
	require.Equal(t, b.Committed, r.Outcome)
	return r.Snapshot
}

func snapshot(t *testing.T, s *b.Store, v b.Snapshot) b.Snapshot {
	t.Helper()
	n, err := s.Snapshot(t.Context(), v.Fence)
	require.NoError(t, err)
	return n
}

func scopedMutation(t *testing.T, s *b.Store, v b.Snapshot, rule b.ScopedRule, disabled bool) b.Snapshot {
	t.Helper()
	r, err := s.Mutate(t.Context(), b.Mutation{Fence: v.Fence, Backend: rule.Backend, Model: rule.Model, FactoryKind: rule.FactoryKind, Incarnation: v.Incarnations[rule.Backend], Disabled: disabled, Reason: rule.Reason})
	require.NoError(t, err)
	require.Equal(t, b.Committed, r.Outcome)
	return r.Snapshot
}

func runScopedContract(t *testing.T, s *b.Store, d *bun.DB, other func(*testing.T) *bun.DB, scope string) {
	t.Helper()
	t.Run("scoped floors receipts and retained factory", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "scoped-a"), "join", "scoped-x")
		model := b.ScopedRule{Backend: "scoped-x", Model: "logical?literal", Reason: "model"}
		factory := b.ScopedRule{FactoryKind: "configured-kind", Reason: "factory"}
		a = scopedMutation(t, s, a, model, true)
		a = scopedMutation(t, s, a, factory, true)
		require.Equal(t, []b.ScopedRule{model, factory}, a.ScopedRules)
		second := b.New(other(t))
		bb := accept(t, second, claim(t, second, scope, "scoped-b"), "join", "scoped-x")
		require.Equal(t, a.ScopedRules, bb.ScopedRules, "first-ever floor zero inherits decisions")
		before := a
		a = accept(t, s, a, "unchanged", "scoped-x")
		require.Equal(t, before.ScopedRules, a.ScopedRules)
		a = scopedMutation(t, s, a, b.ScopedRule{Backend: "scoped-x", Model: "later"}, true)
		receipt, err := second.ResolveInventory(t.Context(), before.Fence, "unchanged")
		require.NoError(t, err)
		require.Equal(t, before.ScopedRules, receipt.Snapshot.ScopedRules, "exact accepted receipt, not later state")
		a = accept(t, s, a, "remove")
		require.Equal(t, []b.ScopedRule{factory}, a.ScopedRules)
		bb = snapshot(t, second, bb)
		require.Len(t, bb.ScopedRules, 3, "local removal cannot prune another member's rule")
		a = accept(t, s, a, "readd", "scoped-x")
		require.Equal(t, []b.ScopedRule{factory}, a.ScopedRules, "scope revision floor must fence newer model decisions")
		require.Len(t, snapshot(t, second, bb).ScopedRules, 3)
		reboot := claim(t, second, scope, "scoped-b")
		reboot = accept(t, second, reboot, "restart", "scoped-x")
		require.Equal(t, bb.ScopedRules, reboot.ScopedRules, "claim and unchanged membership keep floors")
		a = scopedMutation(t, s, a, b.ScopedRule{Backend: model.Backend, Model: model.Model}, false)
		require.Equal(t, []b.ScopedRule{{Backend: "scoped-x", Model: "later"}, factory}, snapshot(t, second, reboot).ScopedRules, "explicit enable is scope-global but leaves other scopes intact")
		accept(t, second, reboot, "last-valid-removal")
		require.Equal(t, []b.ScopedRule{factory}, snapshot(t, s, a).ScopedRules, "all-members stale-model clearing")
		a = accept(t, s, a, "all-absent")
		require.Equal(t, []b.ScopedRule{factory}, a.ScopedRules)
		a = claim(t, second, scope, "scoped-a")
		require.Equal(t, []b.ScopedRule{factory}, a.ScopedRules, "factory survives restart with all absent")
		a = scopedMutation(t, second, a, b.ScopedRule{FactoryKind: factory.FactoryKind}, false)
		require.Empty(t, a.ScopedRules)
	})
	t.Run("scoped selector and ownership fences", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "scoped-fenced"), "join", "scoped-q")
		base := b.Mutation{Fence: a.Fence, Backend: "scoped-q", Model: "m", Incarnation: 1, Disabled: true}
		for _, change := range []func(*b.Mutation){
			func(m *b.Mutation) { m.Fence.WriterEpoch++ },
			func(m *b.Mutation) { m.Fence.InventoryRevision++ },
			func(m *b.Mutation) { m.Incarnation++ },
		} {
			m := base
			change(&m)
			r, err := s.Mutate(t.Context(), m)
			require.ErrorIs(t, err, b.ErrFence)
			require.Equal(t, b.RolledBack, r.Outcome)
		}
		for _, change := range []func(*b.Mutation){
			func(m *b.Mutation) { m.FactoryKind = "mixed" },
			func(m *b.Mutation) { m.Backend = "" },
			func(m *b.Mutation) { m.Model = "unsafe\n" },
		} {
			m := base
			change(&m)
			r, err := s.Mutate(t.Context(), m)
			require.ErrorIs(t, err, b.ErrInvalid)
			require.Equal(t, b.RolledBack, r.Outcome)
		}
		factoryFence := a.Fence
		factoryFence.InventoryRevision++
		r, err := s.Mutate(t.Context(), b.Mutation{Fence: factoryFence, FactoryKind: "fenced-kind", Disabled: true})
		require.ErrorIs(t, err, b.ErrFence)
		require.Equal(t, b.RolledBack, r.Outcome)
		require.Empty(t, snapshot(t, s, a).ScopedRules)
	})
	t.Run("global mixed scoped capacity", func(t *testing.T) {
		capacityScope := scope + "-other"
		a := accept(t, s, claim(t, s, capacityScope, "capacity-a"), "join", "capacity-x")
		bb := accept(t, s, claim(t, s, capacityScope, "capacity-b"), "join", "capacity-y")
		// Seed valid active decisions for a different member; b's projection is empty.
		require.NoError(t, d.RunInTx(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
			for i := range 4095 {
				_, err := tx.ExecContext(ctx, "INSERT INTO backend_override_scoped_decisions (scope,kind,target,model,decision_revision,disabled,reason) VALUES (?,'model','capacity-x',?,1,1,'')", capacityScope, fmt.Sprint(i))
				if err != nil {
					return err
				}
			}
			return nil
		}))
		bb = scopedMutation(t, s, bb, b.ScopedRule{FactoryKind: "capacity-kind"}, true)
		require.Len(t, bb.ScopedRules, 1)
		for _, m := range []b.Mutation{
			{Fence: bb.Fence, Backend: "capacity-y", Model: "overflow", Incarnation: 1, Disabled: true},
			{Fence: a.Fence, FactoryKind: "overflow-kind", Disabled: true},
		} {
			r, err := s.Mutate(t.Context(), m)
			require.ErrorIs(t, err, b.ErrFull)
			require.Equal(t, b.RolledBack, r.Outcome)
		}
		a = scopedMutation(t, s, a, b.ScopedRule{Backend: "capacity-x", Model: "0", Reason: "replace"}, true)
		require.Len(t, a.ScopedRules, 4096)
		a = scopedMutation(t, s, a, b.ScopedRule{Backend: "capacity-x", Model: "never-disabled"}, false)
		a = scopedMutation(t, s, a, b.ScopedRule{Backend: "capacity-x", Model: "0"}, false)
		bb = scopedMutation(t, s, bb, b.ScopedRule{Backend: "capacity-y", Model: "new"}, true)
		require.Len(t, bb.ScopedRules, 2)
	})
}

func runContract(t *testing.T, d *bun.DB, other func(*testing.T) *bun.DB) {
	t.Helper()
	runContractScope(t, d, other, t.Name())
}

func runContractScope(t *testing.T, d *bun.DB, other func(*testing.T) *bun.DB, scope string) {
	t.Helper()
	s := b.New(d)
	runScopedContract(t, s, d, other, scope)
	t.Run("mixed inventories and floors", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "a"), "a1", "x")
		a = mutate(t, s, a, "x", true, "maintenance")
		// Starting without x does not own it; startup absence cannot prune a.
		z := accept(t, s, claim(t, s, scope, "z"), "z1", "y")
		require.Equal(t, map[string]string{"x": "maintenance"}, snapshot(t, s, a).Disabled)
		require.Empty(t, z.Disabled)
		bb := accept(t, s, claim(t, s, scope, "b"), "b1", "x")
		require.Equal(t, map[string]string{"x": "maintenance"}, bb.Disabled, "first join inherits live decision")
		old := incarnation(t, a, "x")
		a = accept(t, s, a, "a2")
		require.Empty(t, a.Disabled)
		require.Empty(t, a.Incarnations)
		require.Empty(t, snapshot(t, s, a).Incarnations, "effective projection must not carry retired inventory")
		var retired int64
		require.NoError(t, d.NewRaw("SELECT incarnation FROM backend_override_memberships WHERE scope=? AND instance=? AND backend=? AND present=0", scope, "a", "x").Scan(t.Context(), &retired))
		require.Equal(t, old, retired, "retired membership survives only in storage")
		require.Equal(t, map[string]string{"x": "maintenance"}, snapshot(t, s, bb).Disabled, "offline b remains owner")
		a = accept(t, s, a, "a3", "x")
		require.Empty(t, a.Disabled, "known readd starts enabled")
		require.Equal(t, old+1, incarnation(t, a, "x"))
		var floor int64
		require.NoError(t, d.NewRaw("SELECT floor_revision FROM backend_override_memberships WHERE scope=? AND instance=? AND backend=?", scope, "a", "x").Scan(t.Context(), &floor))
		require.Positive(t, floor)
		// Unrelated scope revisions must not make an old decision cross the floor.
		z = mutate(t, s, z, "y", true, "unrelated")
		require.Empty(t, snapshot(t, s, a).Disabled)
		bb = mutate(t, s, bb, "x", true, "later")
		require.Equal(t, map[string]string{"x": "later"}, snapshot(t, s, a).Disabled)
		require.Equal(t, map[string]string{"x": "later"}, bb.Disabled)
		a = mutate(t, s, a, "x", false, "")
		require.Empty(t, snapshot(t, s, bb).Disabled)
		// Retire last eligible membership, retaining its counter/tombstone.
		a = mutate(t, s, a, "x", true, "final")
		a = accept(t, s, a, "a4")
		bb = accept(t, s, bb, "b2")
		fresh := accept(t, s, claim(t, s, scope, "fresh"), "f1", "x")
		require.Empty(t, fresh.Disabled, "no live disable after last eligible owner retires")
		a = accept(t, s, a, "a5", "x")
		a = mutate(t, s, a, "x", true, "new incarnation")
		require.Equal(t, map[string]string{"x": "new incarnation"}, snapshot(t, s, fresh).Disabled)
		isolated := accept(t, s, claim(t, s, scope+"-other", "a"), "a1", "x")
		require.Empty(t, isolated.Disabled)
		_ = bb
	})
	t.Run("fences receipts and reopen", func(t *testing.T) {
		a := claim(t, s, scope, "fenced")
		before := a
		a = accept(t, s, a, "first", "q")
		r, err := s.ResolveInventory(t.Context(), before.Fence, "first")
		require.NoError(t, err)
		require.Equal(t, b.Committed, r.Outcome)
		require.Equal(t, a, r.Snapshot)
		again, err := s.AcceptInventory(t.Context(), b.InventoryChange{Fence: before.Fence, OperationID: "first", IDs: []string{"q"}})
		require.NoError(t, err)
		require.Equal(t, r, again, "same receipt, no second revision")
		_, err = s.AcceptInventory(t.Context(), b.InventoryChange{Fence: before.Fence, OperationID: "stale"})
		require.ErrorIs(t, err, b.ErrFence)
		r, err = s.ResolveInventory(t.Context(), a.Fence, "never-started")
		require.NoError(t, err)
		require.Equal(t, b.RolledBack, r.Outcome)
		a = mutate(t, s, a, "q", true, "persist")
		// Receipt stores the acceptance projection, not a later decision snapshot.
		r, err = s.ResolveInventory(t.Context(), before.Fence, "first")
		require.NoError(t, err)
		require.Empty(t, r.Snapshot.Disabled)
		second := b.New(other(t))
		require.Equal(t, a, snapshot(t, second, a))
		reboot := claim(t, second, scope, "fenced")
		require.Greater(t, reboot.Fence.WriterEpoch, a.Fence.WriterEpoch)
		require.Equal(t, a.Fence.InventoryRevision, reboot.Fence.InventoryRevision)
		require.Equal(t, a.Incarnations, reboot.Incarnations)
		require.Equal(t, a.Disabled, reboot.Disabled)
		_, err = s.Mutate(t.Context(), b.Mutation{Fence: a.Fence, Backend: "q", Incarnation: 1, Disabled: false})
		require.ErrorIs(t, err, b.ErrFence)
		_, err = s.AcceptInventory(t.Context(), b.InventoryChange{Fence: a.Fence, OperationID: "old-process"})
		require.ErrorIs(t, err, b.ErrFence)
		_, err = s.Snapshot(t.Context(), a.Fence)
		require.ErrorIs(t, err, b.ErrFence)
		r, err = s.ResolveInventory(t.Context(), before.Fence, "first")
		require.ErrorIs(t, err, b.ErrFence)
		require.Equal(t, b.Unknown, r.Outcome)
		prior := reboot
		reboot = accept(t, second, reboot, "remove")
		reboot = accept(t, second, reboot, "readd", "q")
		require.Empty(t, reboot.Disabled)
		_, err = second.Mutate(t.Context(), b.Mutation{Fence: reboot.Fence, Backend: "q", Incarnation: incarnation(t, prior, "q"), Disabled: true})
		require.ErrorIs(t, err, b.ErrFence)
		_, err = second.Mutate(t.Context(), b.Mutation{Fence: prior.Fence, Backend: "q", Incarnation: incarnation(t, reboot, "q"), Disabled: true})
		require.ErrorIs(t, err, b.ErrFence)
		rmut, err := second.Mutate(t.Context(), b.Mutation{Fence: reboot.Fence, Backend: "missing", Incarnation: 1, Disabled: true})
		require.ErrorIs(t, err, b.ErrNotFound)
		require.Equal(t, b.RolledBack, rmut.Outcome)
		require.Empty(t, snapshot(t, second, reboot).Disabled)
		same := accept(t, second, reboot, "restart-unchanged", "q")
		require.Equal(t, reboot.Incarnations, same.Incarnations, "unchanged restart preserves incarnation")
		require.Equal(t, reboot.Disabled, same.Disabled, "unchanged restart preserves floor semantics")
	})
	t.Run("concurrent handles serialize", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "concurrent"), "join", "c")
		second := b.New(other(t))
		var wg sync.WaitGroup
		type reply struct {
			result b.MutationResult
			err    error
		}
		replies := make(chan reply, 12)
		for i := range 12 {
			wg.Go(func() {
				store := s
				if i%2 == 0 {
					store = second
				}
				r, err := store.Mutate(t.Context(), b.Mutation{Fence: a.Fence, Backend: "c", Incarnation: 1, Disabled: true, Reason: fmt.Sprint(i)})
				replies <- reply{r, err}
			})
		}
		wg.Wait()
		close(replies)
		last := a
		revisions := map[int64]bool{}
		for r := range replies {
			require.NoError(t, r.err)
			require.Equal(t, b.Committed, r.result.Outcome)
			require.False(t, revisions[r.result.Snapshot.Revision])
			revisions[r.result.Snapshot.Revision] = true
			if r.result.Snapshot.Revision > last.Revision {
				last = r.result.Snapshot
			}
		}
		require.Len(t, revisions, 12)
		require.Equal(t, last, snapshot(t, s, a), "last committed decision wins")
	})
	t.Run("concurrent acceptances fence loser", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "publication"), "join", "x")
		a = mutate(t, s, a, "x", true, "old")
		second := b.New(other(t))
		type reply struct {
			receipt b.InventoryReceipt
			err     error
		}
		replies := make(chan reply, 2)
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Go(func() {
				store := s
				if i == 1 {
					store = second
				}
				r, err := store.AcceptInventory(t.Context(), b.InventoryChange{Fence: a.Fence, OperationID: fmt.Sprint("candidate-", i), IDs: []string{fmt.Sprint("y", i)}})
				replies <- reply{r, err}
			})
		}
		wg.Wait()
		close(replies)
		commits := 0
		var winner b.InventoryReceipt
		for r := range replies {
			if r.err != nil {
				require.ErrorIs(t, r.err, b.ErrFence)
				require.Equal(t, b.RolledBack, r.receipt.Outcome)
				continue
			}
			require.Equal(t, b.Committed, r.receipt.Outcome)
			winner = r.receipt
			commits++
		}
		require.Equal(t, 1, commits)
		require.Equal(t, a.Fence.InventoryRevision+1, winner.Snapshot.Fence.InventoryRevision)
		require.NotContains(t, winner.Snapshot.Incarnations, "x")
		require.Equal(t, winner.Snapshot, snapshot(t, s, winner.Snapshot))
		receipt, err := s.ResolveInventory(t.Context(), a.Fence, winner.OperationID)
		require.NoError(t, err)
		require.Equal(t, winner, receipt)
	})
	t.Run("stale removal cannot clear successor disable", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "delayed"), "join", "stale")
		old := a
		a = accept(t, s, a, "remove")
		a = accept(t, s, a, "readd", "stale")
		a = mutate(t, s, a, "stale", true, "new")
		stale, err := s.AcceptInventory(t.Context(), b.InventoryChange{Fence: old.Fence, OperationID: "delayed-removal"})
		require.ErrorIs(t, err, b.ErrFence)
		require.Equal(t, b.RolledBack, stale.Outcome)
		require.Equal(t, a, snapshot(t, s, a))
	})
	t.Run("cancelled acceptance rolls back", func(t *testing.T) {
		a := accept(t, s, claim(t, s, scope, "cancelled"), "join", "x")
		a = mutate(t, s, a, "x", true, "keep")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r, err := s.AcceptInventory(ctx, b.InventoryChange{Fence: a.Fence, OperationID: "cancelled"})
		require.Error(t, err)
		require.Equal(t, b.RolledBack, r.Outcome)
		require.Equal(t, a, snapshot(t, s, a))
		resolved, err := s.ResolveInventory(t.Context(), a.Fence, "cancelled")
		require.NoError(t, err)
		require.Equal(t, b.RolledBack, resolved.Outcome)
	})
}
