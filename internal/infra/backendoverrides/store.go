// Package backendoverrides persists scoped backend decisions and owned inventories.
// Store borrows its Bun handle; migration and handle lifetime belong to its caller.
package backendoverrides

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/admin/policy"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/uptrace/bun"
)

var (
	ErrFence    = errors.New("backendoverrides: stale ownership")
	ErrNotFound = errors.New("backendoverrides: unknown backend")
	ErrInvalid  = errors.New("backendoverrides: invalid input")
	ErrFull     = errors.New("backendoverrides: scoped rule capacity")
)

type Outcome string

const (
	Unknown    Outcome = "unknown"
	Committed  Outcome = "committed"
	RolledBack Outcome = "rolled_back"
)

type InventoryFence struct {
	Scope, Instance                string
	WriterEpoch, InventoryRevision int64
}

// ScopedRule is one active exact exclusion, encoded in acceptance receipts.
type ScopedRule struct {
	Backend, Model, FactoryKind, Reason string
}

const MaxScopedRules = 4096

// Snapshot is the effective projection for one current inventory. Each result
// owns fresh maps and slices; consumers may retain them without copying.
type Snapshot struct {
	ScopedRules  []ScopedRule
	Fence        InventoryFence
	Revision     int64
	Incarnations map[string]int64
	Disabled     map[string]string
}
type InventoryChange struct {
	Fence       InventoryFence
	OperationID string
	IDs         []string
}
type InventoryReceipt struct {
	Outcome     Outcome
	OperationID string
	Snapshot    Snapshot
}
type Mutation struct {
	Fence       InventoryFence
	Backend     string
	Model       string
	FactoryKind string
	Incarnation int64
	Disabled    bool
	Reason      string
}
type MutationResult struct {
	Outcome  Outcome
	Snapshot Snapshot
}

// Repository is the durable backend state consumed by the process runtime.
type Repository interface {
	Claim(context.Context, string, string) (Snapshot, error)
	Snapshot(context.Context, InventoryFence) (Snapshot, error)
	AcceptInventory(context.Context, InventoryChange) (InventoryReceipt, error)
	ResolveInventory(context.Context, InventoryFence, string) (InventoryReceipt, error)
	Mutate(context.Context, Mutation) (MutationResult, error)
}

type Store struct{ db *bun.DB }

var _ Repository = (*Store)(nil)

// New borrows db without DDL. Call Migrate on SQLite/direct-admin, then VerifySchema.
func New(db *bun.DB) *Store { return &Store{db: db} }

