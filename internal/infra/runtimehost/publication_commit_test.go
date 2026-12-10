package runtimehost

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"gopkg.in/yaml.v3"
)

// errPublicationRefused is a stand-in for the generation-scoped publication
// checks (native binding) that must prevent a candidate from becoming active.
var errPublicationRefused = errors.New("publication refused")

// A refused candidate must never replace the process projection.
func TestGuardedManager_CommitAppliesAcceptedPlaneOnly(t *testing.T) {
	t.Parallel()
	refuse := false
	var m *Manager
	var committed []PublishedRequestPlane
	var activeAtCommit, activeAtRelease []*Generation
	m = NewGuardedManager(4, func(context.Context, PublishedRequestPlane) error {
		if refuse {
			return errPublicationRefused
		}
		return nil
	}, publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
		return PublicationReceipt{Outcome: PublicationCommitted, Commit: func(plane PublishedRequestPlane) func() {
			committed = append(committed, plane)
			activeAtCommit = append(activeAtCommit, m.Active())
			return func() { activeAtRelease = append(activeAtRelease, m.Active()) }
		}}, nil
	}})

	firstPlane := &attachTestPlane{}
	first := m.PrepareRequestPlane("first", firstPlane)
	if err := m.Publish(first); err != nil {
		t.Fatalf("publish first: %v", err)
	}
	if len(committed) != 1 || committed[0] != firstPlane {
		t.Fatalf("commit saw planes %v, want exactly the published plane", committed)
	}
	if activeAtCommit[0] != nil || m.Active() != first {
		t.Fatal("projection must install before the candidate becomes active")
	}
	if len(activeAtRelease) != 1 || activeAtRelease[0] != first {
		t.Fatal("projection must remain guarded until the candidate becomes active")
	}

	refuse = true
	refusedPlane := &attachTestPlane{}
	refused := m.PrepareRequestPlane("refused", refusedPlane)
	if err := m.Publish(refused); !errors.Is(err, errPublicationRefused) {
		t.Fatalf("publish refused candidate: %v", err)
	}
	if len(committed) != 1 {
		t.Fatalf("commit ran for a refused publication: planes %v", committed)
	}
	if m.Active() != first {
		t.Fatal("a refused publication changed the active generation")
	}
}

func TestWithActivePublication_NilCheckExcludesPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewGuardedManager(4, nil, nil)
		first := m.PrepareRequestPlane("first", &attachTestPlane{})
		if err := m.Publish(first); err != nil {
			t.Fatalf("publish first: %v", err)
		}
		next := m.PrepareRequestPlane("next", &attachTestPlane{})
		published := make(chan error, 1)
		err := m.WithActivePublication(t.Context(), func(plane PublishedRequestPlane) error {
			if plane != first.RequestPlane() {
				t.Error("admission did not receive the active plane")
			}
			go func() { published <- m.PublishContext(t.Context(), next) }()
			synctest.Wait()
			if m.Active() != first {
				t.Error("nil-check publication swapped the active plane while the admission callback was held")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("admission: %v", err)
		}
		if err := <-published; err != nil {
			t.Fatalf("publish after admission: %v", err)
		}
		if m.Active() != next {
			t.Fatal("publication did not complete after the admission released the gate")
		}
	})
}

