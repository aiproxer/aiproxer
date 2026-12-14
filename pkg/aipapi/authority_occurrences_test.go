package aipapi

import (
	"reflect"
	"testing"
)

func TestAuthorityOccurrences_ItemInstructionEnvelope(t *testing.T) {
	t.Parallel()
	call := Call{
		Instructions: []Message{{Role: RoleDeveloper, Parts: []Part{TextPart("directive")}}},
		Items: []Item{
			{Kind: ItemKindMessage, ID: "s", Role: RoleSystem},
			{Kind: ItemKindMessage, ID: "u", Role: RoleUser},
		},
	}
	want := []AuthorityOccurrence{
		{Position: AuthorityPosition{Region: AuthorityInstructions, Index: 0}, Role: RoleDeveloper, Kind: ItemKindMessage},
		{Position: AuthorityPosition{Region: AuthorityItems, Index: 0}, Role: RoleSystem, Kind: ItemKindMessage},
		{Position: AuthorityPosition{Region: AuthorityItems, Index: 1}, Role: RoleUser, Kind: ItemKindMessage},
	}
	if got := AuthorityOccurrences(call); !reflect.DeepEqual(got, want) {
		t.Fatalf("instruction correspondence = %#v, want %#v", got, want)
	}
}

// AuthorityOccurrencesValid must agree with the length-only use of
// AuthorityOccurrences on an items-only call: it is valid exactly when that
// call yields one occurrence per item. The want column anchors each fixture
// independently of that equivalence.
func TestAuthorityOccurrencesValidMatchesOccurrenceLength(t *testing.T) {
	t.Parallel()
	mkGroup := func(origin MessageOrigin) []Item {
		name := "speaker"
		items := []Item{
			{Kind: ItemKindMessage, Role: RoleUser},
			{Kind: ItemKindMessage, Role: RoleUser},
		}
		SetMessageEnvelopes(items, Message{
			Role: RoleUser, Name: &name, Metadata: map[string]string{"k": "v"},
			Parts: []Part{TextPart("x")},
		}, origin)
		return items
	}
	mkSingle := func(origin MessageOrigin) []Item {
		items := []Item{{Kind: ItemKindMessage, Role: RoleUser}}
		SetMessageEnvelopes(items, Message{Role: RoleUser, Parts: []Part{TextPart("x")}}, origin)
		return items
	}

	incomplete := mkGroup(MessageOriginMessages)[:1]
	inconsistentMetadata := mkGroup(MessageOriginMessages)
	inconsistentMetadata[1].MessageEnvelope.Metadata["k"] = "other"
	inconsistentName := mkGroup(MessageOriginMessages)
	*inconsistentName[1].MessageEnvelope.Name = "other"
	countMismatch := mkGroup(MessageOriginMessages)
	countMismatch[1].MessageEnvelope.Count = 3
	overLimit := make([]Item, MaxItems+1)
	for i := range overLimit {
		overLimit[i] = Item{Kind: ItemKindMessage, Role: RoleUser}
	}

	cases := []struct {
		name  string
		items []Item
		want  bool
	}{
		{"valid group", mkGroup(MessageOriginMessages), true},
		{"valid instructions-origin group", mkGroup(MessageOriginInstructions), true},
		{"valid items without envelopes", []Item{
			{Kind: ItemKindMessage, Role: RoleUser},
			{Kind: ItemKindMessage, Role: RoleAssistant},
		}, true},
		{"empty", nil, true},
		{"incomplete group", incomplete, false},
		{"inconsistent metadata", inconsistentMetadata, false},
		{"inconsistent name", inconsistentName, false},
		{"count mismatch", countMismatch, false},
		{"instructions group after messages group", append(mkSingle(MessageOriginMessages), mkSingle(MessageOriginInstructions)...), false},
		{"instructions group before messages group", append(mkSingle(MessageOriginInstructions), mkSingle(MessageOriginMessages)...), true},
		{"plain items over MaxItems", overLimit, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := AuthorityOccurrencesValid(tc.items); got != tc.want {
				t.Fatalf("AuthorityOccurrencesValid = %v, want %v", got, tc.want)
			}
			if len(AuthorityOccurrences(Call{Items: tc.items})) == len(tc.items) != tc.want {
				t.Fatalf("AuthorityOccurrences length equivalence = %v, want %v", len(AuthorityOccurrences(Call{Items: tc.items})) == len(tc.items), tc.want)
			}
		})
	}
}

// AuthorityOccurrencesValid exists to avoid allocating the occurrence slice;
// pin the valid path at zero allocations so it cannot silently regress to
// building (and discarding) the occurrences it only counts.
//
//nolint:paralleltest // AllocsPerRun forbids parallel tests.
func TestAuthorityOccurrencesValidAllocBudget(t *testing.T) {
	name := "speaker"
	items := []Item{
		{Kind: ItemKindMessage, Role: RoleUser},
		{Kind: ItemKindMessage, Role: RoleUser},
	}
	SetMessageEnvelopes(items, Message{
		Role: RoleUser, Name: &name, Metadata: map[string]string{"k": "v"},
		Parts: []Part{TextPart("x")},
	}, MessageOriginMessages)
	allocs := testing.AllocsPerRun(5, func() {
		if !AuthorityOccurrencesValid(items) {
			t.Fatalf("valid group rejected")
		}
	})
	if allocs != 0 {
		t.Fatalf("allocs per run=%g, want 0", allocs)
	}
}
