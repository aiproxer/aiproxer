// Authoritative replacement preserves unrelated components and prior money.

package aggregate_test

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/metering/aggregate"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// Phase 3.1 RED aggregate/correction contracts (requirements 6.4–6.9, 13.1;
// design Corrections, D7, D17). Production graph validation and replacement
// semantics land in tasks 3.2/3.4.

func TestAuthoritativeReplacement_PreservesUnrelatedComponents(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-repl", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 10, Present: true},
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 5, Present: true},
	}, nil)
	repl := phase3AggFact("repl", "stream-repl", 2, metering.FactKindAuthoritativeReplacement, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 7, Present: true},
	}, []string{"base"})

	snap, err := aggregate.Apply([]metering.Fact{base, repl})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Quantities[metering.ComponentOutputToken] != 7 {
		t.Fatalf("replacement output=%d want 7; quantities=%v", snap.Quantities[metering.ComponentOutputToken], snap.Quantities)
	}
	if got := snap.Quantities[metering.ComponentInputToken]; got != 10 {
		t.Fatalf("authoritative replacement erased unrelated input_token=%d want 10 (design Corrections; task 3.4)", got)
	}
}

func TestCorrection_AppliesSignedDeltaDeterministically(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-corr", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 10, Present: true},
	}, nil)
	corr := phase3AggFact("corr", "stream-corr", 2, metering.FactKindCorrection, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: -3, Present: true},
	}, []string{"base"})

	snap, err := aggregate.Apply([]metering.Fact{base, corr})
	if err != nil {
		t.Fatalf("signed correction aggregate: %v (req 6.4, 6.8)", err)
	}
	if snap.Quantities[metering.ComponentOutputToken] != 7 {
		t.Fatalf("output=%d want 7 after signed correction; quantities=%v", snap.Quantities[metering.ComponentOutputToken], snap.Quantities)
	}
	if _, ok := snap.Superseded["base"]; !ok {
		t.Fatal("correction must mark superseded target (req 6.5)")
	}
	// Restart replay equality.
	again, err := aggregate.Apply([]metering.Fact{corr, base})
	if err != nil {
		t.Fatal(err)
	}
	if again.Quantities[metering.ComponentOutputToken] != snap.Quantities[metering.ComponentOutputToken] {
		t.Fatalf("restart aggregate mismatch %v vs %v (req 6.8)", again.Quantities, snap.Quantities)
	}
}

func TestCumulative_ReplacesOnlyPresentComponents(t *testing.T) {
	t.Parallel()
	d1 := phase3AggFact("d1", "stream-cum", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 3, Present: true},
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 4, Present: true},
	}, nil)
	cum := phase3AggFact("c1", "stream-cum", 2, metering.FactKindCumulative, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 9, Present: true},
	}, nil)

	snap, err := aggregate.Apply([]metering.Fact{d1, cum})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Quantities[metering.ComponentOutputToken] != 9 {
		t.Fatalf("cumulative output=%d want 9", snap.Quantities[metering.ComponentOutputToken])
	}
	if got := snap.Quantities[metering.ComponentInputToken]; got != 3 {
		t.Fatalf("cumulative erased unrelated input_token=%d want 3 (design Corrections)", got)
	}
}

func TestHistoryImmutable_CorrectionDoesNotMutatePriorFactBody(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-imm", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 2, Present: true},
	}, nil)
	corr := phase3AggFact("corr", "stream-imm", 2, metering.FactKindCorrection, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 1, Present: true},
	}, []string{"base"})
	facts := []metering.Fact{base, corr}
	if _, err := aggregate.Apply(facts); err != nil {
		t.Fatal(err)
	}
	if facts[0].Quantities[0].Value != 2 {
		t.Fatalf("aggregate mutated prior fact body to %d (req 6.9)", facts[0].Quantities[0].Value)
	}
}

