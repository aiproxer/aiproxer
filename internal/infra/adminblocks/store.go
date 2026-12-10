// Package adminblocks persists revisioned operator block sets over a borrowed Bun handle.
package adminblocks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/aiproxer/aiproxer/internal/core/auth"
	principalscope "github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/uptrace/bun"
)

type Kind string

const (
	Identity Kind = "identity"
	Address  Kind = "address"
	Session  Kind = "session"
)

var (
	ErrCapacity    = errors.New("adminblocks: capacity")
	ErrUnavailable = errors.New("adminblocks: unavailable")
	ErrInvalid     = errors.New("adminblocks: invalid rule or scope")
)

// Rule carries an already validated normalized key and an absolute UTC deadline.
// Identity keys are principal/<id> or credential/<id>; address keys are masked prefixes.
// A zero ExpiresAt means indefinite. Validation and reason sanitization belong to callers.
type Rule struct {
	Kind      Kind
	Key       string
	Qualifier principalscope.Qualifier
	Reason    string
	ExpiresAt time.Time
}
type Snapshot struct {
	Kind     Kind
	Revision int64
	Rules    []Rule
}
type DeleteResult struct {
	Snapshot       Snapshot
	Found          bool
	ReasonSupplied bool
}

// Repository is the revisioned block state consumed by the process runtime.
type Repository interface {
	Put(context.Context, string, Rule, time.Time) (Snapshot, error)
	Delete(context.Context, string, Kind, string, time.Time) (DeleteResult, error)
	DeleteQualified(context.Context, string, Kind, string, principalscope.Qualifier, time.Time) (DeleteResult, error)
	Snapshot(context.Context, string, Kind, time.Time) (Snapshot, error)
	Revisions(context.Context, string) (map[Kind]int64, error)
}

// Store borrows its database. It neither migrates on open nor owns Close.
type Store struct{ db *bun.DB }

var _ Repository = (*Store)(nil)

// OpenStore verifies readiness without DDL, including on transaction-pooled PostgreSQL.
// SQLite and direct/admin PostgreSQL must call Migrate first.
func OpenStore(ctx context.Context, db *bun.DB) (*Store, error) {
	if err := VerifySchema(ctx, db); err != nil {
		return nil, unavailable(err)
	}
	return &Store{db: db}, nil
}

func validKind(kind Kind) bool { return kind == Identity || kind == Address || kind == Session }
func validKey(kind Kind, key string) bool {
	switch kind {
	case Identity:
		sub, id, ok := strings.Cut(key, "/")
		return ok && (auth.BlockKey{Kind: auth.BlockKind(sub), ID: id}).Valid()
	case Address:
		p, err := netip.ParsePrefix(key)
		return err == nil && p == p.Masked() && !p.Addr().Is4In6() && p.String() == key
	case Session:
		return key != "" && strings.TrimSpace(key) == key && !strings.ContainsFunc(key, unicode.IsControl)
	default:
		return false
	}
}

func validScope(scope string) bool {
	if scope == "" || len(scope) > 128 {
		return false
	}
	for _, c := range scope {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", c) {
			return false
		}
	}
	return true
}
func unavailable(err error) error { return fmt.Errorf("%w: %w", ErrUnavailable, err) }

// Put commits a complete kind snapshot. Retrying the same Rule never renews its deadline.
func (s *Store) Put(ctx context.Context, scope string, rule Rule, now time.Time) (Snapshot, error) {
	result, err := s.mutate(ctx, scope, rule, now, false)
	return result.Snapshot, err
}

// Delete returns a committed full snapshot even when Found is false.
func (s *Store) Delete(ctx context.Context, scope string, kind Kind, key string, now time.Time) (DeleteResult, error) {
	return s.mutate(ctx, scope, Rule{Kind: kind, Key: key}, now, true)
}

// DeleteQualified addresses the complete owned key; Delete retains the global default.
func (s *Store) DeleteQualified(ctx context.Context, namespace string, kind Kind, key string, qualifier principalscope.Qualifier, now time.Time) (DeleteResult, error) {
	return s.mutate(ctx, namespace, Rule{Kind: kind, Key: key, Qualifier: qualifier}, now, true)
}

