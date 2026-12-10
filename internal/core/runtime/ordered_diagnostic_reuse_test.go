package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
	"github.com/stretchr/testify/require"
)

// odiUserItem is a non-instruction trajectory entry. Ordinary content advances
// the effective position without contributing a record.
func odiUserItem(text string) aipapi.Item {
	return aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      "user-" + text,
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

// odiInstructionItem is one item-authority system instruction. Its envelope
// identity is deliberately volatile so the tests also prove the leaf ignores it.
func odiInstructionItem(id, text string) aipapi.Item {
	return aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      id,
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleSystem,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

// odiSpilledCall builds an ordered call whose instructions are backed by
// counting blob sources, so a test can tell one whole encode/read from two.
func odiSpilledCall(t *testing.T, payload string, count int) (aipapi.Call, []*countingBlobSource) {
	t.Helper()
	call := aipapi.Call{}
	sources := make([]*countingBlobSource, 0, count)
	for i := range count {
		source := &countingBlobSource{data: payload}
		blob, err := aipapi.NewContentBlob(source)
		require.NoError(t, err)
		sources = append(sources, source)
		call.Items = append(call.Items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			ID:      "sys-" + strconv.Itoa(i),
			Status:  aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleSystem,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		})
	}
	call.Items = append(call.Items, odiUserItem("hi"))
	return call, sources
}

func odiSeamLeaves(call aipapi.Call, key SeamDigestKey) orderedInstructionLeaves {
	return orderedInstructionLeaves{key: key, items: seamItemDigests(call, key)}
}

// TestOrderedInstructionDiagnostics_ReuseIsGateIndependent proves the ordered
// identity is exactly the same value whether the seam feed ran, was disabled,
// or refused its vector: reuse changes cost, never the digest. The call carries
// volatile placement and several large spilled instructions, so the comparison
// covers the real producer shape rather than a single inline message.
func TestOrderedInstructionDiagnostics_ReuseIsGateIndependent(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	call, _ := odiSpilledCall(t, strings.Repeat("policy;", 4096), 3)
	// Index 0 is the first instruction, so an exclusion there would be a real
	// placement change; keep the ordinary trailing item as the volatile slot.
	volatile := map[int]struct{}{len(call.Items) - 1: {}}

	independent, ok := systemPromptDigest(call, volatile, key)
	require.True(t, ok)
	require.NotEqual(t, [32]byte{}, independent)

	reused, ok := systemPromptDigestReusing(call, volatile, key, odiSeamLeaves(call, key))
	require.True(t, ok)
	require.Equal(t, independent, reused, "seam reuse must not change the ordered identity")

	noVector, ok := systemPromptDigestReusing(call, volatile, key, orderedInstructionLeaves{})
	require.True(t, ok)
	require.Equal(t, independent, noVector, "a missing seam vector must fall back to the same identity")

	changed, _ := odiSpilledCall(t, strings.Repeat("policy;", 4095)+"!", 3)
	changedDigest, ok := systemPromptDigest(changed, volatile, key)
	require.True(t, ok)
	require.NotEqual(t, independent, changedDigest, "the comparison must not be vacuous")
}

// TestOrderedInstructionDiagnostics_ReuseRequiresTheSameKey proves a directly
// constructed executor with distinct feed keys cannot borrow a leaf: the digest
// is computed under the instruction key, exactly as if no vector were supplied.
func TestOrderedInstructionDiagnostics_ReuseRequiresTheSameKey(t *testing.T) {
	t.Parallel()
	instructionKey, seamKey := seamTestKey(), seamOtherKey()
	call, _ := odiSpilledCall(t, "be terse", 2)

	independent, ok := systemPromptDigest(call, nil, instructionKey)
	require.True(t, ok)
	reused, ok := systemPromptDigestReusing(call, nil, instructionKey, odiSeamLeaves(call, seamKey))
	require.True(t, ok)
	require.Equal(t, independent, reused, "a leaf built under another key must not be reused")

	underSeamKey, ok := systemPromptDigest(call, nil, seamKey)
	require.True(t, ok)
	require.NotEqual(t, underSeamKey, reused, "the identity must stay keyed by the instruction feed")

	sameKey, ok := systemPromptDigestReusing(call, nil, instructionKey, odiSeamLeaves(call, instructionKey))
	require.True(t, ok)
	require.Equal(t, independent, sameKey)
}

// TestOrderedInstructionDiagnostics_ReuseBeyondSeamCapIsIndependent proves the
// seam cap is a reuse boundary, not an identity boundary: an instruction the
// seam vector cannot cover is hashed here, and the identity still matches.
func TestOrderedInstructionDiagnostics_ReuseBeyondSeamCapIsIndependent(t *testing.T) {
	t.Parallel()
	key := seamTestKey()

	beyond := aipapi.Call{}
	for i := range seamDigestMaxItems {
		beyond.Items = append(beyond.Items, odiUserItem("u"+strconv.Itoa(i)))
	}
	source := &countingBlobSource{data: "late policy"}
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	beyond.Items = append(beyond.Items, aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      "late",
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleSystem,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
	})

	leaves := odiSeamLeaves(beyond, key)
	require.Len(t, leaves.items, seamDigestMaxItems, "the seam vector stops at its cap")
	opens, _, _ := source.counts()
	require.Zero(t, opens, "the capped seam vector does not cover the late instruction")

	inline, err := aipapi.MaterializeBlobs(beyond)
	require.NoError(t, err)
	independent, ok := systemPromptDigest(inline, nil, key)
	require.True(t, ok)
	before, _, _ := source.counts()
	reused, ok := systemPromptDigestReusing(beyond, nil, key, leaves)
	require.True(t, ok)
	require.Equal(t, independent, reused)
	after, _, _ := source.counts()
	require.Equal(t, before+1, after, "the fallback encodes an uncovered instruction once")

	within := aipapi.Call{}
	for range seamDigestMaxItems - 1 {
		within.Items = append(within.Items, odiUserItem("u"))
	}
	insideSource := &countingBlobSource{data: "inside policy"}
	insideBlob, err := aipapi.NewContentBlob(insideSource)
	require.NoError(t, err)
	within.Items = append(within.Items, aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      "inside",
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleSystem,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: insideBlob}},
	})
	insideInline, err := aipapi.MaterializeBlobs(within)
	require.NoError(t, err)
	insideIndependent, ok := systemPromptDigest(insideInline, nil, key)
	require.True(t, ok)
	insideLeaves := odiSeamLeaves(within, key)
	require.Len(t, insideLeaves.items, seamDigestMaxItems)
	before, _, _ = insideSource.counts()
	insideReused, ok := systemPromptDigestReusing(within, nil, key, insideLeaves)
	require.True(t, ok)
	require.Equal(t, insideIndependent, insideReused)
	after, _, _ = insideSource.counts()
	require.Equal(t, before, after, "a covered instruction must not be encoded a second time")
}