// TestWithActivePublicationExcludesPublication pins the lock order the backend
// admin surface relies on: a durable admission holds the publication gate for the
// whole callback, so no publication (and therefore no publication commit) can
// interleave with it.
func TestWithActivePublicationExcludesPublication(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := NewGuardedManager(4, func(context.Context, PublishedRequestPlane) error { return nil }, nil)

	first := m.PrepareRequestPlane("first", &attachTestPlane{})
	if err := m.Publish(first); err != nil {
		t.Fatalf("publish first: %v", err)
	}

	ran := false
	err := m.WithActivePublication(ctx, func(plane PublishedRequestPlane) error {
		ran = true
		if plane != first.RequestPlane() {
			t.Errorf("admission plane %v is not the active plane", plane)
		}
		// A free gate would let a publication swap the plane under this callback.
		if m.publicationGate.TryAcquire(1) {
			m.publicationGate.Release(1)
			t.Error("publication gate was available during a durable admission")
		}
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("admission ran=%v err=%v", ran, err)
	}
	if !m.publicationGate.TryAcquire(1) {
		t.Fatal("publication gate was not released after the admission")
	}
	m.publicationGate.Release(1)
}

func (m *Manager) SetPublicationAcceptance(port PublicationAcceptance) { m.acceptance = port }

type publicationFake struct {
	accept  func(context.Context, PublicationRequest) (PublicationReceipt, error)
	resolve func(context.Context, string) (PublicationReceipt, error)
}

func (f publicationFake) Accept(ctx context.Context, req PublicationRequest) (PublicationReceipt, error) {
	return f.accept(ctx, req)
}

func (f publicationFake) Resolve(ctx context.Context, id string) (PublicationReceipt, error) {
	return f.resolve(ctx, id)
}

func TestPublication_ProjectionPrecedesAcquireVisibility(t *testing.T) {
	m := NewManager(4, nil)
	first := m.PrepareRequestPlane("prior", &attachTestPlane{})
	if err := m.Publish(first); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	m.SetPublicationAcceptance(publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
		return PublicationReceipt{Outcome: PublicationCommitted, Commit: func(PublishedRequestPlane) func() {
			close(entered)
			<-release
			return nil
		}}, nil
	}})
	next := m.PrepareRequestPlane("inherited-disable", &attachTestPlane{})
	done := make(chan error, 1)
	go func() { done <- m.Publish(next) }()
	<-entered
	lease, ok := m.Acquire()
	if !ok {
		close(release)
		<-done
		t.Fatal("prior plane unavailable during projection")
	}
	observed := lease.Generation()
	lease.Release()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if observed != first {
		t.Fatal("candidate became acquire-visible before inherited policy installation")
	}
	if m.Active() != next {
		t.Fatal("committed candidate did not publish")
	}
}

func TestPublication_AcceptanceOutcomes(t *testing.T) {
	for _, outcome := range []PublicationOutcome{PublicationRolledBack, PublicationUnknown, PublicationCommitted} {
		t.Run(map[PublicationOutcome]string{PublicationRolledBack: "rollback", PublicationUnknown: "unknown", PublicationCommitted: "committed"}[outcome], func(t *testing.T) {
			m := NewManager(4, nil)
			first := m.Prepare("first")
			if err := m.Publish(first); err != nil {
				t.Fatal(err)
			}
			calls, commits := 0, 0
			m.SetPublicationAcceptance(publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				calls++
				return PublicationReceipt{Outcome: outcome, Commit: func(PublishedRequestPlane) func() { commits++; return nil }}, errors.New("lost ack")
			}})
			next := m.Prepare("next")
			err := m.Publish(next)
			if calls != 1 {
				t.Fatalf("accept calls=%d, want 1", calls)
			}
			switch outcome {
			case PublicationCommitted:
				if err != nil || m.Active() != next || commits != 1 {
					t.Fatalf("committed acceptance rejected: err=%v active=%v commits=%d", err, m.Active(), commits)
				}
			case PublicationUnknown:
				if !errors.Is(err, ErrPublicationUnknown) || m.Active() != first || next.CloseCount() != 0 || commits != 0 {
					t.Fatalf("unknown lost ownership: err=%v active=%v closes=%d commits=%d", err, m.Active(), next.CloseCount(), commits)
				}
			case PublicationRolledBack:
				if !errors.Is(err, ErrPublicationUnavailable) || m.Active() != first || next.CloseCount() != 1 || commits != 0 {
					t.Fatalf("rollback changed publication: err=%v active=%v closes=%d commits=%d", err, m.Active(), next.CloseCount(), commits)
				}
			}
		})
	}
}

func TestPublication_NilValidatorStillExcludesSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewGuardedManager(4, nil, nil)
		first := m.Prepare("first")
		if err := m.Publish(first); err != nil {
			t.Fatal(err)
		}
		err := m.WithActivePublication(t.Context(), func(PublishedRequestPlane) error {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- m.PublishContext(ctx, m.Prepare("excluded")) }()
			synctest.Wait()
			select {
			case err := <-done:
				t.Errorf("publication bypassed nil-validator permit: %v", err)
			default:
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("blocked publication returned %v, want canceled", err)
				}
			}
			if m.Active() != first {
				t.Error("publication changed active inventory during admission")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublication_FallibleChecksPrecedeAcceptance(t *testing.T) {
	for _, stage := range []string{"validator", "retention", "shutdown", "cancel", "unprepared"} {
		t.Run(stage, func(t *testing.T) {
			m := NewGuardedManager(4, nil, nil)
			if err := m.Publish(m.Prepare("old")); err != nil {
				t.Fatal(err)
			}
			before := m.Active()
			candidate := m.Prepare("candidate")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch stage {
			case "validator":
				m.checkPublication = func(context.Context, PublishedRequestPlane) error { return errPublicationRefused }
			case "retention":
				m.maxRetained = 0
			case "shutdown":
				m.BeginShutdown()
			case "cancel":
				cancel()
			case "unprepared":
				candidate = m.BeginPrepare("candidate", nil)
			}
			calls := 0
			m.SetPublicationAcceptance(publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				calls++
				return PublicationReceipt{Outcome: PublicationCommitted}, nil
			}})
			if err := m.PublishContext(ctx, candidate); err == nil {
				t.Fatal("fallible check unexpectedly passed")
			}
			if calls != 0 || m.Active() != before {
				t.Fatalf("rejected check changed durable/local inventory: accepts=%d", calls)
			}
			if _, pending := m.PendingPublication(); pending {
				t.Fatal("rejected check left a reservation")
			}
			if stage != "unprepared" && candidate.CloseCount() != 1 {
				t.Fatalf("rejected candidate closes=%d", candidate.CloseCount())
			}
			if !m.publicationGate.TryAcquire(1) {
				t.Fatal("rejection leaked permit")
			}
			m.publicationGate.Release(1)
		})
	}
}

func TestPublication_CommitSurvivesCancellationShutdownAndRetention(t *testing.T) {
	m := NewManager(4, nil)
	if err := m.Publish(m.Prepare("old")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.SetPublicationAcceptance(publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
		if !m.mu.TryLock() {
			t.Fatal("manager mutex held through acceptance I/O")
		}
		m.maxRetained = 0
		m.mu.Unlock()
		m.BeginShutdown()
		cancel()
		return PublicationReceipt{Outcome: PublicationCommitted}, context.Canceled
	}})
	candidate := m.Prepare("accepted")
	if err := m.PublishContext(ctx, candidate); err != nil || m.Active() != candidate {
		t.Fatalf("irrevocable acceptance rejected: %v", err)
	}
	if err := m.ShutdownDetached(t.Context()); err != nil {
		t.Fatal(err)
	}
	if candidate.CloseCount() != 1 {
		t.Fatalf("accepted candidate closes=%d", candidate.CloseCount())
	}
}

