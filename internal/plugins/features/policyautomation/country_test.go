package policyautomation_test

import (
	"context"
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

type countryPort struct {
	ready  bool
	lookup func(netip.Addr) (string, bool, error)
}

func (c *countryPort) Ready() bool                                      { return c.ready }
func (c *countryPort) LookupCountry(a netip.Addr) (string, bool, error) { return c.lookup(a) }

func countryDefinition() policyautomation.SourceDefinition {
	d := definition("country")
	d.Mode = "geoip_hosts"
	d.MaxStale = 3 * time.Minute
	d.Countries = []string{"ca"}
	d.PromotionTTL = 90 * time.Second
	return d
}

func countryService(t *testing.T, owner *coregeoip.IPBlocks, country *countryPort, transport transportFunc) *policyautomation.Service {
	t.Helper()
	s, err := policyautomation.New(policyautomation.Inputs{Country: country, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("lookup failure escaped into critical publication uncertainty") }, Publish: ownerPublisher(owner), HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCountry_CadenceTTLAndAbsoluteCandidateFreshness(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		calls, downloads := 0, 0
		fail := false
		country := &countryPort{ready: true, lookup: func(a netip.Addr) (string, bool, error) {
			calls++
			if fail {
				return "", false, errors.New("private lookup error")
			}
			return "CA", true, nil
		}}
		s := countryService(t, owner, country, func(*http.Request) (*http.Response, error) {
			downloads++
			if downloads > 1 {
				return nil, errors.New("private download error")
			}
			return response("::ffff:198.51.100.1\n"), nil
		})
		defer closeService(t, s)
		putSource(t, s, "a", countryDefinition())
		synctest.Wait()
		fresh := s.Snapshot().Sources[0].FreshUntil
		if calls != 1 || downloads != 1 {
			t.Fatalf("initial cadence: %d %d", calls, downloads)
		}
		assertDenied(t, owner, "198.51.100.1", true)
		assertDenied(t, owner, "198.51.100.2", false)
		<-time.After(59 * time.Second)
		synctest.Wait()
		if calls != 1 {
			t.Fatal("maintenance tick performed country lookup")
		}
		fail = true
		<-time.After(time.Second)
		synctest.Wait()
		if calls != 2 || downloads != 2 {
			t.Fatal("source cadence did not reevaluate last-good candidates after download failure")
		}
		<-time.After(29 * time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", true)
		<-time.After(time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		if len(s.Snapshot().Sources[0].Prefixes) != 0 {
			t.Fatal("status exposed expired promotion")
		}
		fail = false
		<-time.After(30 * time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", true)
		if calls != 3 || !s.Snapshot().Sources[0].FreshUntil.Equal(fresh) {
			t.Fatal("failed acquisition renewed absolute candidate freshness")
		}
		<-time.After(59 * time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", true)
		<-time.After(time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		if calls != 3 || s.Snapshot().Sources[0].Status != "expired" {
			t.Fatal("stale candidate was reevaluated or failed to expire")
		}
	})
}

func TestCountry_SelectionChangeUnknownPanicEmptyAndIndependentOwners(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		manual := netip.MustParsePrefix("198.51.100.2/32")
		if _, err := owner.Put(manual, 0, ""); err != nil {
			t.Fatal(err)
		}
		phase := 0
		country := &countryPort{ready: true, lookup: func(a netip.Addr) (string, bool, error) {
			switch a.String() {
			case "198.51.100.1":
				if phase == 1 {
					return "US", true, nil
				}
				if phase == 2 {
					panic("private country panic")
				}
				return "CA", true, nil
			case "198.51.100.2":
				return "US", true, nil
			case "198.51.100.3":
				return "CA", false, nil
			case "198.51.100.4":
				if phase == 0 {
					return "CA", true, nil
				}
				return "US", true, nil
			default:
				return "", false, errors.New("private lookup payload")
			}
		}}
		body := "198.51.100.1\n198.51.100.2\n198.51.100.3\n198.51.100.4\n"
		s := countryService(t, owner, country, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/other" {
				return response("198.51.100.4\n"), nil
			}
			return response(body), nil
		})
		defer closeService(t, s)
		putSource(t, s, "a", countryDefinition())
		putSource(t, s, "b", definition("other"))
		synctest.Wait()
		for _, tc := range []struct {
			ip   string
			deny bool
		}{{"198.51.100.1", true}, {"198.51.100.2", true}, {"198.51.100.3", false}, {"198.51.100.4", true}, {"198.51.100.5", false}} {
			assertDenied(t, owner, tc.ip, tc.deny)
		}
		owner.Delete(manual)
		assertDenied(t, owner, "198.51.100.2", false)
		if _, err := owner.Put(manual, 0, ""); err != nil {
			t.Fatal(err)
		}
		shared := netip.MustParsePrefix("198.51.100.1/32")
		if _, err := owner.Put(shared, 0, ""); err != nil {
			t.Fatal(err)
		}
		phase = 1
		<-time.After(time.Minute)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", true)
		owner.Delete(shared)
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "198.51.100.2", true)
		assertDenied(t, owner, "198.51.100.4", true)
		phase = 2
		<-time.After(time.Minute)
		synctest.Wait()
		if s.Snapshot().Closed {
			t.Fatal("preinstall lookup panic fenced healthy service")
		}
		assertDenied(t, owner, "198.51.100.1", false)
		body = ""
		<-time.After(time.Minute)
		synctest.Wait()
		if len(s.Snapshot().Sources[0].Prefixes) != 0 {
			t.Fatal("empty country feed retained promotion")
		}
		assertDenied(t, owner, "198.51.100.2", true)
		assertDenied(t, owner, "198.51.100.4", true)
	})
}

func TestCountry_HostOnlyCandidateAndNormalizedIdempotence(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		downloads, lookups := 0, 0
		country := &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) { lookups++; return "CA", true, nil }}
		body := "198.51.100.1\n"
		s := countryService(t, owner, country, func(*http.Request) (*http.Response, error) { downloads++; return response(body), nil })
		defer closeService(t, s)
		d := countryDefinition()
		d.Countries = []string{" us ", "ca", "CA"}
		for range 30 {
			d.Countries = append(d.Countries, "ca")
		}
		state, err := s.PutSource(context.Background(), "a", d, actor)
		if err != nil {
			t.Fatal(err)
		}
		d.Countries[0] = "GB"
		state.Definition.Countries[0] = "GB"
		synctest.Wait()
		fresh := s.Snapshot().Sources[0].FreshUntil
		<-time.After(10 * time.Second)
		synctest.Wait()
		d = countryDefinition()
		d.Countries = []string{"CA", "US"}
		putSource(t, s, "a", d)
		synctest.Wait()
		if downloads != 1 || lookups != 1 || !s.Snapshot().Sources[0].FreshUntil.Equal(fresh) {
			t.Fatal("normalized identical PUT renewed authority or leaked country slices")
		}
		snap := s.Snapshot()
		snap.Sources[0].Definition.Countries[0] = "GB"
		body = "198.51.100.9\n198.51.100.0/24\n"
		<-time.After(50 * time.Second)
		synctest.Wait()
		if s.Snapshot().Sources[0].Outcome != "invalid_feed" || !s.Snapshot().Sources[0].FreshUntil.Equal(fresh) {
			t.Fatal("nonhost feed accepted partially or renewed freshness")
		}
		assertDenied(t, owner, "198.51.100.1", true)
		assertDenied(t, owner, "198.51.100.9", false)
		d.Countries = []string{"US"}
		putSource(t, s, "a", d)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		body = "198.51.100.1\n"
		<-time.After(time.Minute)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		if s.Snapshot().Sources[0].Status != "current" {
			t.Fatal("changed country selection was not evaluated")
		}
	})
}