// TestOrderedInstructionDiagnostics_ReuseFallsBackWhenSeamVectorIsRefused
// proves an unencodable non-instruction item degrades the seam feed only: the
// seam vector is withheld, the instruction identity still publishes, and it
// equals the independent identity. The unencodable item is not an instruction,
// so the instruction feed never needs its bytes.
func TestOrderedInstructionDiagnostics_ReuseFallsBackWhenSeamVectorIsRefused(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind:       aipapi.ItemKindCompaction,
			Compaction: &aipapi.CompactionItem{Opaque: []byte(`{`)},
		},
		odiInstructionItem("policy", "be terse"),
		odiUserItem("hi"),
	}}
	require.Nil(t, seamItemDigests(call, key), "an unencodable item must withhold the seam vector")

	independent, ok := systemPromptDigest(call, nil, key)
	require.True(t, ok)
	reused, ok := systemPromptDigestReusing(call, nil, key, odiSeamLeaves(call, key))
	require.True(t, ok)
	require.Equal(t, independent, reused)
}

// TestOrderedInstructionDiagnostics_ReuseKeepsVolatilePlacement proves the
// ordered writer still excludes a volatile overlay emission from placement
// accounting when it reuses seam leaves.
func TestOrderedInstructionDiagnostics_ReuseKeepsVolatilePlacement(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	withMemo := aipapi.Call{Items: []aipapi.Item{
		odiUserItem("thinker memo"),
		odiInstructionItem("policy", "be terse"),
		odiUserItem("hi"),
	}}
	withoutMemo := aipapi.Call{Items: []aipapi.Item{
		odiInstructionItem("policy", "be terse"),
		odiUserItem("hi"),
	}}
	want, ok := systemPromptDigest(withoutMemo, nil, key)
	require.True(t, ok)

	volatile := map[int]struct{}{0: {}}
	independent, ok := systemPromptDigest(withMemo, volatile, key)
	require.True(t, ok)
	reused, ok := systemPromptDigestReusing(withMemo, volatile, key, odiSeamLeaves(withMemo, key))
	require.True(t, ok)
	require.Equal(t, want, independent)
	require.Equal(t, want, reused)

	notExcluded, ok := systemPromptDigestReusing(withMemo, nil, key, odiSeamLeaves(withMemo, key))
	require.True(t, ok)
	require.NotEqual(t, want, notExcluded, "the exclusion must still advance placement")
}

