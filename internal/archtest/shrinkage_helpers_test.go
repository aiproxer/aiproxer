package archtest

import "testing"

func pathOverlayByName(t *testing.T, root, name string) OverlayMeasurement {
	t.Helper()
	overlays, err := measurePathMarkerOverlays(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range overlays {
		if o.Name == name {
			return o
		}
	}
	names := make([]string, 0, len(overlays))
	for _, o := range overlays {
		names = append(names, o.Name)
	}
	t.Fatalf("path overlay %q not found (have %v)", name, names)
	return OverlayMeasurement{}
}

func growthSpec(t *testing.T, name string) growthOverlaySpec {
	t.Helper()
	for _, spec := range growthOverlaySpecs {
		if spec.name == name {
			return spec
		}
	}
	t.Fatalf("growth overlay %q not found", name)
	return growthOverlaySpec{}
}

func measuredGrowthOverlay(t *testing.T, root, name string, exclude map[string]struct{}) OverlayMeasurement {
	t.Helper()
	overlay, err := measureGrowthOverlay(root, exclude, growthSpec(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return overlay
}

func overlayByName(t *testing.T, m ShrinkageMeasurement, name string) OverlayMeasurement {
	t.Helper()
	for _, o := range m.Overlays {
		if o.Name == name {
			return o
		}
	}
	t.Fatalf("overlay %q not found", name)
	return OverlayMeasurement{}
}

// claimedFilesExcept returns every measured overlay file except the named
// overlay, plus every full growth allowlist except that overlay. Full allowlists
// are checked so a missing or reduced file cannot hide an overlap.
func claimedFilesExcept(m ShrinkageMeasurement, skip string) map[string]string {
	claimed := make(map[string]string)
	for _, o := range m.Overlays {
		if o.Name == skip {
			continue
		}
		for _, f := range o.Files {
			claimed[f] = o.Name
		}
	}
	for _, spec := range growthOverlaySpecs {
		if spec.name == skip {
			continue
		}
		for _, f := range spec.files {
			claimed[f.path] = spec.name + " allowlist"
		}
	}
	return claimed
}
