package runtimebundle

import (
	"net/http"
	"testing"

	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// TestNativeRoutesForGeneration_ProcessSnapshot proves the public contribution
// survives generation compilation as a defensive process-owned snapshot.
func TestNativeRoutesForGeneration_ProcessSnapshot(t *testing.T) {
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	routes := []httpcontract.NativeRoute{{
		Method: http.MethodPost, Pattern: "/v1/batches", OwnerID: "native-batch", Handler: handler,
	}}
	cand := &candidateAssembly{process: candidateProcessRefs{ps: &ProcessServices{
		opts: &BuildOptions{Production: ProductionOptions{NativeRoutes: routes}},
	}}}

	got := nativeRoutesForGeneration(cand)
	if len(got) != 1 || got[0].Pattern != "/v1/batches" || got[0].OwnerID != "native-batch" {
		t.Fatalf("projected routes = %+v", got)
	}
	got[0].Pattern = "/v1/changed"
	if routes[0].Pattern != "/v1/batches" || nativeRoutesForGeneration(cand)[0].Pattern != "/v1/batches" {
		t.Fatal("projection did not defensively copy the caller-owned route slice")
	}
	cand.process.ps = nil
	if got := nativeRoutesForGeneration(cand); got != nil {
		t.Fatalf("no-process projection = %+v, want nil", got)
	}
}
