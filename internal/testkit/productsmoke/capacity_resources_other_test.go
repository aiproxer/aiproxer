//go:build productsmoke && !linux

package productsmoke

func capacityCPUSeconds(pid int) (float64, bool) {
	return 0, false
}

func sampleCapacityResources(pid int) (CapacityResourceSample, bool) {
	return CapacityResourceSample{}, false
}
