package ledgerstore

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/infra/controlplane/ledgerstore/contract"
	"github.com/aiproxer/aiproxer/internal/infra/controlplane/observers"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/stretchr/testify/require"
)

type optionalUsageParityClock struct{}

func (optionalUsageParityClock) Now() time.Time { return contract.FixedTime.Add(2 * time.Minute) }

func verifyOptionalUsageDurableParity(t *testing.T, open func(*testing.T) *DurableStore) {
	for _, mode := range []string{"inline", "deferred"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := open(t)
			status := controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingRequiredPreWork})
			recorder := controlplane.NewRecorderService(store, status, controlplane.RecorderConfig{Policy: cp.RecordingRequiredPreWork, Required: []cp.Category{cp.CategoryAuth}, Clock: optionalUsageParityClock{}})
			normalizer := controlplane.NewNormalizer(optionalUsageParityClock{}, cp.SourceRef{Name: "usage-parity", Version: "v1"}, controlplane.NewScopeFlattener())
			raw := usage.Event{
				TraceID: "usage-parity-trace", SessionID: "usage-parity-session", ALegID: "usage-parity-leg", BLegID: "usage-parity-attempt",
				AttemptSeq: 1, FrontendID: "fixture-frontend", BackendID: "fixture-backend", Model: "fixture-model", RecordedAt: contract.FixedTime.Add(time.Minute),
				InputTokens: 11, OutputTokens: 3, TotalTokens: 14,
				Scope: scope.PrincipalScopeView{SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient, PrincipalID: scope.Known("usage-parity-principal"), TenantID: scope.Known(""), Roles: []string{"test-role"}},
			}
			want, err := normalizer.FromUsage(raw)
			require.NoError(t, err)
			required := contractEvent()
			recorded, err := recorder.Record(ctx, required)
			require.NoError(t, err)
			require.NotEmpty(t, recorded.ID.StoreID)
			var observer usage.Observer = observers.NewUsageObserverAdapter(observers.UsageObserverAdapterConfig{Normalizer: normalizer, Recorder: recorder})
			var service *observers.OptionalUsageService
			if mode == "deferred" {
				service = observers.StartOptionalUsageService(ctx, recorder, status, nil, nil)
				t.Cleanup(func() {
					join, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					require.NoError(t, service.Drain(join))
				})
				observer = service.Observer(normalizer)
			}
			for range 2 {
				require.NoError(t, observer.OnUsage(ctx, raw))
			}
			if service != nil {
				require.NoError(t, service.Drain(ctx))
			}
			page, err := store.Events(ctx, cp.EventQuery{Limit: 10})
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			got := map[cp.Category]cp.Event{}
			for _, event := range page.Items {
				got[event.Category] = event
			}
			row := got[cp.CategoryUsage]
			require.Equal(t, want.SourceEventKey, row.SourceEventKey)
			require.Equal(t, want.Correlation, row.Correlation)
			require.Equal(t, want.Scope, row.Scope)
			require.True(t, want.OccurredAt.Equal(row.OccurredAt))
			require.True(t, want.RecordedAt.Equal(row.RecordedAt))
			require.Equal(t, want.Usage(), row.Usage())
			auth := got[cp.CategoryAuth]
			require.Equal(t, recorded.ID, auth.ID)
			require.Equal(t, required.SourceEventKey, auth.SourceEventKey)
			require.Equal(t, required.Correlation, auth.Correlation)
			require.Equal(t, required.Scope, auth.Scope)
			require.Equal(t, required.Detail, auth.Detail)
			require.Equal(t, cp.CapabilityReady, status.Snapshot().State)
		})
	}
}
