package runtime_test

// Reusable whole-logical-request harness for the #2583 ingress-checkpoint
// proof work. It runs the actual runtime Execute/Recv/Close path against
// synthetic canonical requests and a deterministic in-process backend, so a
// matched baseline and candidate can be compared with the same fixtures.
//
// The harness deliberately contains no production counter. Exact hash-family
// accounting is applied externally with a `go test -overlay` copy that wraps
// the real constructors/readers; see the slice scratch evidence.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

const (
	slice01InlineHistoryBytes = 100 << 10
	slice01SpillBytes         = 1 << 20
	slice01SchemaToolBytes    = 64 << 10
	slice01SchemaToolCount    = 16
	slice01StructuredBytes    = 1 << 20
)

type slice01Case struct {
	name  string
	build func(testing.TB) *aipapi.Call
}

type slice01Config struct {
	name     string
	exposed  bool
	digests  bool
	compacts bool
	failLegs int
}

func slice01Cases() []slice01Case {
	return []slice01Case{
		{name: "inline-distributed-100KiB", build: slice01InlineCase},
		{name: "spill-verified-1MiB", build: slice01SpillCase},
		{name: "schema-aggregate-1MiB", build: slice01SchemaCase},
		{name: "ordered-structured-1MiB", build: slice01OrderedCase},
	}
}

func slice01Configs() []slice01Config {
	return []slice01Config{
		{name: "ordinary"},
		{name: "preflight-exposed", exposed: true},
		{name: "metrics-seam", digests: true},
		{name: "metrics-seam-2leg", digests: true, failLegs: 1},
		{name: "continuity-detector", compacts: true},
		{name: "failover-2leg", failLegs: 1},
	}
}

func slice01Text(n int) string {
	const unit = "Synthetic content: alpha beta gamma delta.\n"
	if n <= 0 {
		return ""
	}
	return strings.Repeat(unit, (n+len(unit)-1)/len(unit))[:n]
}

func slice01Base(selector string) *aipapi.Call {
	max := 100
	return &aipapi.Call{
		ID:      "slice01-" + strings.ReplaceAll(selector, ":", "-"),
		Route:   aipapi.RouteIntent{Selector: selector},
		Options: aipapi.GenerationOptions{MaxOutputTokens: &max},
	}
}

// slice01InlineCase is a 100 KiB legacy history distributed over many parts,
// not one large carrier.
func slice01InlineCase(tb testing.TB) *aipapi.Call {
	tb.Helper()
	const messages = 50
	const partBytes = slice01InlineHistoryBytes / messages
	call := slice01Base("slice01:inline")
	for range messages {
		call.Messages = append(call.Messages, aipapi.Message{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart(slice01Text(partBytes))},
		})
	}
	if err := call.Validate(); err != nil {
		tb.Fatalf("inline fixture: %v", err)
	}
	return call
}

// slice01SpillCase is genuine live verified spill: the 1 MiB text is written
// through the real ingress store (that SHA-256 is the necessary ingestion
// cost) and the call references the immutable extent.
func slice01SpillCase(tb testing.TB) *aipapi.Call {
	tb.Helper()
	session := spill.NewSession(spill.NewLedger(), nil)
	tb.Cleanup(session.Close)
	text := slice01Text(slice01SpillBytes)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	if err != nil || src == nil {
		tb.Fatalf("spill store: src=%v err=%v", src, err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		tb.Fatalf("spill blob: %v", err)
	}
	call := slice01Base("slice01:spill")
	call.Messages = []aipapi.Message{{
		Role: aipapi.RoleUser,
		Parts: []aipapi.Part{{
			Kind:     aipapi.PartText,
			TextBlob: blob,
		}},
	}}
	if err := call.Validate(); err != nil {
		tb.Fatalf("spill fixture: %v", err)
	}
	return call
}

// slice01SchemaJSON builds one valid object schema with an exact raw length.
func slice01SchemaJSON(size int) []byte {
	const prefix = `{"type":"object","properties":{"x":{"type":"string","description":"`
	const suffix = `"}}}`
	return []byte(prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix)
}

// slice01SchemaCase is 16 individually valid 64 KiB tool schemas: one mebibyte
// of inline raw tool parameters, each under the per-tool limit.
func slice01SchemaCase(tb testing.TB) *aipapi.Call {
	tb.Helper()
	template := slice01SchemaJSON(slice01SchemaToolBytes)
	call := slice01Base("slice01:schema")
	call.Messages = []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("schema")}}}
	for i := range slice01SchemaToolCount {
		raw := append([]byte(nil), template...)
		raw[len(raw)/2] = 'A' + byte(i)
		call.Tools = append(call.Tools, aipapi.ToolDef{
			Name:       fmt.Sprintf("sample_tool_%02d", i),
			Parameters: json.RawMessage(raw),
		})
	}
	if err := call.Validate(); err != nil {
		tb.Fatalf("schema fixture: %v", err)
	}
	return call
}

// slice01OrderedCase is a 1 MiB validated structured tool result with its
// matching invocation, so public call validation accepts the trajectory.
func slice01OrderedCase(tb testing.TB) *aipapi.Call {
	tb.Helper()
	const name = "sample_tool"
	raw := []byte(`["` + strings.Repeat("a", slice01StructuredBytes-4) + `"]`)
	call := slice01Base("slice01:ordered")
	call.Items = []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: name}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "call_1", Name: name, CustomOutput: json.RawMessage(raw),
		}},
	}
	if err := call.Validate(); err != nil {
		tb.Fatalf("ordered fixture: %v", err)
	}
	return call
}

