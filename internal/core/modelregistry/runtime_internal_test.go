package modelregistry

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"golang.org/x/sync/semaphore"
)

func TestInventoryPublicationSupersedesStagingFence(t *testing.T) {
	const backend = "backend"
	old := BackendModel{BackendID: backend, Kind: "test", CanonicalID: "provider/old", NativeID: "old"}
	next := BackendModel{BackendID: backend, Kind: "test", CanonicalID: "provider/next", NativeID: "next"}
	rt := NewRuntime(RuntimeConfig{})
	rt.admission[backend] = semaphore.NewWeighted(inventoryAdmissionPermits)
	publication := func(revision uint64, row BackendModel) *published {
		reg, err := newRegistryFromValidatedBackendModels([]BackendModel{row})
		if err != nil {
			t.Fatal(err)
		}
		return &published{
			revision: revision,
			reg:      reg,
			accepted: map[string]map[string]modelinventory.Model{
				backend: {row.NativeID: {CanonicalID: row.CanonicalID, NativeID: row.NativeID}},
			},
		}
	}
	admit := func(model string, want error) {
		t.Helper()
		release, err := rt.AcquireBackendAdmission(t.Context(), backend, model)
		if release != nil {
			release()
		}
		if !errors.Is(err, want) {
			t.Fatalf("admit %q: got %v, want %v", model, err, want)
		}
	}

	rt.published.Store(publication(1, old))
	rt.staged.Store(backend, stagedAllowlist{revision: 2, safeModels: map[string]struct{}{"old": {}}})
	admit("old", nil)
	admit("next", ErrBackendInventorySuspended)

	// Pause at the publication store: the staged record has not been deleted.
	rt.published.Store(publication(2, next))
	rows, ok := rt.BoundView().Lookup(next.CanonicalID)
	if !ok || len(rows) != 1 {
		t.Fatalf("newly published model unavailable in bound view: %v", rows)
	}
	admit(rows[0].NativeID, nil)

	// A later transaction still fences its own staged rows.
	rt.staged.Store(backend, stagedAllowlist{revision: 3, safeModels: map[string]struct{}{"next": {}}})
	admit("next", nil)
	admit("future", ErrBackendInventorySuspended)
}

func TestRefreshFailureError_nilErr(t *testing.T) {
	t.Parallel()

	var e refreshFailureError
	if got := e.Error(); got != "modelregistry: refresh failure" {
		t.Fatalf("Error() = %q, want modelregistry: refresh failure", got)
	}
	if e.Unwrap() != nil {
		t.Fatalf("Unwrap() = %v, want nil", e.Unwrap())
	}

	wrapped := refreshFailureError{category: RefreshFailureFetch, err: errors.New("boom")}
	if got := wrapped.Error(); got != "boom" {
		t.Fatalf("Error() = %q, want boom", got)
	}
	if !errors.Is(wrapped, wrapped.err) {
		t.Fatalf("errors.Is failed for wrapped err")
	}
}
