package reftraffictranscript

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

// The sinks copy full bodies per observation; retention must stay bounded
// while keeping the newest rows.
func TestTranscriptSinksBoundRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const observations = 3000
	bound := maxRetainedRows + transcriptTrimBlock

	transcript := NewTranscript()
	for i := range observations {
		if err := transcript.OnObservation(ctx, traffic.Observation{
			TraceID: fmt.Sprintf("trace-%d", i), Body: []byte("x"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows := transcript.RowsSnapshot()
	if len(rows) > bound {
		t.Fatalf("transcript rows = %d, want <= %d", len(rows), bound)
	}
	last := rows[len(rows)-1]
	if last.Trace != fmt.Sprintf("trace-%d", observations-1) {
		t.Fatalf("newest transcript row = %q, want trace-%d", last.Trace, observations-1)
	}
	firstIdx, err := strconv.Atoi(rows[0].Trace[len("trace-"):])
	if err != nil {
		t.Fatal(err)
	}
	if firstIdx != observations-len(rows) {
		t.Fatalf("oldest retained row index = %d, want contiguous newest tail %d", firstIdx, observations-len(rows))
	}
	// A snapshot is detached from later appends and trims.
	snapshotLen := len(rows)
	if err := transcript.OnObservation(ctx, traffic.Observation{TraceID: "trace-extra", Body: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if len(rows) != snapshotLen {
		t.Fatalf("snapshot rows = %d after later append, want detached %d", len(rows), snapshotLen)
	}

	raw := NewRawLog()
	var newestRaw byte
	for i := range observations {
		newestRaw = byte(i % 256)
		if err := raw.WriteRaw(ctx, traffic.LegCTP, traffic.CaptureMeta{}, []byte{newestRaw}); err != nil {
			t.Fatal(err)
		}
	}
	rawRows := raw.RowsSnapshot()
	if len(rawRows) > bound {
		t.Fatalf("raw rows = %d, want <= %d", len(rawRows), bound)
	}
	if got := rawRows[len(rawRows)-1].Bytes[0]; got != newestRaw {
		t.Fatalf("newest raw row byte = %d, want %d", got, newestRaw)
	}

	ledger := NewUsageLedger()
	for i := range observations {
		if err := ledger.OnUsage(ctx, usage.Event{TraceID: fmt.Sprintf("trace-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	events := ledger.EventsSnapshot()
	if len(events) > bound {
		t.Fatalf("usage events = %d, want <= %d", len(events), bound)
	}
	if events[len(events)-1].TraceID != fmt.Sprintf("trace-%d", observations-1) {
		t.Fatalf("newest usage event = %q, want trace-%d", events[len(events)-1].TraceID, observations-1)
	}
}

// Retained copied-body bytes are bounded too: count-only caps would still
// retain gigabytes of large bodies. A single body over the byte budget is
// dropped rather than retained.
func TestTranscriptSinksBoundRetainedBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	body := bytes.Repeat([]byte("x"), 60)

	transcript := NewTranscriptWithLimits(1024, 100)
	for i := range 10 {
		if err := transcript.OnObservation(ctx, traffic.Observation{
			TraceID: fmt.Sprintf("trace-%d", i), Body: body,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows := transcript.RowsSnapshot()
	if len(rows) != 1 || rows[0].Trace != "trace-9" {
		t.Fatalf("transcript rows after byte trim = %d (%q), want only newest trace-9", len(rows), rows[0].Trace)
	}
	oversized := bytes.Repeat([]byte("y"), 200)
	if err := transcript.OnObservation(ctx, traffic.Observation{TraceID: "trace-big", Body: oversized}); err != nil {
		t.Fatal(err)
	}
	if got := transcript.RowsSnapshot(); len(got) != 1 || got[0].Trace != "trace-9" {
		t.Fatalf("oversized body must be dropped, rows = %d", len(got))
	}

	raw := NewRawLogWithLimits(1024, 100)
	for i := range 3 {
		payload := bytes.Repeat([]byte{byte('a' + i)}, 60)
		if err := raw.WriteRaw(ctx, traffic.LegCTP, traffic.CaptureMeta{}, payload); err != nil {
			t.Fatal(err)
		}
	}
	rawRows := raw.RowsSnapshot()
	if len(rawRows) != 1 || rawRows[0].Bytes[0] != 'c' {
		t.Fatalf("raw rows after byte trim = %d, want only newest payload", len(rawRows))
	}
}
