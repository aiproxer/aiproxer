package runtime_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/prometheus/client_golang/prometheus"
)

type cacheProviderTransport func(*http.Request) (*http.Response, error)

func (f cacheProviderTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPromptCacheEconomics_ProviderEvidence(t *testing.T) {
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-env-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-env-secret")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_PROFILE", "")
	t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "")
	t.Setenv("ANTHROPIC_FEDERATION_RULE_ID", "")
	t.Setenv("ANTHROPIC_ORGANIZATION_ID", "")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN_FILE", "")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN", "")
	t.Setenv("ANTHROPIC_SERVICE_ACCOUNT_ID", "")
	t.Setenv("ANTHROPIC_WORKSPACE_ID", "")
	for _, tc := range []struct {
		name, selector                       string
		static, bearer, customEndpoint       bool
		apiKeys                              []string
		rotateSecondTurn, anthropicBearer    bool
		wantUnknown, wantChanged, wantAlerts int
	}{
		{name: "Bedrock static signing credential", selector: "bedrock:us.anthropic.claude-sonnet-4-6", static: true, wantAlerts: 1},
		{name: "Bedrock SDK credential chain", selector: "bedrock:us.anthropic.claude-sonnet-4-6", wantUnknown: 2},
		{name: "Bedrock bearer overrides static", selector: "bedrock:us.anthropic.claude-sonnet-4-6", static: true, bearer: true, wantUnknown: 2},
		{name: "Bedrock custom endpoint", selector: "bedrock:us.anthropic.claude-sonnet-4-6", static: true, customEndpoint: true, wantUnknown: 2},
		{name: "direct Anthropic verified credential", selector: "anthropic:claude-sonnet-4-6", wantAlerts: 1},
		{name: "direct Anthropic credential rotation", selector: "anthropic:claude-sonnet-4-6", apiKeys: []string{"anthropic-key-a", "anthropic-key-b"}, rotateSecondTurn: true, wantChanged: 1},
		{name: "direct Anthropic ambiguous bearer", selector: "anthropic:claude-sonnet-4-6", anthropicBearer: true, wantUnknown: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bearer := ""
			if tc.bearer {
				bearer = "test-bearer"
			}
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", bearer)
			if tc.anthropicBearer {
				t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-bearer")
			}
			reg := prometheus.NewRegistry()
			detector := metrics.NewPromptCacheCollapseWithSettings(metrics.RegisterPromptCacheCollapseProm(reg),
				nil, nil, metrics.PromptCacheCollapseSettings{MinPromptTokens: 1, EconomicsEnabled: true})
			st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ex := runtime.TestExecutor()
			ex.Store = st
			ex.Bus = hooks.New(hooks.Config{})
			ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{UsageObserver: detector.GenerationObserver()})
			ex.SystemPromptDigestEnabled = true
			ex.SystemPromptDigestKey = switchE2ETestKey()
			ex.Rand = routing.NewSeededRng(1)

			provider, _, _ := strings.Cut(tc.selector, ":")
			turn := 0
			requests := 0
			client := &http.Client{Transport: cacheProviderTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				if provider == "anthropic" {
					key := r.Header.Get("X-Api-Key")
					if tc.rotateSecondTurn && turn == 1 && key == tc.apiKeys[0] {
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Status:     "401 Unauthorized",
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"authentication_error","message":"invalid key"}}`)),
							Request:    r,
						}, nil
					}
					wantKey := "test-anthropic-key"
					if len(tc.apiKeys) > 0 {
						wantKey = tc.apiKeys[len(tc.apiKeys)-1]
						if turn == 0 {
							wantKey = tc.apiKeys[0]
						}
					}
					if key != wantKey {
						t.Errorf("unexpected provider credential on turn %d", turn)
					}
					if gotBearer := r.Header.Get("Authorization") != ""; gotBearer != tc.anthropicBearer {
						t.Errorf("unexpected bearer authentication on turn %d", turn)
					}
				}
				var input, read, write int
				switch turn {
				case 0:
					input, read = 1_000, 99_000
				case 1:
					input, read, write = 1_000, 69_000, 30_000
				default:
					return nil, fmt.Errorf("unexpected provider request")
				}
				turn++
				contentType := "application/vnd.amazon.eventstream"
				var body io.Reader
				if provider == "bedrock" {
					wantAuth := "AWS4-HMAC-SHA256"
					if tc.bearer {
						wantAuth = "Bearer "
					}
					if !strings.HasPrefix(r.Header.Get("Authorization"), wantAuth) {
						t.Errorf("request was not authorized with %s", wantAuth)
					}
					body = bedrockCacheResponse(t, fmt.Sprintf(`"inputTokens":%d,"cacheReadInputTokens":%d,"cacheWriteInputTokens":%d`, input, read, write))
				} else {
					contentType = "text/event-stream"
					body = strings.NewReader(fmt.Sprintf(anthropicCacheResponse, input, read, write))
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(body), Request: r}, nil
			})}
			var be execbackend.Backend
			if provider == "bedrock" {
				cfg := bedrock.Config{Region: "us-east-1", HTTPClient: client}
				if tc.static {
					cfg.AccessKeyID, cfg.SecretAccessKey = "test-static-key", "test-static-secret"
				}
				if tc.customEndpoint {
					cfg.BaseEndpoint = "https://bedrock.example.test"
				}
				be = bedrock.NewWithContext(t.Context(), cfg)
			} else {
				cfg := anthropicmessages.Config{
					BaseURL:       "https://api.anthropic.com",
					APIKey:        "test-anthropic-key",
					HTTPClient:    client,
					SDKMaxRetries: new(int),
				}
				if len(tc.apiKeys) > 0 {
					cfg.APIKey = tc.apiKeys[0]
					cfg.APIKeys = tc.apiKeys
				}
				be = anthropicmessages.NewBackend(cfg)
			}
			ex.Backends = map[string]execbackend.Backend{provider: be}
			ctx := scope.WithScope(t.Context(), factsE2EScope())
			first := &aipapi.Call{
				Route:    aipapi.RouteIntent{Selector: tc.selector},
				Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("start")}}},
			}
			call := first
			for turn := range 2 {
				if turn > 0 {
					call = continuedStructuralCall(first, tc.selector, nil)
				}
				stream, err := ex.Execute(ctx, call)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := aipapi.Collect(ctx, stream); err != nil {
					t.Fatal(err)
				}
			}
			requireEconomicsCounter(t, reg, "eligible_sample", 2)
			requireEconomicsCounter(t, reg, "cache_domain_unknown", tc.wantUnknown)
			requireEconomicsCounter(t, reg, "cache_domain_changed", tc.wantChanged)
			requireEconomicsCounter(t, reg, "suspected_partial_cache_regression", tc.wantAlerts)
			requireEconomicsCounter(t, reg, "large_cache_write_event", tc.wantAlerts)
			if provider == "anthropic" {
				wantRequests := 2
				if tc.rotateSecondTurn {
					wantRequests = 3
				}
				if requests != wantRequests {
					t.Fatalf("provider requests = %d, want %d", requests, wantRequests)
				}
			}
		})
	}
}

func TestBedrockCacheUsage_BillingProjection(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	for _, tc := range []struct {
		name, wire  string
		read, write usageevidence.Quantity
		inclusive   int
	}{
		{
			"read", `"cacheReadInputTokens":99000,"cacheWriteInputTokens":0`,
			usageevidence.Quantity{Value: 99_000, Present: true},
			usageevidence.Quantity{Present: true},
			100_000,
		},
		{
			"initial write", `"cacheReadInputTokens":0,"cacheWriteInputTokens":99000`,
			usageevidence.Quantity{Present: true},
			usageevidence.Quantity{Value: 99_000, Present: true},
			100_000,
		},
		{
			"read and write", `"cacheReadInputTokens":69000,"cacheWriteInputTokens":30000`,
			usageevidence.Quantity{Value: 69_000, Present: true},
			usageevidence.Quantity{Value: 30_000, Present: true},
			100_000,
		},
		{
			"omitted read", `"cacheWriteInputTokens":99000`,
			usageevidence.Quantity{},
			usageevidence.Quantity{Value: 99_000, Present: true},
			100_000,
		},
		{
			"omitted write", `"cacheReadInputTokens":99000`,
			usageevidence.Quantity{Value: 99_000, Present: true},
			usageevidence.Quantity{},
			100_000,
		},
		{
			"omitted both", "",
			usageevidence.Quantity{},
			usageevidence.Quantity{},
			1_000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `"inputTokens":1000`
			if tc.wire != "" {
				wire += "," + tc.wire
			}
			body := bedrockCacheResponse(t, wire)
			client := &http.Client{Transport: cacheProviderTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}, Body: io.NopCloser(body)}, nil
			})}
			ex := runtime.TestExecutor()
			var err error
			ex.Store, err = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			ex.Backends = map[string]execbackend.Backend{"bedrock": bedrock.NewWithContext(t.Context(), bedrock.Config{
				Region: "us-east-1", AccessKeyID: "test-static-key", SecretAccessKey: "test-static-secret", HTTPClient: client,
			})}
			ex.BillingIdentity.StoreID = func(context.Context) string { return "bedrock-test-store" }
			legs := make(chan usageevidence.CallLegUsageRecord, 2)
			ex.BillingLegObserver = runtime.BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
				select {
				case legs <- record:
				default:
					t.Error("unexpected extra billing leg")
				}
			})
			ctx := scope.WithScope(t.Context(), factsE2EScope())
			stream, err := ex.Execute(ctx, &aipapi.Call{
				Route:    aipapi.RouteIntent{Selector: "bedrock:us.anthropic.claude-sonnet-4-6"},
				Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			collected, err := aipapi.Collect(ctx, stream)
			if err != nil {
				t.Fatal(err)
			}
			if got := collected.InclusiveInputTokens(); got != tc.inclusive {
				t.Errorf("inclusive input = %d, want %d (from reported components only)", got, tc.inclusive)
			}
			select {
			case leg := <-legs:
				if evidence := leg.Evidence; evidence.InputTokens != (usageevidence.Quantity{Value: 1_000, Present: true}) ||
					evidence.CacheReadTokens != tc.read || evidence.CacheWriteTokens != tc.write {
					t.Fatalf("billing input = %+v, read = %+v, write = %+v", evidence.InputTokens, evidence.CacheReadTokens, evidence.CacheWriteTokens)
				}
				want := map[string]string{metering.ComponentInputToken: "1000"}
				if tc.read.Present {
					want[metering.ComponentCacheReadInputToken] = strconv.FormatInt(tc.read.Value, 10)
				}
				if tc.write.Present {
					want[metering.ComponentCacheWriteInputToken] = strconv.FormatInt(tc.write.Value, 10)
				}
				got := make(map[string]string)
				for _, obs := range leg.Observations {
					if obs.Acquisition != metering.AcquisitionProviderResponse {
						continue
					}
					for _, m := range obs.Measures {
						if m.Key.Direction != metering.DirectionInput {
							continue
						}
						if _, exists := got[m.Key.Component]; exists || m.Value == nil || m.Value.Scale != 0 {
							t.Fatalf("invalid or repeated provider measure: %+v", m)
						}
						got[m.Key.Component] = m.Value.Coefficient
					}
				}
				if !maps.Equal(got, want) {
					t.Fatalf("billing provider measures = %v, want %v", got, want)
				}
				if len(legs) != 0 {
					t.Fatal("billing leg projected more than once")
				}
			default:
				t.Fatal("billing leg was not projected")
			}
		})
	}
}

func requireEconomicsCounter(t *testing.T, reg *prometheus.Registry, outcome string, want int) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "aip_prompt_cache_economics_total" {
			continue
		}
		for _, metric := range family.Metric {
			if metric.Label[0].GetValue() == outcome {
				if got := metric.GetCounter().GetValue(); got != float64(want) {
					t.Fatalf("%s = %v, want %d", outcome, got, want)
				}
				return
			}
		}
	}
	if want != 0 {
		t.Fatalf("%s missing, want %d", outcome, want)
	}
}

func bedrockCacheResponse(t *testing.T, counts string) *bytes.Buffer {
	t.Helper()
	var body bytes.Buffer
	enc := eventstream.NewEncoder()
	for _, frame := range [][2]string{
		{"messageStart", `{"role":"assistant"}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"ok"}}`},
		{"contentBlockStop", `{"contentBlockIndex":0}`},
		{"messageStop", `{"stopReason":"end_turn"}`},
		{"metadata", `{"metrics":{"latencyMs":1},"usage":{"outputTokens":1,` + counts + `}}`},
	} {
		if err := enc.Encode(&body, eventstream.Message{
			Headers: eventstream.Headers{
				{Name: ":message-type", Value: eventstream.StringValue("event")},
				{Name: ":event-type", Value: eventstream.StringValue(frame[0])},
				{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			},
			Payload: []byte(frame[1]),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return &body
}

const anthropicCacheResponse = `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`
