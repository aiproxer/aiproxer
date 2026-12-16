//go:build !race

package testkit

import "testing"

// SkipIfRace is a no-op in non-race builds; see race_skip.go.
func SkipIfRace(t *testing.T) {
	t.Helper()
}
