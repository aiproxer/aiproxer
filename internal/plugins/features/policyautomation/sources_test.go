package policyautomation_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func assertDenied(t *testing.T, owner *coregeoip.IPBlocks, address string, want bool) {
	t.Helper()
	if got := owner.Denied(netip.MustParseAddr(address)); got != want {
		t.Fatalf("actual IPBlocks.Denied(%s)=%v, want %v", address, got, want)
	}
}

func closeService(t *testing.T, s *policyautomation.Service) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Error(err)
	}
}

func newService(t *testing.T, owner *coregeoip.IPBlocks, transport http.RoundTripper) *policyautomation.Service {
	t.Helper()
	service, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, Now: time.Now, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(owner), HTTPClient: &http.Client{Transport: transport}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func putSource(t *testing.T, s *policyautomation.Service, id string, def policyautomation.SourceDefinition) policyautomation.SourceState {
	t.Helper()
	state, err := s.PutSource(context.Background(), id, def, actor)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestService_FailureAndIdenticalPutNeverRenewAbsoluteFreshness(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		fail := false
		s := newService(t, owner, transportFunc(func(r *http.Request) (*http.Response, error) {
			if fail && r.URL.Path == "/a" {
				return nil, errors.New("private transport detail")
			}
			if r.URL.Path == "/a" {
				return response("198.51.100.1\n203.0.113.1\n"), nil
			}
			return response("203.0.113.1\n"), nil
		}))
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		b := definition("b")
		b.RefreshInterval = 3 * time.Minute
		b.MaxStale = 4 * time.Minute
		putSource(t, s, "b", b)
		synctest.Wait()
		deadline := s.Snapshot().Sources[0].FreshUntil
		<-time.After(30 * time.Second)
		same := putSource(t, s, "a", definition("a"))
		if !same.FreshUntil.Equal(deadline) {
			t.Fatal("identical PUT renewed freshness")
		}
		c := definition("c")
		c.RefreshInterval, c.MaxStale = 3*time.Minute, 3*time.Minute
		putSource(t, s, "c", c)
		synctest.Wait()
		fail = true
		<-time.After(30 * time.Second)
		synctest.Wait()
		state := s.Snapshot().Sources[0]
		if state.Status != "degraded" || state.Outcome != "acquisition" || !state.FreshUntil.Equal(deadline) {
			t.Fatalf("failed refresh state: %+v", state)
		}
		<-time.After(59 * time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", true)
		<-time.After(time.Second)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "203.0.113.1", true)
		state = s.Snapshot().Sources[0]
		if state.Status != "expired" || len(state.Prefixes) != 0 || !state.FreshUntil.Equal(deadline) {
			t.Fatalf("expired source: %+v", state)
		}
	})
}

func TestService_EmptySuccessClearsOnlyItsSourceAndCanonicalizes(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		if _, err := owner.Put(netip.MustParsePrefix("192.0.2.0/24"), 0, ""); err != nil {
			t.Fatal(err)
		}
		empty := false
		s := newService(t, owner, transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/a" {
				if empty {
					return response("# valid empty\n\n"), nil
				}
				return response("# literal feed\r\n::ffff:198.51.100.1\n198.51.100.1/32\n203.0.113.9/24\n"), nil
			}
			return response("203.0.113.0/24\n"), nil
		}))
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		putSource(t, s, "b", definition("b"))
		synctest.Wait()
		state := s.Snapshot()
		if len(state.Sources[0].Prefixes) != 2 {
			t.Fatalf("canonical dedup failed: %+v", state)
		}
		state.Sources[0].Prefixes[0] = netip.MustParsePrefix("10.0.0.0/8")
		if s.Snapshot().Sources[0].Prefixes[0] == state.Sources[0].Prefixes[0] {
			t.Fatal("snapshot aliases source state")
		}
		empty = true
		<-time.After(time.Minute)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "203.0.113.44", true)
		assertDenied(t, owner, "192.0.2.9", true)
		state = s.Snapshot()
		if state.Lifetime != "process_local" || state.Sources[0].Status != "current" || len(state.Sources[0].Prefixes) != 0 {
			t.Fatalf("empty success: %+v", state)
		}
	})
}

func gzipResponse(body string) (*http.Response, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, body); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	r := response("")
	r.Header.Set("Content-Encoding", "gzip")
	r.Body = io.NopCloser(bytes.NewReader(buf.Bytes()))
	return r, nil
}

