package aggregate_test

import (
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/aggregate"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// benchReductionObservations builds one reducer batch whose reduced view is
// large enough that the deterministic ordering pass dominates: every
// observation owns a distinct source scope and three component values, so the
// final measures list has 3*n entries and the sort's comparator runs
// O(n log n) times.
func benchReductionObservations(n int) []metering.Observation {
	keys := []metering.ComponentKey{
		{Direction: metering.DirectionInput, Component: metering.ComponentInputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID},
		{Direction: metering.DirectionOutput, Component: metering.ComponentOutputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID},
		{Direction: metering.DirectionInput, Component: metering.ComponentCacheReadInputToken, Unit: metering.UnitToken, SchemaID: metering.DefaultInclusionSchemaID},
	}
	out := make([]metering.Observation, 0, n)
	for i := range n {
		subject := blegSubject(fmt.Sprintf("b-bench-%d", i))
		obs := observation(
			fmt.Sprintf("bench-obs-%d", i),
			fmt.Sprintf("bench-stream-%d", i),
			uint64(i+1),
			metering.SemanticsDelta,
			metering.OriginProvider,
			metering.AcquisitionProviderResponse,
			subject,
		)
		for j, key := range keys {
			obs.Measures = append(obs.Measures, measure(key, fmt.Sprintf("%d", i+j+1)))
		}
		out = append(out, obs)
	}
	return out
}

// BenchmarkApplyObservations_distinctScopes reduces a batch of 512 distinct
// source scopes (1536 reduced measures). It guards the reducer's ordering pass
// against rebuilding scope/component identity keys inside the sort comparator.
func BenchmarkApplyObservations_distinctScopes(b *testing.B) {
	observations := benchReductionObservations(512)
	b.ReportAllocs()
	for b.Loop() {
		snapshot, err := aggregate.ApplyObservations(observations)
		if err != nil {
			b.Fatal(err)
		}
		if len(snapshot.Measures) != 3*len(observations) {
			b.Fatalf("reduced measures=%d want %d", len(snapshot.Measures), 3*len(observations))
		}
	}
}
