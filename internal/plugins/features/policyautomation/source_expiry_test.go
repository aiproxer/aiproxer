package policyautomation_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/internal/testkit"
)

func TestService_ExpiredCacheCannotReturnAfterClockRollback(t *testing.T) {
	testkit.SkipIfRace(t)
	for _, mode := range []string{"reputation", "geoip_hosts"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().UTC()
				now := base
				owner := coregeoip.NewIPBlocks(func() time.Time { return now })
				if _, err := owner.Put(netip.MustParsePrefix("192.0.2.1/32"), 0, ""); err != nil {
					t.Fatal(err)
				}
				failed := false
				service, err := policyautomation.New(policyautomation.Inputs{
					Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock,
					CriticalFailure: func() { t.Error("unexpected critical failure") }, Publish: ownerPublisher(owner),
					Country: &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) { return "CA", true, nil }},
					HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
						switch r.URL.Path {
						case "/other":
							var body strings.Builder
							for i := range policyautomation.MaxAutomaticPrefixes {
								fmt.Fprintf(&body, "10.0.%d.%d\n", i/256, i%256)
							}
							return response(body.String()), nil
						case "/empty":
							return response(""), nil
						default:
							if failed {
								return nil, errors.New("offline")
							}
							return response("198.51.100.1\n"), nil
						}
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer closeService(t, service)
				def := definition("a")
				if mode == "geoip_hosts" {
					def = countryDefinition()
				}
				putSource(t, service, "a", def)
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", true)
				deadline := service.Snapshot().Sources[0].FreshUntil
				failed = true
				now = deadline
				<-time.After(time.Second)
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				putSource(t, service, "b", definition("other"))
				synctest.Wait()
				assertDenied(t, owner, "10.0.3.255", true)
				now = base.Add(30 * time.Second)
				state := service.Snapshot().Sources[0]
				if state.Status != "expired" || len(state.Prefixes) != 0 || len(state.Promotions) != 0 || !state.FreshUntil.Equal(deadline) {
					t.Fatalf("clock rollback restored an expired cache: %+v", state)
				}
				putSource(t, service, "empty", definition("empty"))
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				assertDenied(t, owner, "10.0.3.255", true)
				assertDenied(t, owner, "192.0.2.1", true)
				if removed, err := service.DeleteSource(t.Context(), "empty", actor); !removed || err != nil {
					t.Fatalf("expired cache consumed capacity during removal: %t %v", removed, err)
				}
				if removed, err := service.DeleteSource(t.Context(), "b", actor); !removed || err != nil {
					t.Fatalf("remove independent source: %t %v", removed, err)
				}
				failed = false
				now = deadline.Add(def.RefreshInterval)
				<-time.After(time.Second)
				synctest.Wait()
				state = service.Snapshot().Sources[0]
				if state.Status != "current" || !state.FreshUntil.After(deadline) {
					t.Fatalf("fresh acquisition could not restore the source: %+v", state)
				}
				assertDenied(t, owner, "198.51.100.1", true)
				assertDenied(t, owner, "192.0.2.1", true)
			})
		})
	}
}

func TestService_ExpiryDiscardsInflightCountryCache(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		owner := coregeoip.NewIPBlocks(func() time.Time { return now })
		entered, release := make(chan struct{}), make(chan struct{})
		lookups, fetches := 0, 0
		service, err := policyautomation.New(policyautomation.Inputs{
			Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock,
			CriticalFailure: func() { t.Error("unexpected critical failure") }, Publish: ownerPublisher(owner),
			Country: &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) {
				lookups++
				if lookups == 2 {
					close(entered)
					<-release
					return "", false, errors.New("lookup unavailable")
				}
				return "CA", true, nil
			}},
			HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
				fetches++
				if fetches > 2 {
					return nil, errors.New("offline")
				}
				return response("198.51.100.1\n"), nil
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
			closeService(t, service)
		}()
		putSource(t, service, "a", countryDefinition())
		synctest.Wait()
		deadline := service.Snapshot().Sources[0].FreshUntil
		now = base.Add(time.Minute)
		<-time.After(time.Second)
		<-entered
		now = deadline
		<-time.After(time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		now = base.Add(30 * time.Second)
		close(release)
		synctest.Wait()
		state := service.Snapshot().Sources[0]
		if len(state.Prefixes) != 0 || len(state.Promotions) != 0 || !state.FreshUntil.Equal(deadline) {
			t.Fatalf("completion restored a cache retired during lookup: %+v", state)
		}
		assertDenied(t, owner, "198.51.100.1", false)
	})
}

func TestService_LateCountryCompletionCannotRetainExpiredReplacement(t *testing.T) {
	testkit.SkipIfRace(t)
	for _, acquired := range []bool{false, true} {
		t.Run(fmt.Sprintf("acquired=%t", acquired), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().UTC()
				now := base
				owner := coregeoip.NewIPBlocks(func() time.Time { return now })
				def := countryDefinition()
				deadline := base.Add(def.MaxStale)
				if acquired {
					deadline = deadline.Add(def.RefreshInterval)
				}
				lookups, fetches := 0, 0
				service, err := policyautomation.New(policyautomation.Inputs{
					Now: func() time.Time { return now }, ParseIPBlock: coregeoip.ParseIPBlock,
					CriticalFailure: func() { t.Error("unexpected critical failure") }, Publish: ownerPublisher(owner),
					Country: &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) {
						lookups++
						switch lookups {
						case 3:
							now = deadline.Add(-time.Second)
						case 4:
							now = deadline
						}
						return "CA", true, nil
					}},
					HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/empty" {
							return response(""), nil
						}
						fetches++
						if fetches > 2 || fetches == 2 && !acquired {
							return nil, errors.New("offline")
						}
						return response("198.51.100.1\n198.51.100.2\n"), nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer closeService(t, service)
				putSource(t, service, "a", def)
				synctest.Wait()
				now = base.Add(def.RefreshInterval)
				<-time.After(time.Second)
				synctest.Wait()
				if lookups != 4 {
					t.Fatalf("did not cross the deadline inside reevaluation: %d lookups", lookups)
				}
				now = base.Add(30 * time.Second)
				state := service.Snapshot().Sources[0]
				if state.Status != "expired" || len(state.Prefixes) != 0 || len(state.Promotions) != 0 {
					t.Fatalf("late completion retained an expired replacement: %+v", state)
				}
				putSource(t, service, "empty", definition("empty"))
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				assertDenied(t, owner, "198.51.100.2", false)
			})
		})
	}
}
