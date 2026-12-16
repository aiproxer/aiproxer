package policyautomation_test

import (
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/testkit"
)

func TestCountry_UnknownPanicAndLostReadinessNeverRenewPromotion(t *testing.T) {
	testkit.SkipIfRace(t)
	for _, failure := range []string{"unknown", "unknown_code", "panic", "unready"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := coregeoip.NewIPBlocks(time.Now)
				payload := &privatePanic{}
				fail := false
				country := &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) {
					if fail {
						if failure == "unknown_code" {
							return "ZZ", true, nil
						}
						if failure == "panic" {
							panic(payload)
						}
						return "CA", false, nil
					}
					return "CA", true, nil
				}}
				s := countryService(t, owner, country, func(*http.Request) (*http.Response, error) { return response("198.51.100.1\n"), nil })
				defer closeService(t, s)
				putSource(t, s, "a", countryDefinition())
				synctest.Wait()
				fail = true
				if failure == "unready" {
					country.ready = false
				}
				<-time.After(time.Minute)
				synctest.Wait()
				state := s.Snapshot()
				if state.Closed || state.Sources[0].Outcome != "country_lookup" || len(state.Sources[0].Promotions) != 1 || time.Until(state.Sources[0].Promotions[0].ExpiresAt) != 30*time.Second {
					t.Fatalf("lookup failure renewed/lost authority or became critical: %+v", state)
				}
				assertDenied(t, owner, "198.51.100.1", true)
				<-time.After(30 * time.Second)
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				if payload.formats.Load() != 0 {
					t.Fatal("lookup panic payload formatted")
				}
			})
		})
	}
}