func TestCountry_ObsoleteAndTerminalLookupResultsCannotRestoreAuthority(t *testing.T) {
	for _, operation := range []string{"replace", "delete_reuse", "close"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := coregeoip.NewIPBlocks(time.Now)
				started, release := make(chan struct{}), make(chan struct{})
				country := &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) { close(started); <-release; return "CA", true, nil }}
				obsolete := false
				s, err := policyautomation.New(policyautomation.Inputs{Country: country, ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("unexpected critical failure") }, Publish: func(in policyautomation.Contributions) error {
					for _, rule := range in.IPBlocks {
						if obsolete && rule.Prefix == netip.MustParsePrefix("198.51.100.1/32") {
							t.Error("obsolete lookup published even temporarily")
						}
					}
					return ownerPublisher(owner)(in)
				}, HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/other" {
						return response("198.51.100.9\n"), nil
					}
					if r.URL.Path == "/replacement" {
						return response("198.51.100.2\n"), nil
					}
					return response("198.51.100.1\n"), nil
				})}})
				if err != nil {
					t.Fatal(err)
				}
				defer closeService(t, s)
				putSource(t, s, "independent", definition("other"))
				synctest.Wait()
				putSource(t, s, "a", countryDefinition())
				<-started
				if len(s.Snapshot().Sources) != 2 {
					t.Fatal("lookup held policy mutex")
				}
				var done chan error
				obsolete = true
				switch operation {
				case "replace":
					putSource(t, s, "a", definition("replacement"))
				case "delete_reuse":
					if ok, err := s.DeleteSource(context.Background(), "a", actor); !ok || err != nil {
						t.Fatalf("delete during lookup: %t %v", ok, err)
					}
					putSource(t, s, "a", definition("replacement"))
				case "close":
					done = make(chan error, 1)
					go func() { done <- s.Close() }()
					synctest.Wait()
					if !s.Snapshot().Closed {
						t.Fatal("close did not establish terminal fence")
					}
					select {
					case <-done:
						t.Fatal("close did not join admitted lookup")
					default:
					}
				}
				assertDenied(t, owner, "198.51.100.9", true)
				close(release)
				if done != nil {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				if operation != "close" {
					state := s.Snapshot().Sources[0]
					if state.Definition.Mode != "reputation" || state.Status != "current" {
						t.Fatalf("obsolete lookup restored country definition: %+v", state)
					}
					assertDenied(t, owner, "198.51.100.2", true)
				}
			})
		})
	}
}