// TestOrderedInstructionDiagnostics_ReuseMatchesInlineAndSpill proves the
// reusable leaf preserves inline/spill parity: the same instruction content
// yields the same ordered identity whether it is inline or blob-backed.
func TestOrderedInstructionDiagnostics_ReuseMatchesInlineAndSpill(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	spilled, _ := odiSpilledCall(t, strings.Repeat("policy;", 4096), 2)
	inline, err := aipapi.MaterializeBlobs(spilled)
	require.NoError(t, err)

	spillDigest, ok := systemPromptDigestReusing(spilled, nil, key, odiSeamLeaves(spilled, key))
	require.True(t, ok)
	inlineDigest, ok := systemPromptDigestReusing(inline, nil, key, odiSeamLeaves(inline, key))
	require.True(t, ok)
	require.Equal(t, inlineDigest, spillDigest)
	require.Equal(t, inlineDigest, mustSystemPromptDigest(t, inline, key))
}

func mustSystemPromptDigest(t *testing.T, call aipapi.Call, key SeamDigestKey) [32]byte {
	t.Helper()
	digest, ok := systemPromptDigest(call, nil, key)
	require.True(t, ok)
	return digest
}

// TestOrderedInstructionDiagnostics_ReuseDoesNotReopenInstruction is the direct
// per-call count at the producer boundary: the seam feed opens each instruction
// once, and reusing its leaf adds no second open and no second payload byte.
func TestOrderedInstructionDiagnostics_ReuseDoesNotReopenInstruction(t *testing.T) {
	t.Parallel()
	const payload = "instruction\r\n<é>"
	key := seamTestKey()
	call, sources := odiSpilledCall(t, payload, 3)

	leaves := odiSeamLeaves(call, key)
	for i, source := range sources {
		opens, _, bytesRead := source.counts()
		require.Equal(t, 1, opens, "instruction %d seam open", i)
		require.Equal(t, int64(len(payload)), bytesRead, "instruction %d seam bytes", i)
	}
	if _, ok := systemPromptDigestReusing(call, nil, key, leaves); !ok {
		t.Fatal("identity must be computable")
	}
	for i, source := range sources {
		opens, _, bytesRead := source.counts()
		require.Equal(t, 1, opens, "instruction %d must not be reopened by the instruction feed", i)
		require.Equal(t, int64(len(payload)), bytesRead)
	}

	fresh, freshSources := odiSpilledCall(t, payload, 3)
	if _, ok := systemPromptDigest(fresh, nil, key); !ok {
		t.Fatal("identity must be computable")
	}
	for i, source := range freshSources {
		opens, _, _ := source.counts()
		require.Equal(t, 1, opens, "the independent path still reads instruction %d exactly once", i)
	}
}

// TestItemSemanticLeaf_IsTheSeamEntry pins the shared definition: every seam
// vector entry is byte-for-byte the leaf the ordered identity computes for the
// same trajectory index, which is what makes reuse exactly equivalent.
func TestItemSemanticLeaf_IsTheSeamEntry(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	call, _ := odiSpilledCall(t, "policy", 2)
	call.Items = append(call.Items, aipapi.Item{
		Kind:     aipapi.ItemKindToolCall,
		ToolCall: toolCallFixture("c1", "w", []byte(`{}`)),
	})
	items := aipapi.NormalizedItemsCapped(call, seamDigestMaxItems)
	seam := seamItemDigests(call, key)
	require.Len(t, seam, len(items))
	for i := range items {
		leaf, ok := itemSemanticLeaf(items[i], key)
		require.True(t, ok)
		require.Equal(t, seam[i], leaf, "entry %d", i)
	}
}

// errorBlobSource is a content source whose read or close fails, so a test can
// prove the feeds still fail closed instead of publishing an identity for bytes
// they could not read.
type errorBlobSource struct {
	data     string
	readErr  error
	closeErr error
}

func (s *errorBlobSource) Len() int64       { return int64(len(s.data)) }
func (s *errorBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.data)) }

