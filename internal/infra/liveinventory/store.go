// Package liveinventory stores bounded advisory replicas, never execution or control authority.
package liveinventory

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect"
)

const (
	MaxSlots    = 64
	MaxPayload  = 1 << 20
	WorkBudget  = 2 * time.Second
	FreshFor    = 6 * time.Second
	LeaseFor    = 15 * time.Second
	MetadataFor = 60 * time.Second
)

var (
	ErrUnavailable = errors.New("liveinventory: unavailable")
	ErrInvalid     = errors.New("liveinventory: invalid")
	ErrCapacity    = errors.New("liveinventory: capacity")
	ErrConflict    = errors.New("liveinventory: conflict")
)

// Repository is the bounded replica contract used by the parity catalog and process reader.
type Repository interface {
	Publish(context.Context, string, string, int64, []byte) (Publication, error)
	Snapshot(context.Context, string) (Snapshot, error)
	Expire(context.Context, string, string) error
}

// Store borrows its pool. It owns no worker or close obligation.
type Store struct{ db *bun.DB }

var _ Repository = (*Store)(nil)

type Publication struct {
	Slot        int
	Incarnation string
	Revision    int64
	Age         time.Duration
}
type Source struct {
	Slot          int
	Incarnation   string
	Revision      int64
	FormatVersion int
	Age           time.Duration
	Remaining     time.Duration
	Status        string
	Payload       []byte
}
type Snapshot struct {
	ReadAt  time.Time
	Sources []Source
}

func clockSQL(db *bun.DB) string {
	if db.Dialect().Name() == dialect.PG {
		return "CAST(EXTRACT(EPOCH FROM statement_timestamp())*1000 AS BIGINT)"
	}
	return "CAST((julianday('now')-2440587.5)*86400000 AS BIGINT)"
}

func OpenStore(ctx context.Context, db *bun.DB) (*Store, error) {
	if ctx == nil || db == nil {
		return nil, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, WorkBudget)
	defer cancel()
	if err := VerifySchema(ctx, db); err != nil {
		return nil, ErrUnavailable
	}
	return &Store{db: db}, nil
}

func validScope(s string) bool {
	if len(s) < 1 || len(s) > 128 {
		return false
	}
	for _, c := range []byte(s) {
		allowed := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !allowed {
			return false
		}
	}
	return true
}

func validOwner(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range []byte(s) {
		hexDigit := c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
		if !hexDigit {
			return false
		}
	}
	return true
}

func validPayload(p []byte) bool {
	return len(p) > 0 && len(p) <= MaxPayload && jsoncodec.Valid(p) && bytes.TrimSpace(p)[0] == '{'
}

type slotRow struct {
	Source
	heartbeat, expires int64
}

func (s *Store) read(ctx context.Context, scope string, payload bool) (int64, []slotRow, error) {
	data := "NULL"
	filter := ""
	if payload {
		length := "length"
		if s.db.Dialect().Name() == dialect.PG {
			length = "octet_length"
		}
		data = "CASE WHEN s.format_version=1 AND s.expires_ms>now_ms AND s.heartbeat_ms>now_ms-15000 AND " + length + "(s.payload)<=1048576 THEN s.payload ELSE NULL END"
		filter = " AND s.heartbeat_ms>now_ms-60000"
	}
	rows, err := s.db.QueryContext(ctx, `WITH clock AS (SELECT `+clockSQL(s.db)+` AS now_ms)
 SELECT now_ms,COALESCE(s.slot,0),COALESCE(substr(s.incarnation,1,33),''),
 COALESCE(s.revision,0),COALESCE(s.format_version,0),COALESCE(s.heartbeat_ms,0),COALESCE(s.expires_ms,0),`+data+`
 FROM clock LEFT JOIN live_inventory_slots s ON s.scope=?`+filter+` ORDER BY s.slot LIMIT 65`, scope)
	if err != nil {
		return 0, nil, ErrUnavailable
	}
	defer func() { _ = rows.Close() }()
	var now int64
	var result []slotRow
	for rows.Next() {
		var r slotRow
		if err := rows.Scan(&now, &r.Slot, &r.Incarnation, &r.Revision, &r.FormatVersion, &r.heartbeat, &r.expires, &r.Payload); err != nil {
			return 0, nil, ErrUnavailable
		}
		if r.Slot == 0 {
			continue
		}
		if r.Slot < 1 || r.Slot > MaxSlots || len(result) >= MaxSlots {
			return 0, nil, ErrUnavailable
		}
		r.Age = time.Duration(max(0, min(MetadataFor.Milliseconds(), now-r.heartbeat))) * time.Millisecond
		r.Remaining = time.Duration(max(0, min(LeaseFor.Milliseconds(), r.expires-now))) * time.Millisecond
		r.Status = "fresh"
		switch {
		case r.Age >= LeaseFor || r.Remaining == 0:
			r.Status = "expired"
		case r.Age > FreshFor:
			r.Status = "stale"
		}
		if payload && r.Status != "expired" && (!validOwner(r.Incarnation) || r.Revision <= 0 || r.FormatVersion != 1 || !validPayload(r.Payload)) {
			r.Status = "invalid"
			r.Payload = nil
		}
		result = append(result, r)
	}
	if rows.Err() != nil || rows.Close() != nil {
		return 0, nil, ErrUnavailable
	}
	return now, result, nil
}