func TestService_CompleteFailedCandidatesPreserveLastGood(t *testing.T) {
	cases := []struct {
		name    string
		failed  func() (*http.Response, error)
		outcome string
	}{
		{"malformed", func() (*http.Response, error) { return response("198.51.100.2\nnot-an-address\n"), nil }, "invalid_feed"},
		{"inline_comment", func() (*http.Response, error) { return response("198.51.100.2 # not a literal\n"), nil }, "invalid_feed"},
		{"line_limit", func() (*http.Response, error) { return response("198.51.100.2\n#" + strings.Repeat("x", 4096)), nil }, "invalid_feed"},
		{"decoded_limit", func() (*http.Response, error) {
			return gzipResponse("198.51.100.2\n" + strings.Repeat("#\n", (1<<20)/2))
		}, "invalid_feed"},
		{"plain_body_limit", func() (*http.Response, error) { return response(strings.Repeat("#\n", (1<<20)/2) + "\n"), nil }, "invalid_feed"},
		{"single_source_capacity", func() (*http.Response, error) {
			var body strings.Builder
			for i := range 1025 {
				fmt.Fprintf(&body, "10.%d.%d.1\n", i/256, i%256)
			}
			return response(body.String()), nil
		}, "capacity"},
		{"transport", func() (*http.Response, error) { return nil, errors.New("https://secret.invalid/?token=do-not-log") }, "acquisition"},
		{"status", func() (*http.Response, error) { r := response("198.51.100.2\n"); r.StatusCode = 503; return r, nil }, "acquisition"},
		{"redirect", func() (*http.Response, error) {
			r := response("198.51.100.2\n")
			r.StatusCode = 302
			r.Header.Set("Location", "https://other.invalid/private")
			return r, nil
		}, "acquisition"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := coregeoip.NewIPBlocks(time.Now)
				attempts := 0
				s := newService(t, owner, transportFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					if attempts == 1 {
						return response("198.51.100.1\n"), nil
					}
					return tc.failed()
				}))
				defer closeService(t, s)
				putSource(t, s, "a", definition("a"))
				synctest.Wait()
				fresh := s.Snapshot().Sources[0].FreshUntil
				<-time.After(time.Minute)
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", true)
				assertDenied(t, owner, "198.51.100.2", false)
				state := s.Snapshot().Sources[0]
				if attempts != 2 || state.Status != "degraded" || state.Outcome != tc.outcome || !state.FreshUntil.Equal(fresh) {
					t.Fatalf("rejected candidate changed state: attempts=%d %+v", attempts, state)
				}
			})
		})
	}
}

func TestService_DecodedBodyAndLineLimitsAreInclusive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		body := "198.51.100.1\n#" + strings.Repeat("x", 4095) + "\n"
		remaining := (1 << 20) - len(body)
		body += strings.Repeat("#\n", remaining/2) + strings.Repeat("\n", remaining%2)
		s := newService(t, owner, transportFunc(func(*http.Request) (*http.Response, error) {
			return gzipResponse(body)
		}))
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		synctest.Wait()
		if state := s.Snapshot().Sources[0]; state.Status != "current" || len(state.Prefixes) != 1 {
			t.Fatalf("valid feed at inclusive limits rejected: %+v", state)
		}
		assertDenied(t, owner, "198.51.100.1", true)
	})
}

func TestService_AggregateCapacityRejectsWholeCandidateWithoutSpendingManualCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		if _, err := owner.Put(netip.MustParsePrefix("192.0.2.0/24"), 0, ""); err != nil {
			t.Fatal(err)
		}
		var list strings.Builder
		for i := range 1023 {
			fmt.Fprintf(&list, "10.%d.%d.1\n", i/256, i%256)
		}
		aBody := list.String()
		bBody := "198.51.100.1\n"
		s := newService(t, owner, transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/a" {
				return response(aBody), nil
			}
			return response(bBody), nil
		}))
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		putSource(t, s, "b", definition("b"))
		synctest.Wait()
		assertDenied(t, owner, "10.3.254.1", true)
		assertDenied(t, owner, "198.51.100.1", true)
		deadline := s.Snapshot().Sources[1].FreshUntil
		bBody = "198.51.100.2\n198.51.100.3\n"
		<-time.After(time.Minute)
		synctest.Wait()
		state := s.Snapshot().Sources[1]
		if state.Outcome != "capacity" || !state.FreshUntil.Equal(deadline) {
			t.Fatalf("aggregate capacity: %+v", state)
		}
		assertDenied(t, owner, "198.51.100.1", true)
		assertDenied(t, owner, "198.51.100.2", false)
		aBody = ""
		<-time.After(time.Minute)
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.2", true)
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "10.0.0.1", false)
		assertDenied(t, owner, "192.0.2.2", true)
	})
}

