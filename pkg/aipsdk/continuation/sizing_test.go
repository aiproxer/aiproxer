package continuation_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func marshalItemBytes(items []aipapi.Item) int64 {
	var n int64
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil || int64(len(data)) > math.MaxInt64-n {
			return math.MaxInt64
		}
		n += int64(len(data))
	}
	return n
}

func marshalRecordBytes(record continuation.ContinuationRecord) int64 {
	data, err := json.Marshal(record)
	if err != nil {
		return math.MaxInt64
	}
	return max(int64(len(data)), record.MaterializedBytes)
}

func sizingItems(text string) []aipapi.Item {
	return []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, ID: "<id>", Status: aipapi.ItemStatusCompleted, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: text},
			{Kind: aipapi.ContentPartText, Text: ""},
			{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.test/?a&b", ImageMIME: "image/png"},
			{Kind: aipapi.ContentPartFileRef, FileData: "YWJj", FileName: "a.txt", FileMIME: "text/plain"},
			{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Type: "citation", Data: json.RawMessage(` {"x":"<&>"} `)}},
			{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "vendor:part", Data: json.RawMessage(` {"type":"vendor:part","x":"\u2028"} `)}},
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call", Name: "read", Arguments: string(` { "q": "<&>" } `)}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call", Name: "read", Output: text, Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}, CustomOutput: json.RawMessage(` null `)}},
		{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: text, Opaque: json.RawMessage(` {"x":1} `), Summary: json.RawMessage(`[]`), SummaryPresent: true}}},
		{Kind: aipapi.ItemKindCompaction, Compaction: &aipapi.CompactionItem{EncryptedContent: "opaque", Opaque: json.RawMessage(` [1,2] `)}},
		{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: "vendor", Type: "opaque", Data: json.RawMessage(` {"x":true} `)}},
		{Kind: aipapi.ItemKindItemReference, Reference: &aipapi.ItemReference{ID: "item"}},
		{},
	}
}

func TestContinuationSizingMatchesJSON(t *testing.T) {
	for _, text := range []string{"", "short", strings.Repeat("plain ascii ", 512), strings.Repeat("世界�", 512), strings.Repeat("\n\r\t\b\f\x00\x1f\"\\<&>\u2028\u2029世界�", 256)} {
		assertSizingOracle(t, sizingItems(text))
	}
	assertSizingOracle(t, nil)
	assertSizingOracle(t, []aipapi.Item{})
	// An invalid sibling must still fail even when the other fields are valid.
	items := sizingItems(strings.Repeat("x", 4096))
	items[0].Content[4].Annotation.Data = json.RawMessage(`{"unclosed":`)
	assertSizingOracle(t, items)
	items = sizingItems(strings.Repeat("x", 4096))
	items[1].ToolCall.Arguments = string(`{}` + `true`)
	assertSizingOracle(t, items)
	items = sizingItems(strings.Repeat("x", 4096))
	items[2].ToolResult.CustomOutput = json.RawMessage{0}
	assertSizingOracle(t, items)
	items = sizingItems(strings.Repeat("x", 4096))
	items[3].Reasoning.Reasoning.Opaque = json.RawMessage(`[`)
	assertSizingOracle(t, items)
}

func TestContinuationSizingEveryByteAndUnicodeSeparator(t *testing.T) {
	prefix := strings.Repeat("x", 1024)
	for _, suffix := range []string{"\u2028", "\u2029", "�", "世界"} {
		assertSizingOracle(t, []aipapi.Item{{Content: []aipapi.ContentPart{{Text: prefix + suffix}}}})
	}
	for i := range 256 {
		assertSizingOracle(t, []aipapi.Item{{Content: []aipapi.ContentPart{{Text: prefix + string(byte(i))}}}})
	}
}

