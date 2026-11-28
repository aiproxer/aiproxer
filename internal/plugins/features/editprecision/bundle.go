package editprecision

import (
	"fmt"

	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

// FeatureBundle constructs the opt-in feature bundle from a configuration: it
// contributes exactly one fail-open [AttemptTransform] on
// [aipfeature.PlaneAttemptTransforms] and nothing else.
//
// Enablement is the outer plugins.features[].enabled row, which the composition
// root checks before it calls this constructor, so a disabled feature builds
// nothing. A [Config] this constructor cannot validate is refused here, because
// the bundle is reachable from Go callers that never ran [DecodeConfig].
func FeatureBundle(cfg Config) (aipfeature.FeatureBundle, error) {
	transform, err := NewAttemptTransform(cfg)
	if err != nil {
		return aipfeature.FeatureBundle{}, err
	}
	cs := aipfeature.NewContributionSet()
	if err := aipfeature.Contribute(cs, aipfeature.PlaneAttemptTransforms, ID,
		[]request.AttemptTransform{transform}); err != nil {
		return aipfeature.FeatureBundle{}, fmt.Errorf("%s: %w", ID, err)
	}
	bundle := aipfeature.BundleFromPlanes(cs.Freeze(), nil)
	if err := bundle.Validate(); err != nil {
		return aipfeature.FeatureBundle{}, fmt.Errorf("%s: %w", ID, err)
	}
	return bundle, nil
}