func (s *Store) mutate(ctx context.Context, scope string, rule Rule, now time.Time, remove bool) (DeleteResult, error) {
	if !validScope(scope) || !validKey(rule.Kind, rule.Key) || !validQualifier(rule.Kind, rule.Qualifier) {
		return DeleteResult{}, ErrInvalid
	}
	if !rule.ExpiresAt.IsZero() && (rule.ExpiresAt.UnixNano() == 0 || !time.Unix(0, rule.ExpiresAt.UnixNano()).Equal(rule.ExpiresAt)) {
		return DeleteResult{}, ErrInvalid
	}
	var result DeleteResult
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := advanceRevision(ctx, tx, scope, rule.Kind); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM admin_block_rules WHERE scope=? AND kind=? AND expires_at<>0 AND expires_at<=?`, scope, rule.Kind, now.UnixNano()); err != nil {
			return err
		}
		if remove {
			var reasons []string
			if err := tx.NewRaw(`DELETE FROM admin_block_rules WHERE scope=? AND kind=? AND rule_key=? AND owner_tenant=? AND owner_department=? RETURNING reason`, scope, rule.Kind, rule.Key, rule.Qualifier.Tenant.Value, rule.Qualifier.Department.Value).Scan(ctx, &reasons); err != nil {
				return err
			}
			result.Found = len(reasons) != 0
			result.ReasonSupplied = result.Found && reasons[0] != ""
		} else if err := putRule(ctx, tx, scope, rule); err != nil {
			return err
		}
		var err error
		result.Snapshot, err = readSnapshot(ctx, tx, scope, rule.Kind, now)
		return err
	})
	if errors.Is(err, ErrCapacity) {
		return DeleteResult{}, ErrCapacity
	}
	// A commit error may be ambiguous. Never return the provisional snapshot or retry it.
	if err != nil {
		return DeleteResult{}, unavailable(err)
	}
	return result, nil
}

func advanceRevision(ctx context.Context, tx bun.Tx, scope string, kind Kind) error {
	// The first statement is a write: SQLite cannot suffer a read-to-write upgrade.
	// PostgreSQL's following UPDATE holds the kind row lock through snapshot and commit.
	if _, err := tx.ExecContext(ctx, `INSERT INTO admin_block_revisions(scope,kind,revision) VALUES (?,?,0) ON CONFLICT(scope,kind) DO NOTHING`, scope, kind); err != nil {
		return err
	}
	lock, err := tx.ExecContext(ctx, `UPDATE admin_block_revisions SET revision=revision+1 WHERE scope=? AND kind=? AND revision<9223372036854775807`, scope, kind)
	if err != nil {
		return err
	}
	affected, err := lock.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errors.New("revision exhausted")
	}
	return nil
}

func validQualifier(kind Kind, qualifier principalscope.Qualifier) bool {
	return qualifier.Valid() && (kind == Identity || kind == Session || qualifier == (principalscope.Qualifier{}))
}

func putRule(ctx context.Context, tx bun.Tx, scope string, rule Rule) error {
	var count int
	if err := tx.NewRaw(`SELECT count(*) FROM admin_block_rules WHERE scope=? AND kind=? AND NOT (rule_key=? AND owner_tenant=? AND owner_department=?)`, scope, rule.Kind, rule.Key, rule.Qualifier.Tenant.Value, rule.Qualifier.Department.Value).Scan(ctx, &count); err != nil {
		return err
	}
	if count >= 4096 {
		return ErrCapacity
	}
	var expiry int64
	if !rule.ExpiresAt.IsZero() {
		expiry = rule.ExpiresAt.UnixNano()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO admin_block_rules(scope,kind,rule_key,owner_tenant,owner_department,reason,expires_at) VALUES (?,?,?,?,?,?,?) ON CONFLICT(scope,kind,rule_key,owner_tenant,owner_department) DO UPDATE SET reason=excluded.reason,expires_at=excluded.expires_at`, scope, rule.Kind, rule.Key, rule.Qualifier.Tenant.Value, rule.Qualifier.Department.Value, rule.Reason, expiry)
	return err
}

// Snapshot reads revision and unexpired rules in one statement's coherent database view.
// Expiry filters never rewrite deadlines or reset the retained revision counter.
func (s *Store) Snapshot(ctx context.Context, scope string, kind Kind, now time.Time) (Snapshot, error) {
	if !validScope(scope) || !validKind(kind) {
		return Snapshot{}, ErrInvalid
	}
	snap, err := readSnapshot(ctx, s.db, scope, kind, now)
	if err != nil {
		return Snapshot{}, unavailable(err)
	}
	return snap, nil
}

func readSnapshot(ctx context.Context, db bun.IDB, scope string, kind Kind, now time.Time) (Snapshot, error) {
	var rows []struct {
		Revision        int64
		RuleKey         sql.NullString
		OwnerTenant     sql.NullString
		OwnerDepartment sql.NullString
		Reason          sql.NullString
		ExpiresAt       sql.NullInt64
	}
	err := db.NewRaw(`SELECT v.revision,r.rule_key,r.owner_tenant,r.owner_department,r.reason,r.expires_at FROM admin_block_revisions v LEFT JOIN admin_block_rules r ON r.scope=v.scope AND r.kind=v.kind AND (r.expires_at=0 OR r.expires_at>?) WHERE v.scope=? AND v.kind=? ORDER BY r.rule_key,r.owner_tenant,r.owner_department`, now.UnixNano(), scope, kind).Scan(ctx, &rows)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{Kind: kind}
	for _, r := range rows {
		snap.Revision = r.Revision
		if !r.RuleKey.Valid {
			continue
		}
		rule := Rule{Kind: kind, Key: r.RuleKey.String, Reason: r.Reason.String}
		if !r.OwnerTenant.Valid || !r.OwnerDepartment.Valid {
			return Snapshot{}, ErrInvalid
		}
		if r.OwnerTenant.String != "" {
			rule.Qualifier.Tenant = principalscope.Known(r.OwnerTenant.String)
		}
		if r.OwnerDepartment.String != "" {
			rule.Qualifier.Department = principalscope.Known(r.OwnerDepartment.String)
		}
		if !validQualifier(kind, rule.Qualifier) {
			return Snapshot{}, ErrInvalid
		}
		if r.ExpiresAt.Int64 != 0 {
			rule.ExpiresAt = time.Unix(0, r.ExpiresAt.Int64).UTC()
		}
		snap.Rules = append(snap.Rules, rule)
	}
	return snap, nil
}

// Revisions is a single-statement observation; absent kinds have revision zero.
func (s *Store) Revisions(ctx context.Context, scope string) (map[Kind]int64, error) {
	if !validScope(scope) {
		return nil, ErrInvalid
	}
	var rows []struct {
		Kind     Kind
		Revision int64
	}
	if err := s.db.NewRaw(`SELECT kind,revision FROM admin_block_revisions WHERE scope=?`, scope).Scan(ctx, &rows); err != nil {
		return nil, unavailable(err)
	}
	revisions := map[Kind]int64{Identity: 0, Address: 0, Session: 0}
	for _, r := range rows {
		revisions[r.Kind] = r.Revision
	}
	return revisions, nil
}