func TestPublication_UnknownResolutionRetainsOneCandidate(t *testing.T) {
	for _, outcome := range []PublicationOutcome{PublicationCommitted, PublicationRolledBack, PublicationUnknown} {
		t.Run(map[PublicationOutcome]string{PublicationCommitted: "committed", PublicationRolledBack: "rollback", PublicationUnknown: "terminal"}[outcome], func(t *testing.T) {
			m := NewManager(4, nil)
			if err := m.Publish(m.Prepare("old")); err != nil {
				t.Fatal(err)
			}
			before := m.Active()
			accepts, resolves, commits := 0, 0, 0
			var operation string
			m.SetPublicationAcceptance(publicationFake{
				accept: func(_ context.Context, req PublicationRequest) (PublicationReceipt, error) {
					accepts++
					operation = req.OperationID
					return PublicationReceipt{}, errors.New("lost acknowledgement")
				},
				resolve: func(_ context.Context, id string) (PublicationReceipt, error) {
					resolves++
					if id != operation || id == "" {
						t.Errorf("resolution changed operation identity %q -> %q", operation, id)
					}
					if !m.mu.TryLock() {
						t.Fatal("manager mutex held through resolution I/O")
					}
					m.mu.Unlock()
					if resolves == 1 {
						return PublicationReceipt{}, nil
					}
					return PublicationReceipt{Outcome: outcome, Commit: func(PublishedRequestPlane) func() { commits++; return nil }}, errors.New("receipt read error")
				},
			})
			candidate := m.Prepare("pending")
			if err := m.Publish(candidate); !errors.Is(err, ErrPublicationUnknown) {
				t.Fatal(err)
			}
			req, ok := m.PendingPublication()
			if !ok || req.OperationID != operation || !m.HasOpenGenerations() {
				t.Fatal("unknown acceptance is not enumerable/owned")
			}
			if err := candidate.Discard(); !errors.Is(err, ErrIllegalTransition) {
				t.Fatalf("caller discarded reservation: %v", err)
			}
			if err := candidate.AttachRequestPlane(newRunnerFakePlane(nil)); !errors.Is(err, ErrIllegalTransition) {
				t.Fatalf("caller rebound reserved request plane: %v", err)
			}
			if err := candidate.Transition(GenFailed); !errors.Is(err, ErrIllegalTransition) {
				t.Fatalf("caller invalidated reserved swap: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := m.PublishContext(ctx, m.Prepare("excluded")); !errors.Is(err, context.Canceled) {
				t.Fatalf("pending permit bypass: %v", err)
			}
			if err := m.ResolvePublication(t.Context()); !errors.Is(err, ErrPublicationUnknown) || candidate.CloseCount() != 0 {
				t.Fatalf("unknown read discarded candidate: %v", err)
			}
			m.BeginShutdown()
			err := m.ResolvePublication(t.Context())
			switch outcome {
			case PublicationCommitted:
				if err != nil || m.Active() != candidate || commits != 1 {
					t.Fatalf("late commit rejected: %v commits=%d", err, commits)
				}
			case PublicationRolledBack:
				if !errors.Is(err, ErrPublicationUnavailable) || m.Active() != before || candidate.CloseCount() != 1 || commits != 0 {
					t.Fatalf("rollback: %v closes=%d", err, candidate.CloseCount())
				}
			case PublicationUnknown:
				if !errors.Is(err, ErrPublicationUnknown) {
					t.Fatal(err)
				}
				if err := m.ClosePendingPublication(t.Context()); err != nil {
					t.Fatal(err)
				}
				if candidate.CloseCount() != 1 || m.Active() != before || commits != 0 {
					t.Fatal("terminal cleanup changed active/durable state")
				}
			}
			if err := m.ClosePendingPublication(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := m.ResolvePublication(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, ok := m.PendingPublication(); ok || accepts != 1 || resolves != 2 {
				t.Fatalf("reservation replayed/leaked: accepts=%d resolves=%d", accepts, resolves)
			}
			if err := m.ShutdownDetached(t.Context()); err != nil {
				t.Fatal(err)
			}
			if candidate.CloseCount() != 1 {
				t.Fatalf("candidate released %d times", candidate.CloseCount())
			}
		})
	}
}

func TestPublication_DetachJoinsAdmittedAcceptance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(4, nil)
		old := m.Prepare("old")
		if err := m.Publish(old); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		m.SetPublicationAcceptance(publicationFake{accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
			close(entered)
			<-release
			return PublicationReceipt{Outcome: PublicationCommitted}, nil
		}})
		candidate := m.Prepare("admitted")
		published := make(chan error, 1)
		go func() { published <- m.Publish(candidate) }()
		<-entered
		m.BeginShutdown()
		detached := make(chan *Generation, 1)
		go func() { detached <- m.DetachActive() }()
		synctest.Wait()
		select {
		case <-detached:
			t.Fatal("detach bypassed admitted acceptance")
		default:
		}
		close(release)
		if err := <-published; err != nil {
			t.Fatal(err)
		}
		if got := <-detached; got != candidate {
			t.Fatalf("detached %v, want admitted candidate", got)
		}
		if err := m.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublication_SourceCompletionPrecedesPermitRelease(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		m := NewManager(4, nil)
		if unknown {
			m.SetPublicationAcceptance(publicationFake{
				accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
					return PublicationReceipt{}, nil
				},
				resolve: func(context.Context, string) (PublicationReceipt, error) {
					return PublicationReceipt{Outcome: PublicationCommitted}, nil
				},
			})
		}
		adopted := false
		candidate := m.Prepare("source-pair")
		post, pending, err := m.commitPublish(t.Context(), candidate, func(outcome PublicationOutcome) {
			if outcome != PublicationCommitted || m.Active() != candidate {
				t.Error("source completion did not follow accepted swap")
			}
			if m.publicationGate.TryAcquire(1) {
				m.publicationGate.Release(1)
				t.Error("publication permit released before source adoption")
			}
			if !m.mu.TryLock() {
				t.Fatal("source completion holds manager lifecycle mutex")
			}
			m.mu.Unlock()
			adopted = true
		})
		if unknown {
			if !errors.Is(err, ErrPublicationUnknown) {
				t.Fatal(err)
			}
			pending.handoff(nil)
			err = m.ResolvePublication(t.Context())
		} else {
			post.run()
		}
		if err != nil || !adopted {
			t.Fatalf("source completion lost: adopted=%t err=%v", adopted, err)
		}
		if !m.publicationGate.TryAcquire(1) {
			t.Fatal("completed adoption leaked permit")
		}
		m.publicationGate.Release(1)
		if err := m.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublication_ResolutionAndTerminalCloseJoinIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(4, nil)
		acceptEntered, acceptRelease := make(chan struct{}), make(chan struct{})
		resolveEntered, resolveRelease := make(chan struct{}), make(chan struct{})
		accepts, resolves := 0, 0
		m.SetPublicationAcceptance(publicationFake{
			accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				accepts++
				close(acceptEntered)
				<-acceptRelease
				return PublicationReceipt{}, nil
			},
			resolve: func(context.Context, string) (PublicationReceipt, error) {
				resolves++
				close(resolveEntered)
				<-resolveRelease
				return PublicationReceipt{Outcome: PublicationCommitted}, nil
			},
		})
		candidate := m.Prepare("pending")
		published, resolved, closed := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		go func() { published <- m.Publish(candidate) }()
		<-acceptEntered
		go func() { resolved <- m.ResolvePublication(t.Context()) }()
		synctest.Wait()
		if resolves != 0 {
			t.Fatal("resolved before original acceptance returned and transferred ownership")
		}
		close(acceptRelease)
		if err := <-published; !errors.Is(err, ErrPublicationUnknown) {
			t.Fatal(err)
		}
		<-resolveEntered
		m.BeginShutdown()
		go func() { closed <- m.ClosePendingPublication(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Fatalf("terminal cleanup bypassed resolver I/O: %v", err)
		default:
		}
		if candidate.CloseCount() != 0 {
			t.Fatal("terminal cleanup closed a resolving candidate")
		}
		close(resolveRelease)
		if err := <-resolved; err != nil {
			t.Fatal(err)
		}
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if m.Active() != candidate || accepts != 1 || resolves != 1 {
			t.Fatal("terminal close invalidated committed resolution")
		}
		if err := m.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
		if candidate.CloseCount() != 1 {
			t.Fatal("accepted candidate was not closed exactly once")
		}
	})
}

