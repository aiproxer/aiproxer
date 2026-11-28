package modelregistry

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// GuardBackendOpens holds inventory admission through a canonical or wire open,
// but not for the stream's lifetime. Call it before exposing the backend map.
func (r *Runtime) GuardBackendOpens(backends map[string]execbackend.Backend) {
	for _, inv := range r.cfg.Inventories {
		if _, ok := inv.Provider.(modelinventory.AcceptedInventory); !ok {
			continue
		}
		id := inv.BackendID
		be := backends[id]
		if open := be.Open; open != nil {
			be.Open = func(ctx context.Context, call aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				release, err := r.AcquireBackendAdmission(ctx, id, candidate.Primary.WireModel())
				if err != nil {
					return nil, err
				}
				defer release()
				return open(ctx, call, candidate)
			}
		}
		if wire := be.AsWireOpener(); wire != nil {
			be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
				release, err := r.AcquireBackendAdmission(ctx, id, req.Candidate.Primary.WireModel())
				if err != nil {
					return nil, err
				}
				defer release()
				return wire.OpenWire(ctx, req)
			}
		}
		backends[id] = be
	}
}
