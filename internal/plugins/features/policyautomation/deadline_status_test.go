package policyautomation_test

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
)

// Admission owners stop enforcing at absolute deadlines, so a snapshot taken
// between the deadline and the next periodic reevaluation must still project
// the expired state instead of a stale current/active label.
func TestSnapshot_ReportsAbsoluteDeadlinesBeforeReevaluation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		owner := coregeoip.NewIPBlocks(func() time.Time { return now })
		s, err := policyautomation.New(policyautomation.Inputs{
			Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock,
			CriticalFailure: func() { t.Error("unexpected critical failure") },
			ValidateTargets: func(policyautomation.Contributions) error { return nil },
			Publish:         ownerPublisher(owner),
			HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
				return response("198.51.100.1\n"), nil
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		window := policyautomation.WindowDefinition{Start: base, End: base.Add(time.Minute), Backends: []string{"present"}}
		if _, err := s.PutWindow(context.Background(), "w", window, actor); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		state := s.Snapshot()
		if state.Sources[0].Status != "current" || state.Windows[0].Status != "active" || !state.Windows[0].Applied {
			t.Fatalf("fixture not current/active: %+v %+v", state.Sources[0], state.Windows[0])
		}
		now = base.Add(2 * time.Minute)
		state = s.Snapshot()
		if got := state.Sources[0]; got.Status != "expired" || len(got.Prefixes) != 0 {
			t.Fatalf("source mislabeled after its absolute freshness deadline: %+v", got)
		}
		if got := state.Windows[0]; got.Status != "expired" || got.Applied {
			t.Fatalf("window mislabeled after its absolute end: %+v", got)
		}
		assertDenied(t, owner, "198.51.100.1", false)
	})
}
