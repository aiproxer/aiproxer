// Package knownfields checks frontend request field coverage.
package knownfields

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

type Class string

const (
	Mapped     Class = "mapped"
	Forwarded  Class = "forwarded"
	Translated Class = "translated"
	Degraded   Class = "degraded"
	Refused    Class = "refused"
)

type Classification struct {
	Class        Class
	PendingIssue int
}

type Catalog map[string]Classification

type Observation struct {
	Got, Want any
}

// CheckInventory checks that each recognized production key has a classification or linked gap.
func CheckInventory(t *testing.T, keys []string, catalog Catalog) {
	t.Helper()
	slices.Sort(keys)
	classified := slices.Sorted(maps.Keys(catalog))
	require.Equal(t, keys, classified, "each known request field needs exactly one classification")
	for _, key := range classified {
		field := catalog[key]
		switch field.Class {
		case Mapped, Forwarded, Translated, Degraded, Refused:
		case "":
			require.Positive(t, field.PendingIssue, "%q lacks a classification or linked gap", key)
		default:
			t.Errorf("%q has invalid classification %q", key, field.Class)
		}
	}
}

// Check compares real decoder results for every classified field.
func Check(t *testing.T, catalog Catalog, fields map[string]Observation) {
	t.Helper()
	classified := slices.Sorted(maps.Keys(catalog))
	observed := make([]string, 0, len(fields))
	for _, key := range classified {
		if catalog[key].Class != "" {
			observed = append(observed, key)
		}
	}
	require.Equal(t, observed, slices.Sorted(maps.Keys(fields)), "each classified request field needs exactly one decoder observation")
	for _, key := range classified {
		t.Run(key, func(t *testing.T) {
			field := catalog[key]
			if field.PendingIssue != 0 {
				t.Logf("pending work order #%d", field.PendingIssue)
			}
			if field.Class == "" {
				return
			}
			observation := fields[key]
			require.NotNil(t, observation.Want, "classification needs an expected observation")
			require.Equal(t, observation.Want, observation.Got, "%s field %q", field.Class, key)
		})
	}
}
