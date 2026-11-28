package runtime

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

// Anthropic manual thinking requires its budget to be below max_tokens.
// https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01
func TestGenerationControlsRespectFinalOutputClamp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		policy        config.ProtocolCompatibility
		previewCap    int
		accountingCap int64
		wantReject    bool
	}{
		{name: "degrade", policy: config.ProtocolDegrade, previewCap: 512},
		{name: "reject before counting", policy: config.ProtocolReject, previewCap: 512, wantReject: true},
		{name: "accounting clamp", policy: config.ProtocolReject, previewCap: 1536, accountingCap: 512, wantReject: true},
		{name: "preserve", policy: config.ProtocolReject, previewCap: 1536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			var opened []aipapi.GenerationOptions
			ex := TestExecutor()
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			require.NoError(t, err)
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			ex.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			ex.ProtocolCompatibility = tc.policy
			var counts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/messages/count_tokens" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				counts.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			ex.Preflight = accountingpreflight.NewChecker(thinkingProviderCounter{url: upstream.URL, client: upstream.Client()}, accountingpreflight.Config{
				Enabled: true, Mode: accountingpreflight.ModeStrict,
				MaxOutputTokens:      tc.accountingCap,
				ClampMaxOutputTokens: tc.accountingCap > 0,
			})
			clamp := &previewClampProvider{id: "max-output", clampValue: int64(tc.previewCap)}
			ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
				ID: clamp.id, Class: authoritycoord.AttemptPriorityHardSpend, Provider: clamp, Strength: authority.StrengthRequired,
			}}}
			ex.Backends = map[string]execbackend.Backend{
				"target": {
					Caps:                    aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					EnforcesMaxOutputTokens: true,
					ResolveGenerationControlSupport: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) execbackend.GenerationControlSupport {
						o := call.Options
						return execbackend.GenerationControlSupport{Thinking: o.Thinking == nil || o.Thinking.BudgetTokens < int64(*o.MaxOutputTokens)}
					},
					Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opened = append(opened, call.Options)
						return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
					},
				},
			}
			maxOutput := 2048
			call := &aipapi.Call{
				Route:    aipapi.RouteIntent{Selector: "target:claude-sonnet-4-6"},
				Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("fixture prompt")}}},
				Options: aipapi.GenerationOptions{
					MaxOutputTokens: &maxOutput,
					Thinking:        &aipapi.ThinkingControl{Mode: aipapi.ThinkingEnabled, BudgetTokens: 1024},
				},
			}

			stream, err := ex.Execute(t.Context(), call)
			if tc.wantReject {
				var rejection *aipapi.RejectError
				require.ErrorAs(t, err, &rejection)
				require.Contains(t, rejection.Reason, "thinking")
				require.Empty(t, opened)
				require.Zero(t, clamp.admitCalls.Load(), "an incompatible attempt must not reserve exposure")
				if tc.accountingCap > 0 {
					require.Positive(t, counts.Load(), "accounting remains authoritative for the final output cap")
				} else {
					require.Zero(t, counts.Load(), "known incompatible preview must reject before upstream counts")
				}
				require.NotContains(t, logs.String(), "protocol_field_degraded")
				return
			}
			require.NoError(t, err)
			_, err = aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			require.Len(t, opened, 1)
			require.Positive(t, counts.Load(), "accepted attempts still require accounting")
			require.Equal(t, tc.previewCap, *opened[0].MaxOutputTokens)
			if tc.name == "preserve" {
				require.Equal(t, call.Options.Thinking, opened[0].Thinking)
				require.NotContains(t, logs.String(), "protocol_field_degraded")
				return
			}
			require.Nil(t, opened[0].Thinking)
			require.Equal(t, 1, strings.Count(logs.String(), `"msg":"protocol_field_degraded"`))
			require.Contains(t, logs.String(), `"field":"thinking"`)
			require.NotContains(t, logs.String(), "fixture prompt")
			require.EqualValues(t, 1024, call.Options.Thinking.BudgetTokens)
			require.Equal(t, 2048, *call.Options.MaxOutputTokens)
		})
	}
}

type thinkingProviderCounter struct {
	url    string
	client *http.Client
}

func (c thinkingProviderCounter) CountCall(ctx context.Context, _ accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/messages/count_tokens", nil)
	if err != nil {
		return accountingapp.CountResult{}, err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return accountingapp.CountResult{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusNoContent {
		return accountingapp.CountResult{}, fmt.Errorf("provider count status: %d", res.StatusCode)
	}
	return accountingapp.CountResult{InputTokens: 1, TotalTokens: 1}, nil
}