func phase3AggFact(id, stream string, seq int64, kind metering.FactKind, qs []metering.Quantity, supersedes []string) metering.Fact {
	return metering.Fact{
		FactID:      id,
		StreamID:    stream,
		Sequence:    seq,
		Kind:        kind,
		Perspective: metering.PerspectiveOperator,
		Boundary:    metering.BoundaryBackendEgress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Source:      metering.SourceObserved,
		Authority:   metering.AuthorityAuthoritative,
		Presence:    metering.PresencePresent,
		Quantities:  qs,
		Supersedes:  supersedes,
		RecordedAt:  time.Unix(1, 0).UTC(),
	}
}

func TestAuthoritativeReplacement_PreservesPriorMoneyWhenAbsent(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-money", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 5, Present: true},
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 2, Present: true},
	}, nil)
	base.Money = &metering.MoneyObservation{
		NanoUnits: 100, Currency: "USD", Present: true, Source: metering.SourceObserved,
	}
	repl := phase3AggFact("repl", "stream-money", 2, metering.FactKindAuthoritativeReplacement, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 9, Present: true},
	}, []string{"base"})

	snap, err := aggregate.Apply([]metering.Fact{base, repl})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Quantities[metering.ComponentOutputToken] != 9 {
		t.Fatalf("output=%d want 9", snap.Quantities[metering.ComponentOutputToken])
	}
	if snap.Quantities[metering.ComponentInputToken] != 5 {
		t.Fatalf("input erased=%d", snap.Quantities[metering.ComponentInputToken])
	}
	if !snap.MoneyPresent || snap.MoneyNano != 100 || snap.MoneyCurrency != "USD" {
		t.Fatalf("nil/absent Money on authoritative replacement erased prior money: present=%v nano=%d cur=%q",
			snap.MoneyPresent, snap.MoneyNano, snap.MoneyCurrency)
	}
}

func TestAuthoritativeReplacement_ExplicitZeroMoneyReplaces(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-zero", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 2, Present: true},
	}, nil)
	base.Money = &metering.MoneyObservation{
		NanoUnits: 50, Currency: "USD", Present: true, Source: metering.SourceObserved,
	}
	repl := phase3AggFact("repl", "stream-zero", 2, metering.FactKindAuthoritativeReplacement, []metering.Quantity{
		{Component: metering.ComponentOutputToken, Unit: metering.UnitToken, Value: 2, Present: true},
	}, []string{"base"})
	repl.Money = &metering.MoneyObservation{
		NanoUnits: 0, Currency: "USD", Present: true, Source: metering.SourceObserved,
	}

	snap, err := aggregate.Apply([]metering.Fact{base, repl})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.MoneyPresent || snap.MoneyNano != 0 || snap.MoneyCurrency != "USD" {
		t.Fatalf("explicit zero Present money: present=%v nano=%d cur=%q",
			snap.MoneyPresent, snap.MoneyNano, snap.MoneyCurrency)
	}
}

func TestAuthoritativeReplacement_MoneyPreserveIsOrderIndependent(t *testing.T) {
	t.Parallel()
	base := phase3AggFact("base", "stream-ord", 1, metering.FactKindDelta, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 1, Present: true},
	}, nil)
	base.Money = &metering.MoneyObservation{
		NanoUnits: 7, Currency: "USD", Present: true, Source: metering.SourceObserved,
	}
	repl := phase3AggFact("repl", "stream-ord", 2, metering.FactKindAuthoritativeReplacement, []metering.Quantity{
		{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 3, Present: true},
	}, []string{"base"})
	a, err := aggregate.Apply([]metering.Fact{base, repl})
	if err != nil {
		t.Fatal(err)
	}
	b, err := aggregate.Apply([]metering.Fact{repl, base})
	if err != nil {
		t.Fatal(err)
	}
	if a.MoneyPresent != b.MoneyPresent || a.MoneyNano != b.MoneyNano || a.MoneyCurrency != b.MoneyCurrency {
		t.Fatalf("order-dependent money: %#v vs %#v", a, b)
	}
	if !a.MoneyPresent || a.MoneyNano != 7 {
		t.Fatalf("money=%v nano=%d", a.MoneyPresent, a.MoneyNano)
	}
}
