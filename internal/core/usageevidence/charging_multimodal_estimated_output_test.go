package usageevidence

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// An ingress observation with no present output measure is not itself an
// observed zero: the producer emits an explicit zero token measure only for an
// empty output plane, so a missing measure stays unavailable.
func TestDeriveLegUsage_EstimatedBackendIngressWithoutOutputMeasureStaysUnavailable(t *testing.T) {
	t.Parallel()
	input := int64(4)
	lu := DeriveLegUsage(LegUsageInput{
		Observations: []metering.Observation{
			legLocalObs(metering.BoundaryBackendEgress, &input),
			legLocalObs(metering.BoundaryBackendIngress, nil),
		},
	})
	if lu.Source != LegUsageSourceEstimated {
		t.Fatalf("Source = %q, want estimated (%+v)", lu.Source, lu)
	}
	if lu.InputUncached != legQ(4, true) {
		t.Fatalf("InputUncached = %+v, want present 4", lu.InputUncached)
	}
	if lu.OutputVisible != legQ(0, false) {
		t.Fatalf("OutputVisible = %+v, want unavailable, not synthesized zero", lu.OutputVisible)
	}
}

// A rejected, dimensioned, or non-text ingress measure is not evidence that
// the provider produced zero output tokens; the quantity stays unavailable
// rather than becoming an observed zero.
func TestDeriveLegUsage_EstimatedDoesNotSynthesizeZeroFromRejectedIngressMeasures(t *testing.T) {
	t.Parallel()
	input := int64(4)
	nonTokenUnit := legMeasure(metering.ComponentTextToken, metering.DirectionOutput, 5)
	nonTokenUnit.Key.Unit = metering.UnitByte
	cases := map[string]struct {
		measures []metering.Measure
	}{
		"dimensioned text token": {
			measures: []metering.Measure{legMeasure(metering.ComponentTextToken, metering.DirectionOutput, 5, metering.Dimension{Name: "modality", Value: "text"})},
		},
		"non-text component": {
			measures: []metering.Measure{legMeasure(metering.ComponentImage, metering.DirectionOutput, 1)},
		},
		"non-token unit": {
			measures: []metering.Measure{nonTokenUnit},
		},
		"negative text token": {
			measures: []metering.Measure{legMeasure(metering.ComponentTextToken, metering.DirectionOutput, -1)},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ingress := legLocalObs(metering.BoundaryBackendIngress, nil)
			ingress.Measures = tc.measures
			lu := DeriveLegUsage(LegUsageInput{Observations: []metering.Observation{
				legLocalObs(metering.BoundaryBackendEgress, &input),
				ingress,
			}})
			if lu.Source != LegUsageSourceEstimated {
				t.Fatalf("Source = %q, want estimated (%+v)", lu.Source, lu)
			}
			if lu.InputUncached != legQ(4, true) {
				t.Fatalf("InputUncached = %+v, want present 4", lu.InputUncached)
			}
			if lu.OutputVisible != legQ(0, false) {
				t.Fatalf("OutputVisible = %+v, want unavailable, not observed zero", lu.OutputVisible)
			}
		})
	}
}
