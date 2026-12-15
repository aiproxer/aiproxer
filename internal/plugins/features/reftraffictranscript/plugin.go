package reftraffictranscript

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

const defaultOrder = 30

// Retention bounds for the reference transcript sinks. These sinks copy
// full bodies per observation and are wired into production observers, so
// unbounded retention grows memory at traffic rate for the generation
// lifetime. Retention keeps the newest rows within a block-trimmed ring
// bounded by both row count and copied-body bytes; a non-positive limit
// selects the default.
const (
	maxRetainedRows         = 1024
	transcriptTrimBlock     = 256
	defaultMaxRetainedBytes = 32 << 20
)

// boundedRing is a newest-retained slice bounded by row count and, when
// sizeOf is set, by total retained bytes. Count overflow trims in blocks
// so steady-state appends stay amortized; a single row larger than the
// byte budget is dropped instead of retained.
type boundedRing[T any] struct {
	rows          []T
	retainedBytes int
	maxRows       int
	maxBytes      int
	sizeOf        func(T) int
}

func newBoundedRing[T any](maxRows, maxBytes int, sizeOf func(T) int) boundedRing[T] {
	return boundedRing[T]{
		maxRows:  resolveMaxRows(maxRows),
		maxBytes: resolveMaxBytes(maxBytes),
		sizeOf:   sizeOf,
	}
}

func resolveMaxRows(maxRows int) int {
	if maxRows <= 0 {
		return maxRetainedRows
	}
	return maxRows
}

func resolveMaxBytes(maxBytes int) int {
	if maxBytes <= 0 {
		return defaultMaxRetainedBytes
	}
	return maxBytes
}

func (r *boundedRing[T]) append(v T) {
	size := 0
	if r.sizeOf != nil {
		size = r.sizeOf(v)
		if limit := resolveMaxBytes(r.maxBytes); size > limit {
			return
		}
	}
	r.rows = append(r.rows, v)
	r.retainedBytes += size
	r.trim()
}

func (r *boundedRing[T]) trim() {
	limit := resolveMaxRows(r.maxRows)
	drop := 0
	if len(r.rows) > limit+transcriptTrimBlock {
		drop = len(r.rows) - limit
	}
	if r.sizeOf != nil {
		for i := range drop {
			r.retainedBytes -= r.sizeOf(r.rows[i])
		}
		byteLimit := resolveMaxBytes(r.maxBytes)
		for drop < len(r.rows) && r.retainedBytes > byteLimit {
			r.retainedBytes -= r.sizeOf(r.rows[drop])
			drop++
		}
	}
	if drop == 0 {
		return
	}
	copy(r.rows, r.rows[drop:])
	clear(r.rows[len(r.rows)-drop:])
	r.rows = r.rows[:len(r.rows)-drop]
}

func (r *boundedRing[T]) snapshot() []T {
	return slices.Clone(r.rows)
}

// Transcript records structured observations (redacted path) for tests and diagnostics.
type Transcript struct {
	mu   sync.Mutex
	ring boundedRing[Row]
}

// NewTranscriptWithLimits returns a transcript retaining at most maxRows
// rows and maxBytes of copied bodies; non-positive limits use defaults.
func NewTranscriptWithLimits(maxRows, maxBytes int) *Transcript {
	return &Transcript{ring: newBoundedRing(maxRows, maxBytes, func(r Row) int { return len(r.Body) })}
}

// RowsSnapshot returns a copy of the retained rows.
func (t *Transcript) RowsSnapshot() []Row {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ring.snapshot()
}

// Row is one observed sample after redaction.
type Row struct {
	Leg         traffic.Leg
	Body        []byte
	At          time.Time
	Trace       string
	Redact      bool
	AttemptSeq  int
	BLegID      string
	BackendID   string
	FrontendID  string
	SessionID   string
	PrincipalID string
}

// NewTranscript returns an empty transcript buffer.
func NewTranscript() *Transcript { return &Transcript{} }

func (t *Transcript) OnObservation(_ context.Context, ev traffic.Observation) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ring.append(Row{
		Leg:         ev.Leg,
		Body:        append([]byte(nil), ev.Body...),
		At:          ev.RecordedAt,
		Trace:       ev.TraceID,
		Redact:      true,
		AttemptSeq:  ev.AttemptSeq,
		BLegID:      ev.BLegID,
		BackendID:   ev.BackendID,
		FrontendID:  ev.FrontendID,
		SessionID:   ev.SessionID,
		PrincipalID: ev.PrincipalID,
	})
	return nil
}

// RawLog records privileged verbatim payloads (unredacted).
type RawLog struct {
	mu   sync.Mutex
	ring boundedRing[RawRow]
}

// NewRawLogWithLimits returns a raw log retaining at most maxRows rows and
// maxBytes of copied payloads; non-positive limits use defaults.
func NewRawLogWithLimits(maxRows, maxBytes int) *RawLog {
	return &RawLog{ring: newBoundedRing(maxRows, maxBytes, func(r RawRow) int { return len(r.Bytes) })}
}

// RowsSnapshot returns a copy of the retained rows.
func (r *RawLog) RowsSnapshot() []RawRow {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ring.snapshot()
}

// RawRow is a raw capture line.
type RawRow struct {
	Leg   traffic.Leg
	Bytes []byte
	Meta  traffic.CaptureMeta
}

// NewRawLog returns a raw capture sink.
func NewRawLog() *RawLog { return &RawLog{} }

func (r *RawLog) WriteRaw(_ context.Context, leg traffic.Leg, meta traffic.CaptureMeta, payload []byte) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := meta
	r.ring.append(RawRow{
		Leg:   leg,
		Bytes: append([]byte(nil), payload...),
		Meta:  m,
	})
	return nil
}

type subRedactor struct {
	id   string
	subs []string
}

// NewPatternRedactor removes configured substrings on the observation path.
func NewPatternRedactor(cfg Config) traffic.Redactor {
	return subRedactor{
		id:   ID + "-redact",
		subs: append([]string(nil), cfg.RedactSubstrings...),
	}
}

func (r subRedactor) ID() string { return r.id }

func (r subRedactor) Redact(_ context.Context, _ traffic.Leg, _ traffic.CaptureMeta, body []byte) ([]byte, error) {
	out := body
	for _, s := range r.subs {
		if s == "" {
			continue
		}
		out = bytes.ReplaceAll(out, []byte(s), []byte("[redacted]"))
	}
	return out, nil
}

// Priority for stable redactor ordering in traffic.MaterializeSortedRedactors.
func (r subRedactor) Priority() int { return defaultOrder }

// BundleForTest builds a [traffic.PortBundle] for unit tests: fresh [Transcript], [PatternRedactor], and [RawLog].
func BundleForTest(cfg Config) (traffic.PortBundle, *Transcript, *RawLog) {
	obs := NewTranscript()
	raw := NewRawLog()
	return traffic.PortBundle{
		Obs: obs,
		Red: []traffic.Redactor{NewPatternRedactor(cfg)},
		Raw: raw,
	}, obs, raw
}
