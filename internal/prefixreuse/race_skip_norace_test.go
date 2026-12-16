//go:build !race

package prefixreuse

import "testing"

func skipIfRace(t *testing.T) {
	t.Helper()
}