func validName(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// transaction locks the scope row before any observations (also SQLite's first
// write), so all subsequent reads use the serialized state on either engine.
// A failed Commit is always unknown; no caller may publish its prepared snapshot.
func (s *Store) transaction(ctx context.Context, scope, instance string, fn func(bun.Tx) error) (Outcome, error) {
	if ctx == nil || s == nil || s.db == nil || !validName(scope) || !validName(instance) {
		return RolledBack, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RolledBack, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "INSERT INTO backend_override_scopes (scope,revision) VALUES (?,0) ON CONFLICT DO NOTHING", scope); err != nil {
		return RolledBack, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE backend_override_scopes SET revision=revision WHERE scope=?", scope); err != nil {
		return RolledBack, err
	}
	if err = fn(tx); err != nil {
		return RolledBack, err
	}
	if err = tx.Commit(); err != nil {
		return Unknown, err
	}
	return Committed, nil
}

func bump(ctx context.Context, tx bun.Tx, scope string) error {
	var revision int64
	return tx.NewRaw("UPDATE backend_override_scopes SET revision=revision+1 WHERE scope=? AND revision<? RETURNING revision", scope, int64(math.MaxInt64)).Scan(ctx, &revision)
}

type instanceRow struct {
	WriterEpoch, AcceptedInventoryRevision int64
	AcceptedOperationID, AcceptedReceipt   string
}

func instance(ctx context.Context, tx bun.Tx, f InventoryFence) (instanceRow, error) {
	var r instanceRow
	err := tx.NewRaw("SELECT writer_epoch,accepted_inventory_revision,accepted_operation_id,accepted_receipt FROM backend_override_instances WHERE scope=? AND instance=?", f.Scope, f.Instance).Scan(ctx, &r)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.WriterEpoch != f.WriterEpoch {
		return r, ErrFence
	}
	return r, err
}

func fenced(ctx context.Context, tx bun.Tx, f InventoryFence) error {
	r, err := instance(ctx, tx, f)
	if err == nil && r.AcceptedInventoryRevision != f.InventoryRevision {
		return ErrFence
	}
	return err
}

// Claim supersedes every previous boot of this stable instance. Startup must
// reconcile the returned durable inventory before serving; old boots fail closed.
func (s *Store) Claim(ctx context.Context, scope, id string) (Snapshot, error) {
	f := InventoryFence{Scope: scope, Instance: id}
	var out Snapshot
	_, err := s.transaction(ctx, scope, id, func(tx bun.Tx) error {
		if err := tx.NewRaw(`INSERT INTO backend_override_instances
 (scope,instance,writer_epoch,accepted_inventory_revision,accepted_operation_id,accepted_receipt)
 VALUES (?,?,1,0,'','') ON CONFLICT (scope,instance) DO UPDATE
 SET writer_epoch=backend_override_instances.writer_epoch+1
 WHERE backend_override_instances.writer_epoch<? RETURNING writer_epoch,accepted_inventory_revision`, scope, id, int64(math.MaxInt64)).Scan(ctx, &f.WriterEpoch, &f.InventoryRevision); err != nil {
			return err
		}
		if err := bump(ctx, tx, scope); err != nil {
			return err
		}
		var err error
		out, err = projection(ctx, tx, f)
		return err
	})
	if err != nil {
		return Snapshot{}, err
	}
	return out, nil
}

// Snapshot returns one scope-serialized local projection. Applicability requires
// the exact epoch/inventory fence as well as a newer Revision at the consumer.
func (s *Store) Snapshot(ctx context.Context, f InventoryFence) (Snapshot, error) {
	var out Snapshot
	_, err := s.transaction(ctx, f.Scope, f.Instance, func(tx bun.Tx) error {
		if err := fenced(ctx, tx, f); err != nil {
			return err
		}
		var err error
		out, err = projection(ctx, tx, f)
		return err
	})
	if err != nil {
		return Snapshot{}, err
	}
	return out, nil
}

func projection(ctx context.Context, tx bun.Tx, f InventoryFence) (Snapshot, error) {
	v := Snapshot{Fence: f, Incarnations: map[string]int64{}, Disabled: map[string]string{}}
	if err := tx.NewRaw("SELECT revision FROM backend_override_scopes WHERE scope=?", f.Scope).Scan(ctx, &v.Revision); err != nil {
		return Snapshot{}, err
	}
	var rows []struct {
		Backend     string
		Incarnation int64
		Reason      sql.NullString
	}
	err := tx.NewRaw(`SELECT m.backend,m.incarnation,d.reason FROM backend_override_memberships m
 LEFT JOIN backend_override_decisions d ON m.scope=d.scope AND m.backend=d.backend AND d.disabled=1 AND m.floor_revision<d.decision_revision
 WHERE m.scope=? AND m.instance=? AND m.present=1`, f.Scope, f.Instance).Scan(ctx, &rows)
	for _, r := range rows {
		v.Incarnations[r.Backend] = r.Incarnation
		if r.Reason.Valid {
			v.Disabled[r.Backend] = r.Reason.String
		}
	}
	if err != nil {
		return Snapshot{}, err
	}
	var rules []struct{ Kind, Target, Model, Reason string }
	err = tx.NewRaw(`SELECT d.kind,d.target,d.model,d.reason FROM backend_override_scoped_decisions d
 WHERE d.scope=? AND d.disabled=1 AND (d.kind='factory' OR EXISTS (
 SELECT 1 FROM backend_override_memberships m WHERE m.scope=d.scope AND m.instance=?
 AND m.backend=d.target AND m.present=1 AND m.floor_revision<d.decision_revision))
 ORDER BY CASE d.kind WHEN 'model' THEN 0 ELSE 1 END,d.target,d.model`, f.Scope, f.Instance).Scan(ctx, &rules)
	for _, r := range rules {
		rule := ScopedRule{Reason: r.Reason}
		if r.Kind == "factory" {
			rule.FactoryKind = r.Target
		} else {
			rule.Backend, rule.Model = r.Target, r.Model
		}
		v.ScopedRules = append(v.ScopedRules, rule)
	}
	return v, err
}

// AcceptInventory atomically changes only this instance's memberships and stores
// its exact acceptance projection. OperationID must be unique per acceptance;
// callers retain the same ID while resolving and admit no successor until resolved.
func (s *Store) AcceptInventory(ctx context.Context, c InventoryChange) (InventoryReceipt, error) {
	out := InventoryReceipt{Outcome: Unknown, OperationID: c.OperationID}
	if c.OperationID == "" || len(c.OperationID) > 128 || c.Fence.InventoryRevision < 0 || c.Fence.InventoryRevision == math.MaxInt64 {
		return InventoryReceipt{Outcome: RolledBack, OperationID: c.OperationID}, ErrInvalid
	}
	ids := make(map[string]bool, len(c.IDs))
	for _, id := range c.IDs {
		if id == "" || !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
			return InventoryReceipt{Outcome: RolledBack, OperationID: c.OperationID}, ErrInvalid
		}
		ids[id] = true
	}
	outcome, err := s.transaction(ctx, c.Fence.Scope, c.Fence.Instance, func(tx bun.Tx) error {
		r, err := instance(ctx, tx, c.Fence)
		if err != nil {
			return err
		}
		if r.AcceptedOperationID == c.OperationID {
			if err := jsoncodec.Unmarshal([]byte(r.AcceptedReceipt), &out); err != nil {
				return err
			}
			if out.Snapshot.Fence.WriterEpoch != c.Fence.WriterEpoch || out.Snapshot.Fence.InventoryRevision != c.Fence.InventoryRevision+1 {
				return ErrFence
			}
			return nil
		}
		if r.AcceptedInventoryRevision != c.Fence.InventoryRevision {
			return ErrFence
		}
		if err := bump(ctx, tx, c.Fence.Scope); err != nil {
			return err
		}
		var memberships []struct {
			Backend     string
			Incarnation int64
			Present     bool
		}
		if err := tx.NewRaw("SELECT backend,incarnation,present FROM backend_override_memberships WHERE scope=? AND instance=?", c.Fence.Scope, c.Fence.Instance).Scan(ctx, &memberships); err != nil {
			return err
		}
		for _, m := range memberships {
			present := ids[m.Backend]
			delete(ids, m.Backend)
			if present == m.Present {
				continue
			}
			if m.Incarnation == math.MaxInt64 {
				return ErrInvalid
			}
			// A known re-add is newer than every decision already committed.
			if _, err := tx.ExecContext(ctx, `UPDATE backend_override_memberships SET present=?,incarnation=incarnation+?,
 floor_revision=(SELECT revision FROM backend_override_scopes WHERE scope=?)
 WHERE scope=? AND instance=? AND backend=?`, boolInt(present), boolInt(present), c.Fence.Scope, c.Fence.Scope, c.Fence.Instance, m.Backend); err != nil {
				return err
			}
		}
		for id := range ids {
			if _, err := tx.ExecContext(ctx, "INSERT INTO backend_override_memberships (scope,instance,backend,incarnation,present,floor_revision) VALUES (?,?,?,1,1,0)", c.Fence.Scope, c.Fence.Instance, id); err != nil {
				return err
			}
		}
		// No heartbeat or local inventory can retire a different instance's claim.
		if _, err := tx.ExecContext(ctx, `UPDATE backend_override_decisions SET disabled=0,reason='',
 decision_revision=(SELECT revision FROM backend_override_scopes WHERE scope=?)
 WHERE scope=? AND disabled=1 AND NOT EXISTS (
 SELECT 1 FROM backend_override_memberships m
 WHERE m.scope=backend_override_decisions.scope AND m.backend=backend_override_decisions.backend
 AND m.present=1 AND m.floor_revision<backend_override_decisions.decision_revision)`, c.Fence.Scope, c.Fence.Scope); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE backend_override_scoped_decisions SET disabled=0,reason='',
 decision_revision=(SELECT revision FROM backend_override_scopes WHERE scope=?)
 WHERE scope=? AND kind='model' AND disabled=1 AND NOT EXISTS (
 SELECT 1 FROM backend_override_memberships m
 WHERE m.scope=backend_override_scoped_decisions.scope AND m.backend=backend_override_scoped_decisions.target
 AND m.present=1 AND m.floor_revision<backend_override_scoped_decisions.decision_revision)`, c.Fence.Scope, c.Fence.Scope); err != nil {
			return err
		}
		f := c.Fence
		f.InventoryRevision++
		out.Snapshot, err = projection(ctx, tx, f)
		if err != nil {
			return err
		}
		out.Outcome = Committed
		raw, err := jsoncodec.Marshal(out)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE backend_override_instances SET accepted_inventory_revision=?,accepted_operation_id=?,accepted_receipt=? WHERE scope=? AND instance=?", f.InventoryRevision, c.OperationID, string(raw), f.Scope, f.Instance)
		return err
	})
	if err != nil {
		return InventoryReceipt{Outcome: outcome, OperationID: c.OperationID}, err
	}
	return out, nil
}

// ResolveInventory may run only after the original AcceptInventory call has
// completed/joined, never concurrently with a possibly not-yet-started write.
// Fence carries its pre-acceptance revision. Absence at that revision then proves
// rollback; a successor epoch/revision without this receipt is unknown + ErrFence.
func (s *Store) ResolveInventory(ctx context.Context, f InventoryFence, op string) (InventoryReceipt, error) {
	out := InventoryReceipt{Outcome: Unknown, OperationID: op}
	if op == "" {
		return out, ErrInvalid
	}
	_, err := s.transaction(ctx, f.Scope, f.Instance, func(tx bun.Tx) error {
		r, err := instance(ctx, tx, f)
		if err != nil {
			return err
		}
		if r.AcceptedOperationID == op {
			if err := jsoncodec.Unmarshal([]byte(r.AcceptedReceipt), &out); err != nil {
				return err
			}
			if out.Snapshot.Fence.WriterEpoch != f.WriterEpoch || out.Snapshot.Fence.InventoryRevision != f.InventoryRevision+1 {
				return ErrFence
			}
			return nil
		}
		if r.AcceptedInventoryRevision != f.InventoryRevision {
			return ErrFence
		}
		out.Outcome = RolledBack
		return nil
	})
	if err != nil {
		return InventoryReceipt{Outcome: Unknown, OperationID: op}, err
	}
	return out, nil
}

// Mutate fences every write by epoch/inventory, and backend/model writes by
// present incarnation. The host validates configured FactoryKind targets.
func (s *Store) Mutate(ctx context.Context, m Mutation) (MutationResult, error) {
	if !validMutation(m) {
		return MutationResult{Outcome: RolledBack}, ErrInvalid
	}
	var out Snapshot
	outcome, err := s.transaction(ctx, m.Fence.Scope, m.Fence.Instance, func(tx bun.Tx) error {
		if err := fenced(ctx, tx, m.Fence); err != nil {
			return err
		}
		if m.FactoryKind == "" {
			var incarnation int64
			err := tx.NewRaw("SELECT incarnation FROM backend_override_memberships WHERE scope=? AND instance=? AND backend=? AND present=1", m.Fence.Scope, m.Fence.Instance, m.Backend).Scan(ctx, &incarnation)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if incarnation != m.Incarnation {
				return ErrFence
			}
		}
		if m.Model != "" || m.FactoryKind != "" {
			if err := mutateScoped(ctx, tx, m); err != nil {
				return err
			}
			var err error
			out, err = projection(ctx, tx, m.Fence)
			return err
		}
		if err := bump(ctx, tx, m.Fence.Scope); err != nil {
			return err
		}
		// A decision revision advances only when that decision changes, not on polling or unrelated writes.
		_, err := tx.ExecContext(ctx, `INSERT INTO backend_override_decisions (scope,backend,decision_revision,disabled,reason)
 SELECT scope,?,revision,?,? FROM backend_override_scopes WHERE scope=?
 ON CONFLICT (scope,backend) DO UPDATE SET decision_revision=excluded.decision_revision,
 disabled=excluded.disabled,reason=excluded.reason`, m.Backend, boolInt(m.Disabled), m.Reason, m.Fence.Scope)
		if err != nil {
			return err
		}
		out, err = projection(ctx, tx, m.Fence)
		return err
	})
	if err != nil {
		return MutationResult{Outcome: outcome}, err
	}
	return MutationResult{Outcome: Committed, Snapshot: out}, nil
}

func validMutation(m Mutation) bool {
	if m.Model == "" && m.FactoryKind == "" {
		return len(m.Reason) <= 256 && utf8.ValidString(m.Reason) && !strings.ContainsFunc(m.Reason, unicode.IsControl) && (m.Disabled || m.Reason == "")
	}
	return (m.FactoryKind == "" || m.Incarnation == 0) && policy.ValidBackendExclusion(m.Backend, m.Model, m.FactoryKind, m.Reason, m.Disabled)
}

func mutateScoped(ctx context.Context, tx bun.Tx, m Mutation) error {
	kind, target := "model", m.Backend
	if m.FactoryKind != "" {
		kind, target = "factory", m.FactoryKind
	}
	if m.Disabled {
		var active, existing int
		if err := tx.NewRaw("SELECT count(*) FROM backend_override_scoped_decisions WHERE scope=? AND disabled=1", m.Fence.Scope).Scan(ctx, &active); err != nil {
			return err
		}
		if err := tx.NewRaw("SELECT count(*) FROM backend_override_scoped_decisions WHERE scope=? AND kind=? AND target=? AND model=? AND disabled=1", m.Fence.Scope, kind, target, m.Model).Scan(ctx, &existing); err != nil {
			return err
		}
		if active >= MaxScopedRules && existing == 0 {
			return ErrFull
		}
	}
	if err := bump(ctx, tx, m.Fence.Scope); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO backend_override_scoped_decisions (scope,kind,target,model,decision_revision,disabled,reason)
 SELECT scope,?,?,?,revision,?,? FROM backend_override_scopes WHERE scope=?
 ON CONFLICT (scope,kind,target,model) DO UPDATE SET decision_revision=excluded.decision_revision,
 disabled=excluded.disabled,reason=excluded.reason`, kind, target, m.Model, boolInt(m.Disabled), m.Reason, m.Fence.Scope)
	return err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
