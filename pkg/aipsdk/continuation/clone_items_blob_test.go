package continuation_test

import (
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type cloneBlobSource string

func (s cloneBlobSource) Len() int64       { return int64(len(s)) }
func (s cloneBlobSource) SHA256() [32]byte { return [32]byte{} }
func (s cloneBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

// TestCloneItemsPreservesSpillBackedItems pins that a blob-backed item survives
// the store-boundary deep copy. CloneItems marshals through encoding/json, and
// ContentBlob.MarshalJSON deliberately fails for a spill handle, so the clone
// silently returned no items at all and dropped the whole turn's history.
func TestCloneItemsPreservesSpillBackedItems(t *testing.T) {
	t.Parallel()

	blob, err := aipapi.NewContentBlob(cloneBlobSource("spilled payload"))
	if err != nil {
		t.Fatalf("NewContentBlob: %v", err)
	}
	in := []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "inline", Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline payload"}},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "spilled", Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		},
	}

	got := continuation.CloneItems(in)
	if len(got) != len(in) {
		t.Fatalf("CloneItems dropped items: got %d, want %d", len(got), len(in))
	}
	for i := range in {
		if got[i].ID != in[i].ID {
			t.Errorf("item %d ID = %q, want %q", i, got[i].ID, in[i].ID)
		}
	}
	if got[1].Content[0].TextBlob == nil {
		t.Fatal("CloneItems lost the spill handle instead of sharing the immutable blob")
	}
	if got[1].Content[0].TextBlob != blob {
		t.Errorf("CloneItems replaced the immutable blob handle; want the same shared handle")
	}
}

// TestCloneRecordPreservesSpillBackedItems covers the record-level caller: a
// dropped item set would persist a parent whose history is shorter than the
// turn it recorded, which silently rewrites conversation history.
func TestCloneRecordPreservesSpillBackedItems(t *testing.T) {
	t.Parallel()

	blob, err := aipapi.NewContentBlob(cloneBlobSource("spilled output"))
	if err != nil {
		t.Fatalf("NewContentBlob: %v", err)
	}
	rec := continuation.ContinuationRecord{
		InputItems: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		}},
		OutputItems: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline output"}},
		}},
	}

	got := continuation.CloneRecord(rec)
	if len(got.InputItems) != 1 {
		t.Fatalf("CloneRecord dropped input items: got %d, want 1", len(got.InputItems))
	}
	if len(got.OutputItems) != 1 {
		t.Fatalf("CloneRecord dropped output items: got %d, want 1", len(got.OutputItems))
	}
	if got.InputItems[0].Content[0].TextBlob == nil {
		t.Fatal("CloneRecord lost the spill handle")
	}
}
