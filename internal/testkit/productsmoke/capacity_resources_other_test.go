//go:build productsmoke && !linux

package productsmoke

import "github.com/aiproxer/aiproxer/internal/testkit/capacity"

func capacityCPUSeconds(pid int) (float64, bool) {
	return 0, false
}

func sampleCapacityResources(pid int) (capacity.CapacityResourceSample, bool) {
	return capacity.CapacityResourceSample{}, false
}