func publicationCoordinator(t *testing.T) (*Coordinator, *runnerFakeSource, *runnerControllableCompiler, *config.EffectiveConfig) {
	t.Helper()
	m := NewManager(4, nil)
	if err := m.Publish(m.PrepareRequestPlane("old", newRunnerFakePlane(nil))); err != nil {
		t.Fatal(err)
	}
	source := &runnerFakeSource{snap: configsource.SourceSnapshot{Bytes: []byte("candidate")}, atomic: configsource.AtomicEligible}
	effective := runnerBaseEffective("candidate", 2)
	compiler := &runnerControllableCompiler{}
	c, err := NewCoordinator(CoordinatorDeps{
		Source: source, Manager: m, ActiveEffective: runnerBaseEffective("old", 1),
		Loader:  FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) { return effective, nil }),
		Compile: compiler,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, source, compiler, effective
}

func TestPublication_UnknownReloadBlocksNoopAndResumesCoalescedFollowup(t *testing.T) {
	c, source, compiler, eff := publicationCoordinator(t)
	c.runner.preparePolicy = func(context.Context, yaml.Node) (func(), error) { return nil, nil }
	oldLease, ok := c.mgr.Acquire()
	if !ok {
		t.Fatal("missing active lease")
	}
	defer oldLease.Release()
	bound := withRequestBinding(t.Context(), newRequestBinding(oldLease))
	accepts := 0
	c.mgr.SetPublicationAcceptance(publicationFake{
		accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
			accepts++
			return PublicationReceipt{}, nil
		},
		resolve: func(context.Context, string) (PublicationReceipt, error) {
			for _, mu := range []*sync.Mutex{&c.mgr.mu, &c.gate.mu, &c.state.mu} {
				if !mu.TryLock() {
					t.Fatal("lifecycle mutex held through resolver I/O")
				}
				mu.Unlock()
			}
			return PublicationReceipt{Outcome: PublicationCommitted}, nil
		},
	})
	trigger := sdkreload.Trigger{Kind: sdkreload.TriggerAPI}
	result := c.Reload(t.Context(), trigger)
	if result.ReasonCategory != "publication-unknown" || !c.Status().Busy || compiler.calls.Load() != 1 {
		t.Fatalf("unknown reload released attempt: %+v", result)
	}
	if got, err := c.PolicyCommand(bound, func(context.Context) (func(), error) { panic("pending acceptance let API writer enter") }); err != nil || got.Category != sdkreload.ResultBusy {
		t.Fatalf("pending/API exclusion: %+v %v", got, err)
	}
	// This load would be an effective noop. It must not even read a new source
	// until the reserved candidate/source/effective pair is settled.
	c.runner.loader = FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) { return c.state.activeEff, nil })
	if got := c.Reload(t.Context(), trigger); got.Category != sdkreload.ResultBusy || source.calls.Load() != 1 {
		t.Fatalf("effective noop bypassed unresolved lease: %+v reads=%d", got, source.calls.Load())
	}
	c.runner.loader = FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) { return eff, nil })
	if got := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP}); got.Category != sdkreload.ResultBusy {
		t.Fatal(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.WaitForIdle(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("pending acceptance reported idle: %v", err)
	}
	if err := c.mgr.ResolvePublication(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.WaitForIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.state.activeEff != eff || c.Status().Busy || source.calls.Load() != 2 || compiler.calls.Load() != 1 || accepts != 1 {
		t.Fatalf("coalesced effective noop lost: reads=%d compiles=%d accepts=%d", source.calls.Load(), compiler.calls.Load(), accepts)
	}
	if got, err := c.PolicyCommand(bound, func(context.Context) (func(), error) { panic("stale auth generation entered") }); err != nil || got.Category != sdkreload.ResultInvalid || got.ReasonCategory != "policy_stale_authorization" {
		t.Fatalf("stale auth binding: %+v %v", got, err)
	}
	oldLease.Release()
	c.BeginShutdown()
	if err := c.WaitForIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.mgr.ShutdownDetached(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPublication_ResolvedAttemptRecordsOneTerminalOutcome(t *testing.T) {
	for _, tc := range []struct {
		name       string
		outcome    PublicationOutcome
		category   sdkreload.ResultCategory
		reason     string
		generation int64
	}{
		{"commit", PublicationCommitted, sdkreload.ResultPublished, configreload.StagePublish, 2},
		{"rollback", PublicationRolledBack, sdkreload.ResultPreparationFailed, "publication-unavailable", 1},
		{"shutdown", PublicationUnknown, sdkreload.ResultPreparationFailed, "publication-unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _, _ := publicationCoordinator(t)
			var logs bytes.Buffer
			c.observer = NewReloadObserver(ReloadObserverDeps{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			c.runner.observer = c.observer
			c.mgr.SetPublicationAcceptance(publicationFake{
				accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
					return PublicationReceipt{}, nil
				},
				resolve: func(context.Context, string) (PublicationReceipt, error) {
					return PublicationReceipt{Outcome: tc.outcome}, nil
				},
			})
			got := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
			if got.ReasonCategory != "publication-unknown" || !c.Status().Busy {
				t.Fatal(got)
			}
			pending := c.Status()
			if len(pending.History) != 0 || strings.Contains(logs.String(), "reload attempt finished") {
				t.Error("unresolved acknowledgement was recorded as terminal")
			}
			if pending.LastResult.ReasonCategory != "publication-unknown" || pending.CurrentAttempt == nil || !pending.ControlDegraded {
				t.Errorf("missing unresolved status: %+v", pending)
			}
			if tc.outcome == PublicationUnknown {
				c.BeginShutdown()
				if err := c.mgr.ClosePendingPublication(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				err := c.mgr.ResolvePublication(t.Context())
				if tc.outcome == PublicationRolledBack {
					if !errors.Is(err, ErrPublicationUnavailable) {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if err := c.WaitForIdle(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := c.Status()
			if st.Busy || st.ActiveGeneration != tc.generation || st.LastResult.Category != tc.category || st.LastResult.ReasonCategory != tc.reason || st.LastResult.AttemptID != got.AttemptID {
				t.Errorf("unexpected terminal status: %+v", st)
			}
			if len(st.History) != 1 || st.History[0].AttemptID != got.AttemptID || st.History[0].Category != tc.category || st.History[0].ReasonCategory != tc.reason || st.History[0].ActiveGeneration != tc.generation {
				t.Errorf("unexpected terminal history: %+v", st.History)
			}
			if strings.Count(logs.String(), "reload attempt finished") != 1 || !strings.Contains(logs.String(), "result="+string(tc.category)) {
				t.Errorf("terminal observation does not match resolved result: %s", logs.String())
			}
			if tc.outcome == PublicationCommitted && (st.LastSuccess.AttemptID != got.AttemptID || st.ControlDegraded || st.LastFailure.AttemptID == got.AttemptID) {
				t.Errorf("resolved commit is still degraded: %+v", st)
			}
			c.BeginShutdown()
			if err := c.WaitForIdle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := c.mgr.ShutdownDetached(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublication_CoalescedResolutionPreservesAttemptMetadata(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, _, _ := publicationCoordinator(t)
		c.mgr.SetPublicationAcceptance(publicationFake{
			accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				return PublicationReceipt{}, nil
			},
			resolve: func(context.Context, string) (PublicationReceipt, error) {
				return PublicationReceipt{Outcome: PublicationCommitted}, nil
			},
		})
		first := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI})
		if first.ReasonCategory != "publication-unknown" {
			t.Fatal(first)
		}
		for range 3 {
			if got := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP}); got.Category != sdkreload.ResultBusy {
				t.Fatal(got)
			}
		}
		c.runner.loader = FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
			return runnerBaseEffective("followup", 3), nil
		})
		if err := c.mgr.ResolvePublication(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pending := c.Status()
		if !pending.Busy || pending.LastResult.AttemptID != first.AttemptID+1 || pending.LastResult.CoalescedSignals != 2 || len(pending.History) != 1 {
			t.Fatalf("unexpected coalesced pending state: %+v", pending)
		}
		if err := c.mgr.ResolvePublication(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := c.WaitForIdle(t.Context()); err != nil {
			t.Fatal(err)
		}
		st := c.Status()
		if st.LastSuccess.Category != sdkreload.ResultPublished || st.LastSuccess.AttemptID != first.AttemptID+1 || st.LastSuccess.CoalescedSignals != 2 || len(st.History) != 2 || st.History[1].Trigger != sdkreload.TriggerSIGHUP || st.History[1].Category != sdkreload.ResultPublished {
			t.Fatalf("coalesced metadata was lost: %+v", st)
		}
		c.BeginShutdown()
		if err := c.WaitForIdle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := c.mgr.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublication_ResolutionDoesNotWaitForCoalescedCompilation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _, compiler, _ := publicationCoordinator(t)
		c.mgr.SetPublicationAcceptance(publicationFake{
			accept: func(context.Context, PublicationRequest) (PublicationReceipt, error) {
				return PublicationReceipt{}, nil
			},
			resolve: func(context.Context, string) (PublicationReceipt, error) {
				return PublicationReceipt{Outcome: PublicationCommitted}, nil
			},
		})
		trigger := sdkreload.Trigger{Kind: sdkreload.TriggerAPI}
		if got := c.Reload(t.Context(), trigger); got.ReasonCategory != "publication-unknown" {
			t.Fatal(got)
		}
		// The coalesced reload will compile a different effective configuration.
		c.runner.loader = FuncEffectiveLoader(func(context.Context, []byte) (*config.EffectiveConfig, error) {
			return runnerBaseEffective("followup", 3), nil
		})
		compiler.gate = newRunnerStageGate()
		defer compiler.gate.Release()
		if got := c.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP}); got.Category != sdkreload.ResultBusy {
			t.Fatal(got)
		}
		resolved := make(chan error, 1)
		go func() { resolved <- c.mgr.ResolvePublication(t.Context()) }()
		<-compiler.gate.enter
		synctest.Wait()
		select {
		case err := <-resolved:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("resolution blocked on the coalesced compilation")
		}
		if got := c.Reload(t.Context(), trigger); got.Category != sdkreload.ResultBusy {
			t.Fatalf("follow-up lost attempt ownership: %+v", got)
		}
		c.BeginShutdown()
		if err := c.WaitForIdle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if compiler.calls.Load() != 2 {
			t.Fatalf("compile count = %d, want 2", compiler.calls.Load())
		}
		if err := c.mgr.ShutdownDetached(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
