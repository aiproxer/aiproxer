package runtimebundle

// The publisher prunes a generation once nothing can still reach it. That only
// happens if the production binder and terminal-done wiring cooperate: accepted
// durable work must own the generation, and its completion must release that
// ownership. This test exercises the shipped wiring (snapshotPendingBinder, the
// processor terminal callback, and the publisher registry) against a real
// durable store, so pruning is proven across the actual handoff.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/runtimegen"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

type binderTestClock struct{ at time.Time }

func (c binderTestClock) Now() time.Time { return c.at }

// binderRequestProvider is a minimal request authority used only to give the
// bound generation a real provider registration.
type binderRequestProvider struct{ id string }

func (p binderRequestProvider) Describe() authority.ProviderDescriptor {
	return authority.ProviderDescriptor{
		ID: p.id, Kind: authority.ProviderKindAuthority,
		Postures: []authority.StagePosture{{
			Stage: authority.StageRequestAdmit, Strength: authority.StrengthRequired,
			FailureBehavior: authority.FailureFailClosed,
		}},
	}
}

func (p binderRequestProvider) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle: p.id + "-h", Kind: authority.ReservationQuota,
			Quantity: &metering.Quantity{
				Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: 1, Present: true,
			},
		}},
	}, nil
}

func (p binderRequestProvider) SettleRequest(context.Context, authority.RequestSettlement) (authority.Settlement, error) {
	return authority.Settlement{}, nil
}

func (p binderRequestProvider) ReleaseRequest(context.Context, authority.RequestRelease) error {
	return nil
}

func compileBinderGeneration(t *testing.T, version, providerID string) *snapshotgen.ExecutableGeneration {
	t.Helper()
	gen, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID: "static", Version: version, State: economics.SnapshotReady,
		RequestRegistrations: []authority.RequestRegistration{{
			Descriptor: binderRequestProvider{id: providerID}.Describe(),
			Priority:   authority.RequestPriorityQuotaBudgetRate,
			Provider:   binderRequestProvider{id: providerID},
		}},
	})
	if err != nil {
		t.Fatalf("compile %s: %v", version, err)
	}
	return gen
}

// binderEffectProvider succeeds on invoke so one accepted row converges.
type binderEffectProvider struct {
	id      string
	invoked int
}

func (p *binderEffectProvider) ProviderID() string { return p.id }
func (p *binderEffectProvider) SupportedKinds() []sdk.WorkKind {
	return []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}
}
func (p *binderEffectProvider) Version() string { return "1" }
func (p *binderEffectProvider) Invoke(context.Context, terminalwork.WorkRecord, string) error {
	p.invoked++
	return nil
}

// TestSnapshotPendingBinder_DurableWorkKeepsGenerationUntilItDrains proves the
// production ownership handshake: the binder the bundle wires keeps a bound
// generation resolvable while recovery work is outstanding, blocks provider
// removal meanwhile, and lets a later publication prune it once the processor's
// terminal callback has cleared that ownership.
func TestSnapshotPendingBinder_DurableWorkKeepsGenerationUntilItDrains(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 11, 26, 11, 0, 0, 0, time.UTC)
	store, err := workstore.NewMemoryStore(workstore.MemoryConfig{
		StoreID: "binder-handoff",
		Now:     func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	pub := snapshotgen.NewPublisher()
	older := compileBinderGeneration(t, "binder-g1", "quota")
	if _, err := pub.PublishExecutable(older); err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	binder := snapshotPendingBinder{pub: pub}
	provider := &binderEffectProvider{id: "quota"}
	reg := terminalworkapp.NewRegistry()
	if err := reg.Register(provider); err != nil {
		t.Fatal(err)
	}

	processor, err := terminalworkapp.NewProcessor(store, reg, terminalworkapp.Config{
		OwnerID: "bundle", ClaimTTL: time.Minute, ClaimLimit: 4,
		Clock: binderTestClock{at: clock},
		OnTerminalDone: func(rec terminalwork.WorkRecord) {
			gid, cerr := strconv.ParseInt(strings.TrimSpace(rec.Versions.ExecutableGenerationID()), 10, 64)
			if cerr != nil || gid <= 0 {
				return
			}
			pub.ClearPendingWork(gid, rec.WorkID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	versions := terminalwork.BoundVersions{
		GenerationID: strconv.FormatInt(older.ID, 10),
		ProviderID:   "quota",
	}
	release, ok := binder.Bind("work-binder-1", versions)
	if !ok {
		t.Fatal("accepted durable work must own its generation")
	}
	if !older.HasPendingOwnership() {
		t.Fatal("generation must record pending ownership for accepted work")
	}

	rec := terminalwork.WorkRecord{
		WorkID:         "work-binder-1",
		SourceKey:      terminalwork.SourceKey{IdentityVersion: 1, Key: "sk-binder-1"},
		PayloadVersion: 1,
		Kind:           sdk.WorkKindSettleRequestProvider,
		State:          sdk.WorkStateIntent,
		ProviderID:     "quota",
		Lifecycle:      terminalwork.LifecycleCorrelation{RequestID: "req-binder", AttemptID: "a-1", TraceID: "t-1"},
		Versions:       versions,
		Payload:        []byte(`{}`),
	}
	if err := store.AppendIntent(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if err := store.PromotePending(context.Background(), terminalwork.PromotePendingCommand{WorkID: rec.WorkID, Now: clock}); err != nil {
		t.Fatal(err)
	}

	if _, err := pub.PublishExecutable(compileBinderGeneration(t, "binder-g2", "quota")); err != nil {
		t.Fatalf("publish g2: %v", err)
	}
	if pub.LookupExecutable(older.ID) != older {
		t.Fatal("outstanding durable work must keep the generation resolvable across a publication")
	}
	if pub.CanRemoveProvider("quota") {
		t.Fatal("outstanding durable work must block provider removal")
	}

	if err := processor.ProcessDue(context.Background()); err != nil {
		t.Fatalf("process due: %v", err)
	}
	if provider.invoked != 1 {
		t.Fatalf("provider invokes=%d want 1", provider.invoked)
	}
	if older.HasPendingOwnership() {
		t.Fatal("terminal completion must clear pending ownership through the wired callback")
	}
	if !pub.CanRemoveProvider("quota") {
		t.Fatal("drained work must stop blocking provider removal")
	}

	if _, err := pub.PublishExecutable(compileBinderGeneration(t, "binder-g3", "quota")); err != nil {
		t.Fatalf("publish g3: %v", err)
	}
	if got := pub.LookupExecutable(older.ID); got != nil {
		t.Fatalf("drained generation %d still resolves after publication: %+v", older.ID, got)
	}

	// Repeated release handles stay safe and cannot resurrect ownership.
	release()
	release()
	if older.HasPendingOwnership() {
		t.Fatal("repeated release handles must not resurrect ownership")
	}
}