func assertSizingOracle(t *testing.T, items []aipapi.Item) {
	t.Helper()
	wantItems := marshalItemBytes(items)
	if got := continuation.EstimateItemsBytes(items); got != wantItems {
		t.Fatalf("items: got %d, want %d", got, wantItems)
	}
	if got := marshalItemBytes(items); got != wantItems {
		t.Fatalf("item sizing mutated input: got %d bytes, want %d", got, wantItems)
	}
	for _, floor := range []int64{-1, 0, 1, 1 << 20, math.MaxInt64} {
		record := continuation.ContinuationRecord{InputItems: items, OutputItems: items, MaterializedBytes: floor, Scope: continuation.Scope{TenantID: "tenant", PrincipalID: "<principal>"}, NativeRefs: []continuation.NativeReference{{Opaque: []byte{1, 2, 3, 4}}}, ExpiresAt: time.Date(2026, 12, 6, 12, 30, 0, 123, time.UTC)}
		want := marshalRecordBytes(record)
		if got := continuation.RecordSize(record); got != want {
			t.Fatalf("record floor %d: got %d, want %d", floor, got, want)
		}
		if got := marshalItemBytes(items); got != wantItems {
			t.Fatalf("record sizing mutated input: got %d bytes, want %d", got, wantItems)
		}
	}
	// A time.Time marshaler error remains an error even if item text is large.
	record := continuation.ContinuationRecord{InputItems: items, ExpiresAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if got := continuation.RecordSize(record); got != math.MaxInt64 {
		t.Fatalf("invalid time: got %d", got)
	}
}

type unopenedSizingBlob struct{}

func (unopenedSizingBlob) Len() int64       { return 1 << 20 }
func (unopenedSizingBlob) SHA256() [32]byte { return [32]byte{} }
func (unopenedSizingBlob) Open() (io.ReadCloser, error) {
	panic("sizing must not open request-owned blob")
}

func TestContinuationSizingRejectsUnmaterializedBlobs(t *testing.T) {
	blob, err := aipapi.NewContentBlob(unopenedSizingBlob{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []aipapi.Item{
		{Content: []aipapi.ContentPart{{TextBlob: blob, Text: strings.Repeat("x", 4096)}}},
		{ToolResult: &aipapi.ToolResultItem{OutputBlob: blob, Output: strings.Repeat("x", 4096)}},
		{ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: blob}},
	} {
		assertSizingOracle(t, []aipapi.Item{item})
	}
}

func TestMemoryStoreSizingRejectsInvalidRecordWithoutConsumingReservation(t *testing.T) {
	ctx := t.Context()
	store := continuation.NewMemoryStore()
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	scope := continuation.Scope{PrincipalID: "principal"}
	id, err := store.Reserve(ctx, scope, continuation.StoragePolicy{})
	if err != nil {
		t.Fatal(err)
	}
	items := sizingItems(strings.Repeat("x", 4096))
	record := continuation.ContinuationRecord{ID: id, Scope: scope, Terminal: true, InputItems: items, MaterializedBytes: 1}
	items[0].Content[4].Annotation.Data = json.RawMessage(`{`)
	if err := store.PutTerminal(ctx, record); !errors.Is(err, continuation.ErrStorageLimitExceeded) {
		t.Fatalf("invalid raw JSON: %v", err)
	}
	if _, err := store.Get(ctx, scope, id); !errors.Is(err, continuation.ErrPreviousResponseNotFound) {
		t.Fatalf("invalid record visible: %v", err)
	}
	items[0].Content[4].Annotation.Data = json.RawMessage(`{}`)
	if err := store.PutTerminal(ctx, record); err != nil {
		t.Fatalf("corrected record: %v", err)
	}
}

func TestMemoryStoreSizingBoundary(t *testing.T) {
	for _, text := range []string{strings.Repeat("ascii", 1024), strings.Repeat("\n<&>世界\u2028", 512)} {
		for _, floor := range []int64{0, 1 << 20} {
			for _, delta := range []int64{-1, 0, 1} {
				t.Run(fmt.Sprintf("floor%d/delta%d/%q", floor, delta, text[:5]), func(t *testing.T) {
					ctx := t.Context()
					policy := continuation.StoragePolicy{TTL: time.Hour}
					record := continuation.ContinuationRecord{Scope: continuation.Scope{PrincipalID: "principal"}, InputItems: sizingItems(text), Terminal: true, Policy: policy, MaterializedBytes: floor}
					// Reservation-generated IDs have fixed length, so a fresh reservation does not change this oracle.
					id, err := continuation.NewResponseID(ctx)
					if err != nil {
						t.Fatal(err)
					}
					record.ID = id
					limit := marshalRecordBytes(continuation.CloneRecord(record)) + delta
					store := continuation.NewMemoryStoreWithLimits(continuation.StorageLimits{MaxRecordBytes: limit, MaxBytes: limit})
					t.Cleanup(func() {
						if err := store.Close(); err != nil {
							t.Error(err)
						}
					})
					record.ID, err = store.Reserve(ctx, record.Scope, policy)
					if err != nil {
						t.Fatal(err)
					}
					err = store.PutTerminal(ctx, record)
					if delta < 0 {
						if !errors.Is(err, continuation.ErrStorageLimitExceeded) {
							t.Fatalf("over limit: %v", err)
						}
						if _, err := store.Get(ctx, record.Scope, record.ID); !errors.Is(err, continuation.ErrPreviousResponseNotFound) {
							t.Fatalf("rejected record visible: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					got, err := store.Get(ctx, record.Scope, record.ID)
					if err != nil {
						t.Fatal(err)
					}
					if got.InputItems[0].Content[0].Text != text {
						t.Fatal("stored text changed")
					}
					// A second admissible record exceeds the aggregate byte budget.
					record.ID, err = store.Reserve(ctx, record.Scope, policy)
					if err != nil {
						t.Fatal(err)
					}
					if err := store.PutTerminal(ctx, record); !errors.Is(err, continuation.ErrStorageLimitExceeded) {
						t.Fatalf("aggregate over limit: %v", err)
					}
				})
			}
		}
	}
}

func toolCallItem(callID, name string, args []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(args)}
}
