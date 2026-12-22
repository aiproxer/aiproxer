package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
)

type catalogCaptureObserverFactory struct {
	catalogs [][]aipapi.ToolDef
	knowns   []bool
}

func (*catalogCaptureObserverFactory) ID() string { return "catalog-capture" }
func (*catalogCaptureObserverFactory) Order() int { return 0 }
func (*catalogCaptureObserverFactory) FailureMode() sdkhooks.FailureMode {
	return sdkhooks.FailOpen
}

func (f *catalogCaptureObserverFactory) Open(ctx context.Context, _ response.StreamMeta, _ response.Services) (response.StreamObserver, error) {
	catalog, known := extensions.EffectiveToolCatalogFromContext(ctx)
	f.catalogs = append(f.catalogs, catalog)
	f.knowns = append(f.knowns, known)
	return nil, nil
}

func openCatalogCaptureObservation(t *testing.T, attempt *attemptSession) *catalogCaptureObserverFactory {
	t.Helper()
	factory := &catalogCaptureObserverFactory{}
	p := newResponsePipeline()
	p.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
		FeaturePlanes: freezeBundle(testFeatureBundle{
			StreamObserverFactories: []response.StreamObserverFactory{factory},
		}),
	})
	if err := p.openFinalStreamObservation(context.Background(), recvTurnFacts{}, attempt, execctx.Views{}, false, false); err != nil {
		t.Fatalf("open final stream observation: %v", err)
	}
	if len(factory.knowns) != 1 {
		t.Fatalf("observer opens = %d, want 1", len(factory.knowns))
	}
	return factory
}

func TestOpenFinalStreamObservation_OmitsCatalogForAttemptWithoutCatalogState(t *testing.T) {
	t.Parallel()
	attempt := newAttemptSession(attemptSessionInput{finalStreamObs: &extensions.FinalStreamObservationSession{}})
	factory := openCatalogCaptureObservation(t, attempt)
	if factory.knowns[0] {
		t.Fatalf("catalog attached for attempt without runtime catalog state: catalog=%v known=%v, want known=false", factory.catalogs[0], factory.knowns[0])
	}
}

func TestOpenFinalStreamObservation_OmitsCatalogAfterSidebandDiscard(t *testing.T) {
	t.Parallel()
	attempt := newAttemptSession(attemptSessionInput{finalStreamObs: &extensions.FinalStreamObservationSession{}})
	attempt.effectiveToolCatalog = []aipapi.ToolDef{{Name: "read_file"}}
	attempt.effectiveToolCatalogKnown = true
	attempt.discardSidebandState()
	factory := openCatalogCaptureObservation(t, attempt)
	if factory.knowns[0] {
		t.Fatalf("catalog attached after discard: catalog=%v known=%v, want known=false", factory.catalogs[0], factory.knowns[0])
	}
}

func TestOpenFinalStreamObservation_PreservesKnownEmptyCatalog(t *testing.T) {
	t.Parallel()
	attempt := newAttemptSession(attemptSessionInput{finalStreamObs: &extensions.FinalStreamObservationSession{}})
	attempt.effectiveToolCatalog = []aipapi.ToolDef{}
	attempt.effectiveToolCatalogKnown = true
	factory := openCatalogCaptureObservation(t, attempt)
	if !factory.knowns[0] || len(factory.catalogs[0]) != 0 {
		t.Fatalf("known empty catalog lost: catalog=%v known=%v, want (empty, true)", factory.catalogs[0], factory.knowns[0])
	}
}
