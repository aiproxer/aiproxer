package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	compatibleadmission "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/compatible"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/concurrencyauthority/leasestore"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/stretchr/testify/require"
)

// TestCompatibleAdmission_PermitOverloadMapsToConcurrencyLimit binds compatible
// admission saturation at the real Execute refusal boundary.
func TestCompatibleAdmission_PermitOverloadMapsToConcurrencyLimit(t *testing.T) {
	t.Parallel()
	reg, _, err := compatibleadmission.AttemptRegistration(compatibleadmission.Limits{"be": 1}, leasestore.NewMemory(leasestore.MemoryConfig{StoreID: "compatible-admission-test"}))
	if err != nil {
		t.Fatal(err)
	}
	coord := &authoritycoord.AttemptCoordinator{
		Slots: []authoritycoord.AttemptSlot{{
			ID: compatibleadmission.ProviderID, Provider: reg.Provider,
			Class: authoritycoord.AttemptPriorityQuotaRate, Strength: authority.StrengthRequired,
		}},
	}
	d, err := coord.Admit(context.Background(), authority.AttemptAdmission{
		RequestID: "req", AttemptID: "b1", BLegID: "b1", BackendID: "be",
		Lifecycle: metering.LifecycleBackendAttempt, Perspective: metering.PerspectiveOperator,
		Exposure: economics.ExposureBasis{
			Perspective: metering.PerspectiveOperator,
			Boundary:    metering.BoundaryBackendIngress,
			Lifecycle:   metering.LifecycleBackendAttempt,
		},
	})
	if err != nil || d.Kind != authority.DecisionAllow {
		t.Fatalf("first admit err=%v", err)
	}
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.AttemptCoordinator = coord
	var opens int
	ex.Backends = map[string]execbackend.Backend{"be": {
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opens++
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
		},
	}}
	newCall := func() *aipapi.Call {
		return &aipapi.Call{Route: aipapi.RouteIntent{Selector: "be:model"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}}}
	}
	for range 2 {
		stream, err := ex.Execute(t.Context(), newCall())
		require.Nil(t, stream)
		if err == nil || !aipapi.IsPolicyDenied(err) {
			t.Fatalf("execute = %v, want policy denial", err)
		}
		denial, ok := errors.AsType[*aipapi.LimitDenialError](err)
		require.True(t, ok, "compatible saturation must reach Execute as a typed refusal, not a test-local mapping")
		require.Equal(t, aipapi.LimitDenialDetails{
			Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency, Metric: aipapi.LimitMetricActiveRequests,
			Unit: aipapi.LimitUnitActiveRequests, Scope: aipapi.LimitScopeBackend,
		}, denial.Details())
		require.Zero(t, opens)
	}
	require.Empty(t, coord.Release(t.Context(), d.Stack))
	stream, err := ex.Execute(t.Context(), newCall())
	require.NoError(t, err)
	_, err = aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.Equal(t, 1, opens)
}