func TestCountry_InvalidDefinitionsAndCandidateCapacityHaveNoPartialEffects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		country := &countryPort{ready: true, lookup: func(netip.Addr) (string, bool, error) { return "US", true, nil }}
		calls := 0
		s := countryService(t, owner, country, func(r *http.Request) (*http.Response, error) {
			calls++
			var b strings.Builder
			offset := 0
			if r.URL.Path == "/second" {
				offset = 513
			}
			for i := range 513 {
				fmt.Fprintf(&b, "10.0.%d.%d\n", (i+offset)/256, (i+offset)%256)
			}
			return response(b.String()), nil
		})
		defer closeService(t, s)
		for _, edit := range []func(*policyautomation.SourceDefinition){
			func(d *policyautomation.SourceDefinition) { d.Countries = nil }, func(d *policyautomation.SourceDefinition) { d.Countries = []string{"ZZ"} }, func(d *policyautomation.SourceDefinition) { d.Countries = []string{"USA"} }, func(d *policyautomation.SourceDefinition) {
				d.Countries = strings.Fields("AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT")
			}, func(d *policyautomation.SourceDefinition) { d.PromotionTTL = 0 }, func(d *policyautomation.SourceDefinition) { d.PromotionTTL = d.MaxStale + 1 }, func(d *policyautomation.SourceDefinition) { d.Mode = "reputation" },
		} {
			d := countryDefinition()
			edit(&d)
			if _, err := s.PutSource(context.Background(), "invalid", d, actor); !errors.Is(err, policyautomation.ErrInvalidSource) {
				t.Fatalf("invalid country definition: %v", err)
			}
		}
		if calls != 0 || len(s.Snapshot().Sources) != 0 {
			t.Fatal("invalid definition admitted work")
		}
		putSource(t, s, "a", countryDefinition())
		synctest.Wait()
		d := countryDefinition()
		d.URL = "https://feed.invalid/second"
		putSource(t, s, "b", d)
		synctest.Wait()
		snap := s.Snapshot()
		if snap.Sources[1].Outcome != "capacity" || !snap.Sources[1].FreshUntil.IsZero() || len(snap.Sources[1].Prefixes) != 0 {
			t.Fatalf("overcapacity candidates accepted: %+v", snap.Sources[1])
		}
		assertDenied(t, owner, "10.0.0.1", false)
	})
}