func (s *errorBlobSource) Open() (io.ReadCloser, error) {
	return &errorBlobReader{Reader: strings.NewReader(s.data), readErr: s.readErr, closeErr: s.closeErr}, nil
}

type errorBlobReader struct {
	*strings.Reader
	readErr  error
	closeErr error
}

func (r *errorBlobReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.Reader.Read(p)
}

func (r *errorBlobReader) Close() error { return r.closeErr }

// TestOrderedInstructionDiagnostics_ReuseFailsClosedOnUnreadableInstruction
// proves a read or close failure on an instruction still yields no identity in
// both producer paths: the seam feed withholds its vector, and the fallback
// read fails for the same reason.
func TestOrderedInstructionDiagnostics_ReuseFailsClosedOnUnreadableInstruction(t *testing.T) {
	t.Parallel()
	key := seamTestKey()
	for name, source := range map[string]*errorBlobSource{
		"read-error":  {data: "policy", readErr: errors.New("read failed")},
		"close-error": {data: "policy", closeErr: errors.New("close failed")},
	} {
		t.Run(name, func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(source)
			require.NoError(t, err)
			call := aipapi.Call{Items: []aipapi.Item{
				{
					Kind:    aipapi.ItemKindMessage,
					ID:      "policy",
					Status:  aipapi.ItemStatusCompleted,
					Role:    aipapi.RoleSystem,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
				},
			}}
			require.Nil(t, seamItemDigests(call, key))
			_, ok := systemPromptDigestReusing(call, nil, key, odiSeamLeaves(call, key))
			require.False(t, ok)
			_, ok = systemPromptDigest(call, nil, key)
			require.False(t, ok)
		})
	}
}

// odiExecutorCall is the end-to-end fixture: an ordered request whose system
// instructions are counting blobs, so the real attempt path can report how many
// whole reads each diagnostic gate adds.
func odiExecutorCall(t *testing.T, payload string, instructions int) (*aipapi.Call, []*countingBlobSource) {
	t.Helper()
	call := &aipapi.Call{
		Route:   aipapi.RouteIntent{Selector: "ordered:g"},
		Options: aipapi.GenerationOptions{MaxOutputTokens: new(64)},
	}
	sources := make([]*countingBlobSource, 0, instructions)
	for i := range instructions {
		source := &countingBlobSource{data: payload}
		blob, err := aipapi.NewContentBlob(source)
		require.NoError(t, err)
		sources = append(sources, source)
		call.Items = append(call.Items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			ID:      "sys-" + strconv.Itoa(i),
			Status:  aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleSystem,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		})
	}
	call.Items = append(call.Items, odiUserItem("hi"))
	require.NoError(t, call.Validate())
	return call, sources
}

type odiCaptureUsage struct{ events []usage.Event }

func (c *odiCaptureUsage) OnUsage(_ context.Context, ev usage.Event) error {
	c.events = append(c.events, ev)
	return nil
}

func odiExecutor(t *testing.T, seam, system bool, observer usage.Observer) *Executor {
	t.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	bus := hooks.New(hooks.Config{})
	snap := extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{
		UsageObserver: observer,
		FeaturePlanes: aipfeature.NewContributionSet().Freeze(),
	})
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = bus
	ex.RuntimeSnapshot = snap
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{
		"ordered": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems),
			TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
				Operation: aipapi.OperationOpenAIChatCompletions,
				Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
			}),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventUsageDelta, InputTokens: 3, OutputTokens: 5, TotalTokens: 8},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	key := seamTestKey()
	ex.SeamDigestsEnabled = seam
	ex.SeamDigestKey = key
	ex.SystemPromptDigestEnabled = system
	ex.SystemPromptDigestKey = key
	return ex
}