type slice01Counter struct{ calls atomic.Int64 }

func (c *slice01Counter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	c.calls.Add(1)
	return accountingapp.CountResult{InputTokens: 10}, nil
}

type slice01Observer struct{ events atomic.Int64 }

func (o *slice01Observer) OnUsage(context.Context, usage.Event) error {
	o.events.Add(1)
	return nil
}

func slice01DigestKey() runtime.SeamDigestKey {
	var key runtime.SeamDigestKey
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func slice01Backend(cfg slice01Config, opened *atomic.Int64, failAlways bool) execbackend.Backend {
	caps := aipapi.NewBackendCaps(
		aipapi.CapabilityStreaming,
		aipapi.CapabilityTools,
		aipapi.CapabilityCustomTools,
		aipapi.CapabilityCustomToolProjection,
		aipapi.CapabilityOrderedItems,
	)
	return execbackend.Backend{
		Caps:                    caps,
		EnforcesMaxOutputTokens: true,
		TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
			Operation: aipapi.OperationOpenAIChatCompletions,
			Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
		}),
		Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opened.Add(1)
			if failAlways {
				return nil, aipapi.RecoverablePreOutputError(fmt.Errorf("synthetic pre-output leg failure"))
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "ok"},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		},
	}
}

func slice01Executor(tb testing.TB, cfg slice01Config) *runtime.Executor {
	tb.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		tb.Fatalf("memory store: %v", err)
	}
	bus := hooks.New(hooks.Config{})
	ex := runtime.TestExecutor()
	ex.Store = st
	ex.Bus = bus
	ex.Rand = routing.NewSeededRng(1)
	ex.SystemPromptLaunchSeq = runtime.NewRequestLaunchSequence()
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{
		UsageObserver: &slice01Observer{},
		FeaturePlanes: aipfeature.NewContributionSet().Freeze(),
	})
	if cfg.exposed {
		ex.Preflight = accountingpreflight.NewChecker(&slice01Counter{}, accountingpreflight.Config{
			Enabled: true,
			Mode:    accountingpreflight.ModeAdvisory,
		})
	}
	if cfg.compacts {
		ex.CompactionDetector = compactiondetect.New(compactiondetect.Config{})
	}
	if cfg.digests {
		ex.SystemPromptDigestEnabled = true
		ex.SystemPromptDigestKey = slice01DigestKey()
		ex.SeamDigestsEnabled = true
		ex.SeamDigestKey = slice01DigestKey()
	}
	ex.Backends = map[string]execbackend.Backend{"slice01": slice01Backend(cfg, &atomic.Int64{}, false)}
	if cfg.failLegs > 0 {
		ex.Backends["slice01bad"] = slice01Backend(cfg, &atomic.Int64{}, true)
	}
	return ex
}

// slice01Execute runs one complete logical request: Execute, drain the full
// response stream, and Close it. Fluent failures are fatal so a neutralized
// request cannot be counted as a successful measurement.
func slice01Execute(tb testing.TB, ex *runtime.Executor, call *aipapi.Call) {
	tb.Helper()
	ctx := context.Background()
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		tb.Fatalf("execute: %v", err)
	}
	if _, err := aipapi.Collect(ctx, stream); err != nil {
		_ = stream.Close()
		tb.Fatalf("collect: %v", err)
	}
	if err := stream.Close(); err != nil {
		tb.Fatalf("close: %v", err)
	}
}

// slice01Run loads one case and configuration and executes it once.
func slice01Run(tb testing.TB, caseName, configName string) {
	tb.Helper()
	var found *slice01Case
	for i := range slice01Cases() {
		if slice01Cases()[i].name == caseName {
			found = &slice01Cases()[i]
			break
		}
	}
	if found == nil {
		tb.Fatalf("unknown harness case %q", caseName)
	}
	var cfg *slice01Config
	for i := range slice01Configs() {
		if slice01Configs()[i].name == configName {
			cfg = &slice01Configs()[i]
			break
		}
	}
	if cfg == nil {
		tb.Fatalf("unknown harness config %q", configName)
	}
	call := found.build(tb)
	ex := slice01Executor(tb, *cfg)
	work := aipapi.CloneCall(*call)
	if cfg.failLegs > 0 {
		work.Route.Selector = "slice01bad:m|slice01:m"
	}
	slice01Execute(tb, ex, &work)
}

// TestIngressCheckpointHarnessSucceeds executes the whole matrix once so the
// harness itself is proven by normal focused tests, not only by benchmarks.
func TestIngressCheckpointHarnessSucceeds(t *testing.T) {
	for _, c := range slice01Cases() {
		for _, cfg := range slice01Configs() {
			t.Run(c.name+"/"+cfg.name, func(t *testing.T) {
				call := c.build(t)
				ex := slice01Executor(t, cfg)
				work := aipapi.CloneCall(*call)
				if cfg.failLegs > 0 {
					work.Route.Selector = "slice01bad:m|slice01:m"
				}
				slice01Execute(t, ex, &work)
			})
		}
	}
}

func BenchmarkIngressCheckpointProof(b *testing.B) {
	for _, c := range slice01Cases() {
		for _, cfg := range slice01Configs() {
			b.Run(c.name+"/"+cfg.name, func(b *testing.B) {
				call := c.build(b)
				ex := slice01Executor(b, cfg)
				if cfg.failLegs > 0 {
					call.Route.Selector = "slice01bad:m|slice01:m"
				}
				b.ReportAllocs()
				for b.Loop() {
					work := aipapi.CloneCall(*call)
					slice01Execute(b, ex, &work)
				}
			})
		}
	}
}
