package runtime_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/stretchr/testify/require"
)

type digestWorkloadTransform struct {
	change   bool
	retry    bool
	attempts atomic.Int32
}

func (*digestWorkloadTransform) ID() string                        { return "digest-workload" }
func (*digestWorkloadTransform) Order() int                        { return 0 }
func (*digestWorkloadTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (x *digestWorkloadTransform) HandleAttempt(_ context.Context, call *aipapi.Call, meta request.AttemptMeta, _ request.Services) (request.AttemptDecision, error) {
	n := x.attempts.Add(1)
	if x.change && (meta.BackendID == "b" || x.retry && n > 1) {
		call.Items = slices.Insert(call.Items, 1, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "candidate instruction"}}})
	}
	return request.AttemptDecision{Kind: request.AttemptContinue}, nil
}

type digestWorkloadObserver struct {
	mu     sync.Mutex
	events []usage.Event
}

func (o *digestWorkloadObserver) OnUsage(_ context.Context, ev usage.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, ev)
	return nil
}

type digestRaceStream struct {
	aipapi.ManagedEventStream
	ready   *atomic.Int32
	release chan struct{}
	reads   int
	loser   bool
}

func (s *digestRaceStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.reads++
	if s.reads == 4 {
		if s.ready.Add(1) == 2 {
			close(s.release)
		}
		select {
		case <-s.release:
		case <-ctx.Done():
			return aipapi.Event{}, ctx.Err()
		}
		if s.loser {
			<-ctx.Done()
			return aipapi.Event{}, ctx.Err()
		}
	}
	return s.ManagedEventStream.Recv(ctx)
}

func TestDiagnosticDigestWorkload(t *testing.T) {
	for _, size := range []int{1024, 1 << 20} {
		for _, scenario := range []string{"single", "parallel", "failover", "empty-retry"} {
			for _, changed := range []bool{false, true} {
				if scenario == "single" && changed {
					continue
				}
				t.Run(fmtDigestWorkloadName(size, scenario, changed), func(t *testing.T) {
					newDigestWorkload(t, size, scenario, changed, true)()
				})
			}
		}
	}
}

func fmtDigestWorkloadName(size int, scenario string, changed bool) string {
	label := "same"
	if changed {
		label = "changed"
	}
	if size == 1024 {
		return "small/" + scenario + "/" + label
	}
	return "1MiB/" + scenario + "/" + label
}