func TestService_DefinitionAndActorRejectionAreAtomic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		s := newService(t, owner, transportFunc(func(*http.Request) (*http.Response, error) { return response("198.51.100.1\n"), nil }))
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		synctest.Wait()
		invalid := []policyautomation.SourceDefinition{}
		for _, u := range []string{"http://feed.invalid/", "https://user:password@feed.invalid/", "https://feed.invalid/#x", "https:///missing-host", "https://feed.invalid/" + strings.Repeat("x", 2048)} {
			d := definition("a")
			d.URL = u
			invalid = append(invalid, d)
		}
		for _, mode := range []string{"", "geoip_hosts", "vendor_api"} {
			d := definition("a")
			d.Mode = mode
			invalid = append(invalid, d)
		}
		for _, duration := range []time.Duration{time.Minute - time.Nanosecond, 24*time.Hour + time.Nanosecond} {
			d := definition("a")
			d.RefreshInterval = duration
			invalid = append(invalid, d)
		}
		for _, duration := range []time.Duration{time.Minute - time.Nanosecond, 24*time.Hour + time.Nanosecond} {
			d := definition("a")
			d.MaxStale = duration
			invalid = append(invalid, d)
		}
		for _, def := range invalid {
			if _, err := s.PutSource(context.Background(), "a", def, actor); !errors.Is(err, policyautomation.ErrInvalidSource) {
				t.Fatalf("invalid definition accepted: %v", err)
			}
		}
		for _, grant := range []management.Grant{{}, {Actor: "unsafe\nactor"}, {Actor: "delegate", Scope: scope.Qualifier{Tenant: scope.Known("t")}}} {
			if _, err := s.PutSource(context.Background(), "a", definition("changed"), grant); !errors.Is(err, management.ErrForbidden) {
				t.Fatalf("actor accepted: %v", err)
			}
			if _, err := s.DeleteSource(context.Background(), "a", grant); !errors.Is(err, management.ErrForbidden) {
				t.Fatalf("actor deleted source: %v", err)
			}
		}
		if _, err := s.PutSource(context.Background(), "a/b", definition("x"), actor); !errors.Is(err, policyautomation.ErrInvalidSource) {
			t.Fatal(err)
		}
		for i := 1; i < 8; i++ {
			putSource(t, s, fmt.Sprint(i), definition("extra"))
		}
		if _, err := s.PutSource(context.Background(), "ninth", definition("ninth"), actor); !errors.Is(err, policyautomation.ErrSourceCapacity) {
			t.Fatalf("ninth source accepted: %v", err)
		}
		snap := s.Snapshot()
		if len(snap.Sources) != 8 || !reflect.DeepEqual(snap.Sources[7].Definition, definition("a")) {
			t.Fatalf("rejection changed accepted source: %+v", snap)
		}
		assertDenied(t, owner, "198.51.100.1", true)
	})
}

func TestService_PreparationFailureCommitsNeitherDefinitionNorCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		fail := false
		body := "198.51.100.1\n"
		publish := ownerPublisher(owner)
		s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: func(c policyautomation.Contributions) error {
			if fail {
				return errors.New("private publisher error")
			}
			return publish(c)
		}, HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return response(body), nil })}})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		synctest.Wait()
		deadline := s.Snapshot().Sources[0].FreshUntil
		fail = true
		if _, err := s.PutSource(context.Background(), "a", definition("replacement"), actor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatalf("replacement: %v", err)
		}
		if _, err := s.DeleteSource(context.Background(), "a", actor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatalf("delete: %v", err)
		}
		body = "198.51.100.2\n"
		<-time.After(time.Minute)
		synctest.Wait()
		state := s.Snapshot().Sources[0]
		if !reflect.DeepEqual(state.Definition, definition("a")) || state.Outcome != "preparation" || !state.FreshUntil.Equal(deadline) {
			t.Fatalf("failed preparation partially committed: %+v", state)
		}
		assertDenied(t, owner, "198.51.100.1", true)
		assertDenied(t, owner, "198.51.100.2", false)
		fail = false
		putSource(t, s, "a", definition("replacement"))
		synctest.Wait()
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "198.51.100.2", true)
	})
}