func (s *Store) Snapshot(ctx context.Context, scope string) (Snapshot, error) {
	if ctx == nil || !validScope(scope) {
		return Snapshot{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, WorkBudget)
	defer cancel()
	now, rows, err := s.read(ctx, scope, true)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{ReadAt: time.UnixMilli(now).UTC()}
	for _, r := range rows {
		snap.Sources = append(snap.Sources, r.Source)
	}
	return snap, nil
}

// Publish makes one conditional attempt; conflicts are retried at the caller's cadence.
// Repeating an exact committed revision acknowledges it without extending its lease.
func (s *Store) Publish(ctx context.Context, scope, owner string, revision int64, payload []byte) (Publication, error) {
	if ctx == nil || !validScope(scope) || !validOwner(owner) || revision <= 0 || !validPayload(payload) {
		return Publication{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, WorkBudget)
	defer cancel()
	_, rows, err := s.read(ctx, scope, false)
	if err != nil {
		return Publication{}, err
	}
	chosen := slotRow{}
	occupied := [MaxSlots + 1]bool{}
	for _, r := range rows {
		occupied[r.Slot] = true
		if r.Incarnation == owner {
			if revision <= r.Revision {
				return s.resolve(ctx, scope, r.Slot, owner, revision, payload, ErrConflict)
			}
			chosen = r
			break
		}
	}
	if chosen.Slot == 0 {
		for _, r := range rows {
			if r.Status == "expired" {
				chosen = r
				break
			}
		}
		if chosen.Slot == 0 {
			for slot := 1; slot <= MaxSlots; slot++ {
				if !occupied[slot] {
					chosen.Slot = slot
					break
				}
			}
		}
	}
	if chosen.Slot == 0 {
		return Publication{}, ErrCapacity
	}
	// The observed owner/revision fence prevents a delayed claimant overwriting a successor.
	query := `INSERT INTO live_inventory_slots(scope,slot,incarnation,revision,format_version,heartbeat_ms,expires_ms,payload)
 VALUES(?,?,?,?,1,` + clockSQL(s.db) + `,` + clockSQL(s.db) + `+15000,?)
 ON CONFLICT(scope,slot) DO UPDATE SET incarnation=excluded.incarnation,revision=excluded.revision,
 format_version=1,heartbeat_ms=excluded.heartbeat_ms,expires_ms=excluded.expires_ms,payload=excluded.payload
 WHERE live_inventory_slots.incarnation=? AND live_inventory_slots.revision=?
 AND ((live_inventory_slots.incarnation=excluded.incarnation AND live_inventory_slots.revision<excluded.revision)
 OR (live_inventory_slots.incarnation<>excluded.incarnation AND (live_inventory_slots.expires_ms<=excluded.heartbeat_ms OR live_inventory_slots.heartbeat_ms<=excluded.heartbeat_ms-15000)))`
	result, err := s.db.ExecContext(ctx, query, scope, chosen.Slot, owner, revision, payload, chosen.Incarnation, chosen.Revision)
	if err != nil {
		return s.resolve(ctx, scope, chosen.Slot, owner, revision, payload, ErrUnavailable)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return s.resolve(ctx, scope, chosen.Slot, owner, revision, payload, ErrUnavailable)
	}
	if n != 1 {
		return s.resolve(ctx, scope, chosen.Slot, owner, revision, payload, ErrConflict)
	}
	return s.resolve(ctx, scope, chosen.Slot, owner, revision, payload, ErrUnavailable)
}

func (s *Store) resolve(ctx context.Context, scope string, slot int, owner string, revision int64, payload []byte, failure error) (Publication, error) {
	var age int64
	// Exact identity and lease eligibility share one statement's committed view.
	err := s.db.NewRaw(`SELECT `+clockSQL(s.db)+`-heartbeat_ms FROM live_inventory_slots WHERE scope=? AND slot=? AND incarnation=?
 AND revision=? AND format_version=1 AND payload=? AND expires_ms>`+clockSQL(s.db)+`
 AND heartbeat_ms>`+clockSQL(s.db)+`-15000`, scope, slot, owner, revision, payload).Scan(ctx, &age)
	if err != nil {
		return Publication{}, failure
	}
	return Publication{Slot: slot, Incarnation: owner, Revision: revision, Age: time.Duration(max(0, age)) * time.Millisecond}, nil
}

func (s *Store) Expire(ctx context.Context, scope, owner string) error {
	if ctx == nil || !validScope(scope) || !validOwner(owner) {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, WorkBudget)
	defer cancel()
	_, err := s.db.ExecContext(ctx, "UPDATE live_inventory_slots SET expires_ms="+clockSQL(s.db)+" WHERE scope=? AND incarnation=?", scope, owner)
	if err != nil {
		return ErrUnavailable
	}
	return nil
}
