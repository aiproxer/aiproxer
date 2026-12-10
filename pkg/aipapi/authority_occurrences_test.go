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
