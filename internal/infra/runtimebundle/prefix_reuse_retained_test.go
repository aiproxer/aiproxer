package runtimebundle_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

const prefixHTTPRetainedPolicy = `{memory_budget_bytes: 8388608, max_entries: 16, idle_ttl: 1m, retained_budget_bytes: 4194304}`

func retainedLegacyBodies(content string) (string, string) {
	first := fmt.Sprintf(`{"messages":[{"role":"user","content":%q}],"model":"prefix-fixture:fixture-model","stream":false}`, content)
	second := fmt.Sprintf(`{"messages":[{"role":"user","content":%q},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"model":"prefix-fixture:fixture-model","stream":false}`, content)
	return first, second
}

func retainedResponsesBodies(content string) (string, string) {
	first := fmt.Sprintf(`{"model":"prefix-fixture:fixture-model","stream":false,"input":[{"role":"user","content":%q}]}`, content)
	second := fmt.Sprintf(`{"model":"prefix-fixture:fixture-model","stream":false,"input":[{"role":"user","content":%q},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`, content)
	return first, second
}

func (f *prefixHTTPFixture) postResponses(t *testing.T, body string, parent http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if parent != nil {
		req.Header.Set(aipsdk.HeaderSessionID, parent.Get(aipsdk.HeaderSessionID))
		req.Header.Set(aipsdk.HeaderResumeToken, parent.Get(aipsdk.HeaderResumeToken))
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

// Retained extent backing engages end to end on both codecs: the first large
// turn seeds cache-owned slabs (RetainedBytes charged), the second turn
// consumes a verified resume from them, and generation shutdown releases
// every charge exactly once.
func TestPrefixReuseHTTP_RetainedLargeHistoryEngagesBothCodecs(t *testing.T) {
	content := strings.Repeat("x", 300_000)
	for _, tc := range []struct {
		name     string
		frontend string
		bodies   func(string) (string, string)
		post     func(*prefixHTTPFixture, *testing.T, string, http.Header) *httptest.ResponseRecorder
	}{
		{
			name:     "legacy",
			frontend: "openai-legacy",
			bodies:   retainedLegacyBodies,
			post: func(f *prefixHTTPFixture, t *testing.T, body string, h http.Header) *httptest.ResponseRecorder {
				return f.post(t, body, h)
			},
		},
		{
			name:     "responses",
			frontend: "openai-responses",
			bodies:   retainedResponsesBodies,
			post: func(f *prefixHTTPFixture, t *testing.T, body string, h http.Header) *httptest.ResponseRecorder {
				return f.postResponses(t, body, h)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var seen [][]string
				f := newPrefixHTTPFixture(t, prefixHTTPRetainedPolicy, func(f *prefixHTTPFixture) {
					f.cfg.Observability.Metrics.Enabled = true
					f.cfg.Observability.Metrics.Path = "/metrics"
					for i := range f.cfg.Plugins.Frontends {
						f.cfg.Plugins.Frontends[i].ID = tc.frontend
						f.cfg.Plugins.Frontends[i].Kind = tc.frontend
					}
					f.open = func(_ context.Context, call aipapi.Call) (aipapi.ManagedEventStream, error) {
						seen = append(seen, compactCallContents(t, call))
						return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
					}
				})
				first, second := tc.bodies(content)
				one := tc.post(f, t, first, nil)
				if one.Code != http.StatusOK || !strings.Contains(one.Body.String(), "answer") {
					t.Fatalf("turn1 status=%d body=%.200s", one.Code, one.Body.String())
				}
				if one.Header().Get(aipsdk.HeaderResumeToken) == "" {
					t.Fatalf("turn1 issued no resume token: headers=%v", one.Header())
				}
				if got := f.prefix.Store.Stats(); got.Entries != 1 || got.RetainedBytes <= 0 {
					t.Fatalf("turn1 did not engage retained backing: %+v", got)
				}
				two := tc.post(f, t, second, one.Header())
				if two.Code != http.StatusOK || !strings.Contains(two.Body.String(), "answer") {
					t.Fatalf("turn2 status=%d body=%.200s", two.Code, two.Body.String())
				}
				if got := f.prefix.Store.Stats(); got.VerifiedResumes != 1 || got.RetainedBytes <= 0 {
					t.Fatalf("turn2 did not resume from retained backing: %+v", got)
				}
				if len(seen) != 2 || len(seen[1]) != 3 || seen[1][0] != content || seen[1][1] != "answer" || seen[1][2] != "next" {
					t.Fatalf("turn2 contents lost retained history: lens=%v", func() [][]int {
						ls := make([][]int, len(seen))
						for i, c := range seen {
							ls[i] = make([]int, len(c))
							for j, s := range c {
								ls[i][j] = len(s)
							}
						}
						return ls
					}())
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if err := f.manager.ShutdownDetached(ctx); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := f.prefix.Store.Stats(); got.Bytes != 0 || got.RetainedBytes != 0 || got.Entries != 0 {
					t.Fatalf("shutdown left retained charges: %+v", got)
				}
				if got := prefixDecisions(t, f.ps.Metrics.Registry); got["aip_prefix_reuse_charged_bytes"] != 0 || got["aip_prefix_reuse_charged_entries"] != 0 {
					t.Fatalf("process charges survived shutdown: %v", got)
				}
			})
		})
	}
}

// A generation reload must evict the outgoing generation's retained extents
// exactly once: the process budget returns to zero before the replacement
// generation charges its own entries (no leak, no double charge).
func TestPrefixReuseHTTP_RetainedReloadReleasesOutgoingGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPrefixHTTPFixture(t, prefixHTTPRetainedPolicy, func(f *prefixHTTPFixture) {
			f.cfg.Observability.Metrics.Enabled = true
			f.cfg.Observability.Metrics.Path = "/metrics"
		})
		content := strings.Repeat("y", 300_000)
		first, _ := retainedLegacyBodies(content)
		one := f.post(t, first, nil)
		if one.Code != http.StatusOK {
			t.Fatalf("seed status=%d body=%.200s", one.Code, one.Body.String())
		}
		old := f.prefix.Store
		if got := old.Stats(); got.RetainedBytes <= 0 {
			t.Fatalf("seed did not engage retained backing: %+v", got)
		}
		var next *prefixreuse.Store
		replacement, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			next = in.Frontends.PrefixReuse.Store
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replacement.Close() })
		if err := f.manager.Publish(f.manager.PrepareRequestPlane("replacement", replacement)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := old.Stats(); got.Bytes != 0 || got.RetainedBytes != 0 || got.Entries != 0 {
			t.Fatalf("reload left outgoing retained charges: %+v", got)
		}
		if next == nil {
			t.Fatal("replacement has no prefix store")
		}
		// The only process charge left is the replacement store's own base
		// reservation: the outgoing generation released everything else.
		if got := prefixDecisions(t, f.ps.Metrics.Registry); got["aip_prefix_reuse_charged_bytes"] != float64(next.Stats().Bytes) {
			t.Fatalf("process budget double-charged or leaked across reload: charged=%v replacement=%+v", got["aip_prefix_reuse_charged_bytes"], next.Stats())
		}
		seeded := f.post(t, first, nil)
		if seeded.Code != http.StatusOK {
			t.Fatalf("replacement status=%d body=%.200s", seeded.Code, seeded.Body.String())
		}
		if got := prefixHTTPStats(t, replacement); got.RetainedBytes <= 0 {
			t.Fatalf("replacement generation did not engage retained backing: %+v", got)
		}
		if got := prefixDecisions(t, f.ps.Metrics.Registry); got["aip_prefix_reuse_charged_bytes"] <= 0 {
			t.Fatalf("replacement retained charges missing: %v", got)
		}
	})
}
