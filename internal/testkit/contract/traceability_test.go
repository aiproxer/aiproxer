package contract

import "testing"

func TestReleaseCriticalFeaturesHaveNonMatrixOwners(t *testing.T) {
	if err := ValidateFeatureOwnership(); err != nil {
		t.Fatal(err)
	}
}
