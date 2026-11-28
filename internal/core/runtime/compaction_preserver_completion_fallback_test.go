package runtime_test

import (
	"context"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	compactiondetect "github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

type completionFallbackPreserver struct {
	mu sync.Mutex

	requestTx       string
	requestPhase    compaction.Phase
	requestEvidence compaction.Evidence
	pending         bool
	finishTx        []string
	opened          int
	beforeTurns     []string
	openedTurns     []string
	responseTurns   []string
	finishTurns     []string
	badAttempt      bool
}

func (*completionFallbackPreserver) ID() string { return "completion-fallback" }

func (p *completionFallbackPreserver) BeforeRequest(ctx context.Context, _ *aipapi.Call, _ compaction.RequestPreview, _ compaction.PreservationMeta, _ compaction.Services) error {
	view, _ := session.SessionViewFromContext(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeTurns = append(p.beforeTurns, view.TurnID)
	return nil
}

func (p *completionFallbackPreserver) RequestOpened(ctx context.Context, _ aipapi.Call, events []compaction.Event, meta compaction.PreservationMeta, _ compaction.Services) error {
	view, _ := session.SessionViewFromContext(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, event := range events {
		if event.TransactionID != "" {
			p.opened++
			p.openedTurns = append(p.openedTurns, view.TurnID)
			p.badAttempt = p.badAttempt || meta.AttemptSeq <= 0
			p.requestTx = event.TransactionID
			p.requestPhase = event.Phase
			p.requestEvidence = event.Evidence
			p.pending = true
		}
	}
	return nil
}

func (p *completionFallbackPreserver) BeforeResponseRelease(ctx context.Context, event *aipapi.Event, _ compaction.ResponsePreview, meta compaction.PreservationMeta, _ compaction.Services) error {
	if event.Kind == aipapi.EventResponseFinished {
		view, _ := session.SessionViewFromContext(ctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.responseTurns = append(p.responseTurns, view.TurnID)
		p.badAttempt = p.badAttempt || meta.AttemptSeq <= 0
	}
	return nil
}

func (p *completionFallbackPreserver) AfterResponseRelease(ctx context.Context, event aipapi.Event, meta compaction.PreservationMeta, _ compaction.Services) error {
	if event.Kind != aipapi.EventResponseFinished {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	view, _ := session.SessionViewFromContext(ctx)
	p.finishTx = append(p.finishTx, meta.TransactionID)
	p.finishTurns = append(p.finishTurns, view.TurnID)
	p.badAttempt = p.badAttempt || meta.AttemptSeq <= 0
	if meta.TransactionID == p.requestTx {
		p.pending = false
	}
	return nil
}

func (p *completionFallbackPreserver) snapshot() (string, bool, []string, int, compaction.Phase, compaction.Evidence) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requestTx, p.pending, append([]string(nil), p.finishTx...), p.opened, p.requestPhase, p.requestEvidence
}

func TestCompactionPreserver_completionOnlyReleaseUsesCommittedRequestTransaction(t *testing.T) {
	d := compactiondetect.New(compactiondetect.Config{})
	p := &completionFallbackPreserver{}
	ex := compactionTestExecutor(t, d, nil)
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
		FeaturePlanes: testkit.FreezeTestBundle(testkit.TestFeatureBundle{
			CompactionPreservers: []compaction.Preserver{p},
		}),
	})
	ex.Backends = map[string]execbackend.Backend{
		"openai": openStubBackend(func() aipapi.ManagedEventStream {
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
			})
		}),
	}
	firstCall := compactCall("completion-fallback", bigItems(bigText(40000), "tail-one", "tail-two"))
	first, err := ex.Execute(context.Background(), firstCall)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, first)

	secondCall := compactCall("completion-fallback", bigItems(bigText(6000), "tail-one", "tail-two"))
	secondCall.Session.AuthoritativeSessionID = firstCall.Session.AuthoritativeSessionID
	secondCall.Session.ResumeToken = firstCall.Session.ResumeToken
	second, err := ex.Execute(context.Background(), secondCall)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, second)
	requestTx, pending, finishTx, opened, phase, evidence := p.snapshot()
	if requestTx == "" || opened < 1 || phase != compaction.PhaseCompleted || evidence != compaction.EvidenceHistoryHeuristic {
		t.Fatalf("completion-only RequestOpened did not commit history transaction: tx=%q opened=%d phase=%q evidence=%q", requestTx, opened, phase, evidence)
	}
	if pending {
		t.Fatalf("returned ResponseFinished left transaction pending: tx=%q finishes=%v", requestTx, finishTx)
	}
	if len(finishTx) < 2 || finishTx[len(finishTx)-1] != requestTx {
		t.Fatalf("completion release did not use committed request transaction: request=%q finishes=%v", requestTx, finishTx)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.beforeTurns) != 2 || p.beforeTurns[0] == "" || p.beforeTurns[1] == "" || p.beforeTurns[0] == p.beforeTurns[1] ||
		len(p.openedTurns) == 0 || p.openedTurns[len(p.openedTurns)-1] != p.beforeTurns[1] ||
		!slices.Equal(p.beforeTurns, p.responseTurns) || !slices.Equal(p.beforeTurns, p.finishTurns) || p.badAttempt {
		t.Fatalf("secure turn identity did not reach all callbacks: before=%v open=%v response=%v finish=%v invalid attempt=%v",
			p.beforeTurns, p.openedTurns, p.responseTurns, p.finishTurns, p.badAttempt)
	}
}

func TestCompactionPreserver_completionOnlyAbortRetainsPendingTransaction(t *testing.T) {
	d := compactiondetect.New(compactiondetect.Config{})
	p := &completionFallbackPreserver{}
	ex := compactionTestExecutor(t, d, nil)
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
		FeaturePlanes: testkit.FreezeTestBundle(testkit.TestFeatureBundle{
			CompactionPreservers: []compaction.Preserver{p},
		}),
	})
	ex.Backends = map[string]execbackend.Backend{
		"openai": openStubBackend(func() aipapi.ManagedEventStream {
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
			})
		}),
	}
	firstCall := compactCall("completion-abort", bigItems(bigText(40000), "tail-one", "tail-two"))
	first, err := ex.Execute(context.Background(), firstCall)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, first)
	secondCall := compactCall("completion-abort", bigItems(bigText(6000), "tail-one", "tail-two"))
	secondCall.Session.AuthoritativeSessionID = firstCall.Session.AuthoritativeSessionID
	secondCall.Session.ResumeToken = firstCall.Session.ResumeToken
	second, err := ex.Execute(context.Background(), secondCall)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	requestTx, pending, finishTx, opened, phase, evidence := p.snapshot()
	if requestTx == "" || !pending || opened < 1 || phase != compaction.PhaseCompleted || evidence != compaction.EvidenceHistoryHeuristic {
		t.Fatalf("aborted completion request did not retain pending history transaction: tx=%q pending=%v finishes=%v opened=%d phase=%q evidence=%q", requestTx, pending, finishTx, opened, phase, evidence)
	}
	if len(finishTx) != 1 {
		t.Fatalf("aborted stream committed a response release: finishes=%v", finishTx)
	}
}
