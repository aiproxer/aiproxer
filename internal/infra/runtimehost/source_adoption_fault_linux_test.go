//go:build linux && configsource_faulttest

package runtimehost

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

type publicationFaultSource struct {
	*configsource.FixedSource
	closes   atomic.Int32
	snapshot configsource.SourceSnapshot
}

func (s *publicationFaultSource) ReadStable(ctx context.Context, active *configsource.ActiveSourceVersion) (configsource.SourceSnapshot, configsource.AtomicResult, error) {
	snapshot, result, err := s.FixedSource.ReadStable(ctx, active)
	snapshot.SetCloseFault(func(f *os.File) error {
		s.closes.Add(1)
		return f.Close()
	})
	s.snapshot = snapshot
	return snapshot, result, err
}

func TestPublication_UnknownShutdownOwnsSourceUntilResolution(t *testing.T) {
	for _, outcome := range []PublicationOutcome{PublicationCommitted, PublicationRolledBack, PublicationUnknown} {
		t.Run(map[PublicationOutcome]string{PublicationCommitted: "commit", PublicationRolledBack: "rollback", PublicationUnknown: "terminal"}[outcome], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			var oldCloses atomic.Int32
			active, slot, fixed, err := configsource.LoadCloseFaultBaseline(path, func(f *os.File) error { oldCloses.Add(1); return f.Close() })
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = slot.Close(context.Background()) }()
			if !active.RequiresLease() {
				t.Fatal("fault lane requires retained Linux source")
			}
			source := &publicationFaultSource{FixedSource: fixed}
			m := NewManager(4, nil)
			if err := m.Publish(m.Prepare("old")); err != nil {
				t.Fatal(err)
			}
			candidatePlane := newRunnerFakePlane(nil)
			eff := runnerBaseEffective("candidate", 2)
			c, err := NewCoordinator(CoordinatorDeps{
				Source: source, Manager: m, ActiveSource: active, ActiveSourceOwner: slot, ActiveEffective: runnerBaseEffective("old", 1),
				Loader: FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) { return eff, nil }),
				Compile: FuncCompiler(func(context.Context, *config.Config, map[string]int) (PublishedRequestPlane, error) {
					return candidatePlane, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			accepts, resolves := 0, 0
			m.SetPublicationAcceptance(publicationFake{
				accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
					accepts++
					for _, mu := range []*sync.Mutex{&m.mu, &c.gate.mu, &c.state.mu} {
						if !mu.TryLock() {
							t.Fatal("lifecycle mutex held through acceptance I/O")
						}
						mu.Unlock()
					}
					return PublicationReceipt{}, nil
				},
				resolve: func(context.Context, string) (PublicationReceipt, error) {
					resolves++
					return PublicationReceipt{Outcome: outcome}, nil
				},
			})
			if err := os.WriteFile(path+".new", []byte("candidate"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
			res := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
			if res.ReasonCategory != "publication-unknown" || !c.Status().Busy {
				t.Fatalf("unknown not retained: %+v", res)
			}
			// The snapshot copy now has no owner; its metadata still permits a
			// borrow while the reservation owns the actual candidate source.
			pendingVersion, empty := source.snapshot.TakeBaseline()
			if !empty.IsEmpty() {
				t.Fatal("source snapshot retained duplicate close authority")
			}
			borrow, err := pendingVersion.Borrow()
			if err != nil {
				t.Fatalf("unknown lost candidate source: %v", err)
			}
			borrow.Release()
			c.BeginShutdown()
			if oldCloses.Load() != 0 || source.closes.Load() != 0 || candidatePlane.closeCalls.Load() != 0 {
				t.Fatal("shutdown finalized source before receipt resolution")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := c.WaitForIdle(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("unknown shutdown was idle: %v", err)
			}
			if outcome == PublicationUnknown {
				if err := m.ClosePendingPublication(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				if outcome == PublicationCommitted {
					borrow, err = pendingVersion.Borrow()
					if err != nil {
						t.Fatal(err)
					}
				}
				err = m.ResolvePublication(t.Context())
				if outcome == PublicationRolledBack && !errors.Is(err, ErrPublicationUnavailable) {
					t.Fatalf("rollback: %v", err)
				}
				if outcome == PublicationCommitted {
					if err != nil || c.state.activeEff != eff {
						t.Fatalf("accepted source not adopted: %v", err)
					}
					if err := c.WaitForIdle(ctx); !errors.Is(err, context.Canceled) {
						t.Fatalf("idle failed to join adopted source borrow: %v", err)
					}
					borrow.Release()
				}
			}
			if err := c.WaitForIdle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := m.ClosePendingPublication(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := m.ShutdownDetached(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := m.ResolvePublication(t.Context()); err != nil {
				t.Fatal(err)
			}
			if oldCloses.Load() != 1 || source.closes.Load() != 1 || candidatePlane.closeCalls.Load() != 1 || accepts != 1 {
				t.Fatalf("owner release counts old=%d pending=%d plane=%d accepts=%d resolves=%d", oldCloses.Load(), source.closes.Load(), candidatePlane.closeCalls.Load(), accepts, resolves)
			}
			if _, err := pendingVersion.Borrow(); err == nil {
				t.Fatal("terminal cleanup left source borrowable")
			}
		})
	}
}

type sourceAdoptionCommitPlane struct {
	startErr   error
	startPanic bool
	starts     atomic.Int32
	quiesces   atomic.Int32
	closes     atomic.Int32
}

func (*sourceAdoptionCommitPlane) Handler() http.Handler {
	return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
}

func (p *sourceAdoptionCommitPlane) StartPublished(context.Context) error {
	p.starts.Add(1)
	if p.startPanic {
		panic("private post-swap start failure")
	}
	return p.startErr
}

func (p *sourceAdoptionCommitPlane) Quiesce(context.Context) error {
	p.quiesces.Add(1)
	return nil
}

func (p *sourceAdoptionCommitPlane) Close() error {
	p.closes.Add(1)
	return nil
}

func TestCoordinator_PublishedStartFailureRetainsAdoptedSourceAndCanQuiesce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		startErr   error
		startPanic bool
	}{
		{name: "returned error", startErr: errors.New("private post-swap start failure")},
		{name: "panic", startPanic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initialPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(initialPath, []byte("version: accepted\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			injectedCloseErr := errors.New("private displaced-source close failure")
			var displacedCloses atomic.Int32
			activeSource, ownerSlot, source, err := configsource.LoadCloseFaultBaseline(initialPath, func(f *os.File) error {
				displacedCloses.Add(1)
				return errors.Join(f.Close(), injectedCloseErr)
			})
			if err != nil {
				t.Fatal(err)
			}
			if activeSource.HandleIdentity.Scheme != "linux-ext4-dev-ino-lease-v1" {
				_ = ownerSlot.Close(context.Background())
				t.Fatal("fault-tagged coordinator test requires a supported ext4 source")
			}
			defer func() { _ = ownerSlot.Close(context.Background()) }()

			replacementPath := filepath.Join(filepath.Dir(initialPath), "candidate.yaml")
			if err := os.WriteFile(replacementPath, []byte("version: candidate\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacementPath, initialPath); err != nil {
				t.Fatal(err)
			}

			manager := NewManager(8, nil)
			startup := manager.PrepareRequestPlane("startup", newRunnerFakePlane(nil))
			if err := manager.Publish(startup); err != nil {
				t.Fatal(err)
			}
			candidateEffective := runnerBaseEffective("fp-candidate", 2)
			var candidatePlane *sourceAdoptionCommitPlane
			var compileCalls atomic.Int32
			coordinator, err := NewCoordinator(CoordinatorDeps{
				Source: source,
				Loader: FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
					return candidateEffective, nil
				}),
				Compile: FuncCompiler(func(context.Context, *config.Config, map[string]int) (PublishedRequestPlane, error) {
					compileCalls.Add(1)
					candidatePlane = &sourceAdoptionCommitPlane{startErr: tc.startErr, startPanic: tc.startPanic}
					return candidatePlane, nil
				}),
				Manager: manager, Timeout: time.Second,
				ActiveEffective: runnerBaseEffective("fp-active", 1),
				ActiveSource:    activeSource, ActiveSourceOwner: ownerSlot,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !ownerSlot.IsEmpty() {
				t.Fatal("coordinator construction did not consume the startup owner slot")
			}

			published := coordinator.Reload(context.Background(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
			if published.Category != sdkreload.ResultPublished || published.ActiveGeneration != 2 {
				t.Fatalf("post-adoption start failure changed committed result: %+v", published)
			}
			if manager.Active() == nil || manager.Active().ID() != 2 {
				t.Fatalf("post-adoption start failure changed active generation: %v", manager.Active())
			}
			if status := coordinator.Status(); status.LastResult.Category != sdkreload.ResultPublished || status.LastSuccess.Category != sdkreload.ResultPublished {
				t.Fatalf("coordinator status lost Published truth: %+v", status)
			}
			if candidatePlane == nil || candidatePlane.starts.Load() != 1 {
				t.Fatalf("StartPublished calls=%v want once", candidatePlane)
			}
			coordinator.state.mu.Lock()
			adoptedSource := cloneActiveSource(coordinator.state.activeSource)
			adoptedEffective := coordinator.state.activeEff
			pairMatches := coordinator.state.activeSourceOwner.ValidFor(coordinator.state.activeSource)
			coordinator.state.mu.Unlock()
			if adoptedSource == nil || adoptedSource.HandleIdentity == activeSource.HandleIdentity ||
				adoptedEffective != candidateEffective || !pairMatches {
				t.Fatalf("committed source/effective/owner pair diverged: source=%+v effective=%p pairMatches=%t", adoptedSource, adoptedEffective, pairMatches)
			}
			if displacedCloses.Load() != 1 {
				t.Fatalf("displaced source close calls=%d want once despite its injected failure", displacedCloses.Load())
			}

			noop := coordinator.Reload(context.Background(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
			if noop.Category != sdkreload.ResultNoop || noop.ActiveGeneration != 2 {
				t.Fatalf("repeat read of the committed source did not remain a no-op: %+v", noop)
			}
			if compileCalls.Load() != 1 || candidatePlane.starts.Load() != 1 {
				t.Fatalf("post-swap work retried: compiles=%d starts=%d", compileCalls.Load(), candidatePlane.starts.Load())
			}

			coordinator.BeginShutdown()
			closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelClose()
			if err := coordinator.WaitForIdle(closeCtx); err != nil {
				t.Fatalf("source finalization after commit: %v", err)
			}
			if err := manager.ShutdownDetached(closeCtx); err != nil {
				t.Fatalf("quiesce/close after post-adoption failure: %v", err)
			}
			if !coordinator.state.activeSourceOwner.IsEmpty() {
				t.Fatal("shutdown retained the committed source owner")
			}
			if candidatePlane.quiesces.Load() != 1 || candidatePlane.closes.Load() != 1 {
				t.Fatalf("committed generation cleanup counts: quiesce=%d close=%d", candidatePlane.quiesces.Load(), candidatePlane.closes.Load())
			}
		})
	}
}

func TestPublication_ConfirmedRollbackClosesCandidateSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		var oldCloses atomic.Int32
		active, slot, fixed, err := configsource.LoadCloseFaultBaseline(path, func(f *os.File) error {
			oldCloses.Add(1)
			return f.Close()
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = slot.Close(context.Background()) }()
		source := &publicationFaultSource{FixedSource: fixed}
		m := NewManager(4, nil)
		old := m.Prepare("old")
		if err := m.Publish(old); err != nil {
			t.Fatal(err)
		}
		candidatePlane := newRunnerFakePlane(nil)
		c, err := NewCoordinator(CoordinatorDeps{
			Source: source, Manager: m, ActiveSource: active, ActiveSourceOwner: slot, ActiveEffective: runnerBaseEffective("old", 1),
			Loader: FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
				return runnerBaseEffective("candidate", 2), nil
			}),
			Compile: FuncCompiler(func(context.Context, *config.Config, map[string]int) (PublishedRequestPlane, error) {
				return candidatePlane, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		m.SetPublicationAcceptance(publicationFake{
			accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				return PublicationReceipt{Outcome: PublicationRolledBack}, nil
			},
		})
		if err := os.WriteFile(path+".new", []byte("candidate"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		res := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
		if res.ReasonCategory != "publication-unavailable" || c.Status().Busy || m.Active() != old {
			t.Fatalf("rollback did not preserve active generation and release attempt: %+v", res)
		}
		if oldCloses.Load() != 0 || source.closes.Load() != 1 || candidatePlane.closeCalls.Load() != 1 {
			t.Fatalf("rollback release counts old=%d candidate=%d plane=%d", oldCloses.Load(), source.closes.Load(), candidatePlane.closeCalls.Load())
		}
		if !m.publicationGate.TryAcquire(1) {
			t.Fatal("rollback retained the publication permit")
		}
		m.publicationGate.Release(1)
		c.BeginShutdown()
		if err := c.WaitForIdle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if oldCloses.Load() != 1 {
			t.Fatal("shutdown did not release the active source")
		}
		if err := m.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
