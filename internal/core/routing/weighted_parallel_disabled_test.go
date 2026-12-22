package routing

import "testing"

type fixedRollRng int

func (r fixedRollRng) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r) % n
}

func TestDisableThinkerCycleExpandsEmbeddedParallelBranch(t *testing.T) {
	t.Parallel()
	sel, err := Parse("[thinker]a:m1^b:m2!c:m3")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := ExpandFailoverGroups(sel, PlanOptions{
		DisableThinkerCycle: true,
		Rand:                fixedRollRng(1),
		Session:             &SessionRoutingState{FirstRequestConsumed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Candidates) != 2 {
		t.Fatalf("groups = %#v, want one parallel group with both legs", groups)
	}
	for i, want := range []string{"b:m2", "c:m3"} {
		got := groups[0].Candidates[i]
		if got.Key != want || !got.IsParallel || got.Primary.Backend+":"+got.Primary.Model != want {
			t.Fatalf("candidate %d = %#v, want parallel leg %s", i, got, want)
		}
	}
	if groups[0].NextThinkerCycle != nil {
		t.Fatalf("disabled thinker cycle returned cycle state: %#v", groups[0].NextThinkerCycle)
	}
}

func TestDisableThinkerCycleExcludesParallelBranchWithIneligibleLegs(t *testing.T) {
	t.Parallel()
	sel, err := Parse("[thinker]a:m1^b:m2!c:m3")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := ExpandFailoverGroups(sel, PlanOptions{
		DisableThinkerCycle: true,
		Excluded:            map[string]struct{}{"b:m2": {}, "c:m3": {}},
		Rand:                fixedRollRng(1),
		Session:             &SessionRoutingState{FirstRequestConsumed: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || len(groups[0].Candidates) != 1 || groups[0].Candidates[0].Key != "a:m1" {
		t.Fatalf("groups = %#v, want thinker branch a:m1 when every parallel leg is excluded", groups)
	}
}
