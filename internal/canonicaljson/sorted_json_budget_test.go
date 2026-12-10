package canonicaljson

import "testing"

func TestTransientDuplicateDoesNotChangeDeferredBudget(t *testing.T) {
	plan := sortedJSONPlan{}
	set := sortedJSONSet{
		keys: []byte("aa"),
		members: []sortedJSONMember{
			{keyOff: 0, keyLen: 1, valOff: 1, set: sortedJSONMemberScalar},
			{keyOff: 1, keyLen: 1, valOff: 2, set: sortedJSONMemberScalar},
		},
	}
	plan.dedupe(&set, false)
	if plan.objectBudget != 0 || plan.objectKeyBytes != 0 {
		t.Fatalf("transient dedupe changed deferred budget: %d/%d", plan.objectBudget, plan.objectKeyBytes)
	}
	if len(set.members) != 1 || set.members[0].valOff != 2 {
		t.Fatal("last duplicate did not win")
	}
}