func odiExecute(t *testing.T, ex *Executor, call *aipapi.Call) {
	t.Helper()
	ctx := context.Background()
	stream, err := ex.Execute(ctx, call)
	require.NoError(t, err)
	if stream == nil {
		return
	}
	_, err = aipapi.Collect(ctx, stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
}

// TestExecutor_OrderedInstructionDiagnostics_ReuseDoesNotDuplicateReads is the
// end-to-end regression gate: with both feeds enabled the attempt path reads
// each instruction exactly once beyond the non-diagnostic baseline, the same as
// either feed alone. Before the ordered leaf reuse this was two reads, one per
// feed.
func TestExecutor_OrderedInstructionDiagnostics_ReuseDoesNotDuplicateReads(t *testing.T) {
	const instructions = 3
	payload := strings.Repeat("instruction-payload;", 4096)
	count := func(seam, system bool) (opens int, bytes int64) {
		call, sources := odiExecutorCall(t, payload, instructions)
		odiExecute(t, odiExecutor(t, seam, system, nil), call)
		for _, source := range sources {
			sourceOpens, _, sourceBytes := source.counts()
			opens += sourceOpens
			bytes += sourceBytes
		}
		return opens, bytes
	}
	offOpens, offBytes := count(false, false)
	seamOpens, seamBytes := count(true, false)
	systemOpens, systemBytes := count(false, true)
	bothOpens, bothBytes := count(true, true)
	t.Logf("both-off opens=%d bytes=%d", offOpens, offBytes)
	t.Logf("seam-only opens=%d bytes=%d", seamOpens, seamBytes)
	t.Logf("system-only opens=%d bytes=%d", systemOpens, systemBytes)
	t.Logf("both-on opens=%d bytes=%d", bothOpens, bothBytes)

	require.Equal(t, seamOpens, systemOpens, "each feed alone reads each instruction once")
	require.Equal(t, seamBytes, systemBytes)
	require.Equal(t, offOpens+instructions, seamOpens, "one diagnostic feed adds one whole read per instruction")
	require.Equal(t, offBytes+int64(instructions)*int64(len(payload)), seamBytes)
	require.Equal(t, seamOpens, bothOpens, "enabling both feeds must not add a second whole read per instruction")
	require.Equal(t, seamBytes, bothBytes)
}

// TestExecutor_OrderedInstructionDiagnostics_DigestIsGateIndependent proves the
// emitted identity is the same end to end whether the seam feed runs: the
// reuse path and the independent path publish the identical keyed digest.
func TestExecutor_OrderedInstructionDiagnostics_DigestIsGateIndependent(t *testing.T) {
	digest := func(seam bool) ([32]byte, [][32]byte) {
		observer := &odiCaptureUsage{}
		call, _ := odiExecutorCall(t, strings.Repeat("policy;", 2048), 2)
		odiExecute(t, odiExecutor(t, seam, true, observer), call)
		require.Len(t, observer.events, 1)
		return observer.events[0].SystemPromptDigest, observer.events[0].SeamDigests
	}
	withSeam, seamVector := digest(true)
	require.NotEmpty(t, seamVector, "the seam fixture must actually feed the vector")
	require.NotEqual(t, [32]byte{}, withSeam)
	withoutSeam, noVector := digest(false)
	require.Empty(t, noVector)
	require.Equal(t, withSeam, withoutSeam, "the instruction identity must not depend on the seam gate")
}

// BenchmarkOrderedInstructionDiagnostics measures the producer pair the attempt
// path runs: the seam vector plus the ordered instruction identity. The only
// difference between the two cases is whether the identity reuses the leaves.
func BenchmarkOrderedInstructionDiagnostics(b *testing.B) {
	call := aipapi.Call{}
	for i := range 32 {
		call.Items = append(call.Items, odiInstructionItem("sys-"+strconv.Itoa(i), strings.Repeat("policy instruction;", 256)))
	}
	call.Items = append(call.Items, odiUserItem("hi"))
	key := seamTestKey()
	b.ReportAllocs()
	b.Run("without-reuse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			seamItemDigests(call, key)
			if _, ok := systemPromptDigestReusing(call, nil, key, orderedInstructionLeaves{}); !ok {
				b.Fatal("identity must be computable")
			}
		}
	})
	b.Run("with-reuse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			leaves := orderedInstructionLeaves{key: key, items: seamItemDigests(call, key)}
			if _, ok := systemPromptDigestReusing(call, nil, key, leaves); !ok {
				b.Fatal("identity must be computable")
			}
		}
	})
}

// BenchmarkOrderedSystemPromptDigestIndependent bounds the fallback path that
// runs when there is no reusable seam vector: the ordered identity still
// encodes and hashes every instruction exactly once.
func BenchmarkOrderedSystemPromptDigestIndependent(b *testing.B) {
	call := aipapi.Call{}
	for i := range 32 {
		call.Items = append(call.Items, odiInstructionItem("sys-"+strconv.Itoa(i), strings.Repeat("policy instruction;", 256)))
	}
	call.Items = append(call.Items, odiUserItem("hi"))
	key := seamTestKey()
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := systemPromptDigest(call, nil, key); !ok {
			b.Fatal("identity must be computable")
		}
	}
}