func newDigestWorkload(tb testing.TB, size int, scenario string, changed, enabled bool) func() {
	tb.Helper()
	obs := &digestWorkloadObserver{}
	transform := &digestWorkloadTransform{change: changed, retry: scenario == "empty-retry"}
	ex := promptDigestExecutorWithAttemptTransforms(tb, obs, transform)
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(tb, err)
	secureStore := memory.New(memory.Options{SimulateDurable: true})
	fingerprintKey := testkit.SecureSessionTestFingerprintKey()
	ex.SecureSession, err = app.NewManager(secureStore, app.NewRandGenerator(fingerprintKey), b2bualineage.New(store), app.ManagerConfig{FingerprintKey: fingerprintKey, StoreDurable: true})
	require.NoError(tb, err)
	ex.SecureSessionRecorder, err = app.NewRecorder(secureStore)
	require.NoError(tb, err)
	ex.SecureSessionRecordingMandatory = true
	ex.Store = store
	ex.NativeHintKey = affinity.NativeHintKey(seamExecutorTestKey())
	ex.Rand = routing.NewSeededRng(1)
	ex.SeamDigestsEnabled = enabled
	ex.SeamDigestKey = seamExecutorTestKey()
	ex.SystemPromptDigestEnabled = enabled
	ex.SystemPromptDigestKey = seamExecutorTestKey()
	ex.MaxAttempts = 3
	ex.EmptyVisibleTurnRetry = runtime.EmptyVisibleTurnRetryPolicy{Enabled: scenario == "empty-retry"}
	var opens, ready atomic.Int32
	release := make(chan struct{})
	backend := execbackend.Backend{Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, bound aipapi.Call, c routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		n := opens.Add(1)
		execbackend.ReportAttemptIdentity(ctx, execbackend.AttemptIdentity{Cache: "target", Credential: "credential"})
		wantInstructions := 1
		if changed && (c.Primary.Backend == "b" || scenario == "empty-retry" && n == 2) {
			wantInstructions++
		}
		providerInstructions := len(bound.Instructions)
		for _, item := range bound.Items {
			if item.Kind != aipapi.ItemKindMessage || (item.Role != aipapi.RoleSystem && item.Role != aipapi.RoleDeveloper) {
				break
			}
			providerInstructions++
		}
		if providerInstructions != wantInstructions {
			return nil, errors.New("unexpected provider-bound instructions")
		}
		sample := aipapi.Event{Kind: aipapi.EventUsageDelta, InputTokens: 2, OutputTokens: 1, Accounting: aipapi.UsageAccountingMetadata{ProviderAccountKey: "account"}}
		second := sample
		second.OutputTokens++
		frames := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, sample, second}
		if scenario == "failover" && c.Primary.Backend == "a" {
			return &failAfterCommittedStream{events: frames, fail: aipapi.RecoverablePreOutputError(errors.New("synthetic"))}, nil
		}
		if scenario != "empty-retry" || n != 1 {
			frames = append(frames, aipapi.Event{Kind: aipapi.EventMessageStarted}, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "answer"})
		}
		frames = append(frames, aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "stop"})
		stream := aipapi.NewFixedEventStream(frames)
		if scenario == "parallel" {
			return &digestRaceStream{ManagedEventStream: stream, ready: &ready, release: release, loser: c.Primary.Backend == "b"}, nil
		}
		return stream, nil
	}}
	ex.Backends = map[string]execbackend.Backend{"a": backend, "b": backend}
	selector := "a:m"
	switch scenario {
	case "parallel":
		selector = "a:m!b:m"
	case "failover":
		selector = "a:m|b:m"
	}
	call := &aipapi.Call{Route: aipapi.RouteIntent{Selector: selector}, Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("s", size/2)}}}, {Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("u", size/2)}}}}}

	return func() {
		ctx, cancel := context.WithTimeout(scope.WithScope(affinity.WithNativeHint(tb.Context(), affinity.NewNativeHint("test", "hint")), nativeAffinityScope("tenant", "issuer", "principal")), 15*time.Second)
		defer cancel()
		stream, err := ex.Execute(ctx, call)
		require.NoError(tb, err)
		defer func() { require.NoError(tb, stream.Close()) }()
		var answer bool
		for {
			ev, err := stream.Recv(ctx)
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(tb, err)
			answer = answer || ev.Kind == aipapi.EventTextDelta
		}
		require.True(tb, answer)
		want := int32(2)
		if scenario == "single" {
			want = 1
		}
		require.Equal(tb, want, opens.Load())
		obs.mu.Lock()
		defer obs.mu.Unlock()
		require.NotEmpty(tb, obs.events)
		if !enabled {
			return
		}
		for _, ev := range obs.events {
			require.NotEmpty(tb, ev.SeamDigests)
			require.NotZero(tb, ev.SystemPromptDigest)
			require.NotZero(tb, ev.CacheIdentityDigest)
			require.NotZero(tb, ev.ProviderAccountDigest)
		}
	}
}

func BenchmarkDiagnosticDigestComponents(b *testing.B) {
	key := seamExecutorTestKey()
	for _, size := range []int{512, 1 << 19} {
		item := aipapi.NormalizedItemsCapped(aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("u", size)}}}}}, 128)[0]
		item.ID, item.Status = "", ""
		var preimage bytes.Buffer
		_, err := canonicaljson.WriteItemJSON(&preimage, item)
		require.NoError(b, err)
		name := "small"
		if size > 512 {
			name = "512KiB"
		}
		b.Run(name+"/serialize", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(preimage.Len()))
			for b.Loop() {
				_, err := canonicaljson.WriteItemJSON(io.Discard, item)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/hmac", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(preimage.Len()))
			for b.Loop() {
				mac := hmac.New(sha256.New, key[:])
				_, _ = mac.Write(preimage.Bytes())
				var digest [32]byte
				mac.Sum(digest[:0])
			}
		})
		b.Run(name+"/streamed", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(preimage.Len()))
			for b.Loop() {
				mac := hmac.New(sha256.New, key[:])
				_, err := canonicaljson.WriteItemJSON(mac, item)
				if err != nil {
					b.Fatal(err)
				}
				var digest [32]byte
				mac.Sum(digest[:0])
			}
		})
	}
}

func BenchmarkDiagnosticDigestWorkload(b *testing.B) {
	for _, size := range []int{1024, 1 << 20} {
		for _, scenario := range []string{"single", "parallel", "failover", "empty-retry"} {
			for _, changed := range []bool{false, true} {
				if scenario == "single" && changed {
					continue
				}
				for _, enabled := range []bool{true, false} {
					gate := "on"
					if !enabled {
						gate = "off"
					}
					b.Run(fmtDigestWorkloadName(size, scenario, changed)+"/"+gate, func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							b.StopTimer()
							run := newDigestWorkload(b, size, scenario, changed, enabled)
							b.StartTimer()
							run()
						}
					})
				}
			}
		}
	}
}
