package aipapi_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCandidateProjectionEntryPoints(t *testing.T) {
	items := envelopeCall(t,
		[]aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("instructions")}}},
		[]aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}},
	)
	legacyTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
	orderedTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
	for _, tc := range []struct {
		name   string
		call   aipapi.Call
		target aipapi.LegacyProjectionTarget
	}{
		{"items-to-legacy", items, legacyTarget},
		{"items unchanged", items, orderedTarget},
		{"empty continuation", aipapi.Call{Items: []aipapi.Item{}, PreviousResponseID: "parent"}, legacyTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := aipapi.CloneCall(tc.call)
			adapted, positions, adaptErr := aipapi.AdaptCallForCandidateWithPositions(tc.call, tc.target)
			plain, plainErr := aipapi.AdaptCallForCandidate(tc.call, tc.target)
			feasibleErr := aipapi.CheckProjectionFeasibility(tc.call, tc.target)
			reqs, reqErr := aipapi.DeriveCandidateRequirements(tc.call, tc.target.Caps, tc.target)
			require.Equal(t, adaptErr, plainErr)
			require.Equal(t, adaptErr, feasibleErr)
			require.Equal(t, adaptErr, reqErr)
			require.Equal(t, before, tc.call)
			if adaptErr != nil {
				return
			}
			require.Equal(t, plain, adapted)
			wantReqs := aipapi.DeriveProtocolRequirements(adapted)
			if tc.call.HasItemAuthority() && aipapi.RequiresProjectionAdaptation(tc.call, tc.target.Caps) {
				// Legacy candidates receive re-expressed obligations: no
				// ordered-items capability.
				wantReqs.Capabilities = slices.DeleteFunc(wantReqs.Capabilities, func(c aipapi.Capability) bool {
					return c == aipapi.CapabilityOrderedItems
				})
				if len(wantReqs.Capabilities) == 0 {
					wantReqs.Capabilities = nil
				}
			}
			require.Equal(t, wantReqs, reqs)
			if !aipapi.RequiresProjectionAdaptation(tc.call, tc.target.Caps) {
				require.Nil(t, positions)
				require.Equal(t, tc.call, adapted)
			}
		})
	}
	// A trajectory-less call has no parts to project, so derivation
	// reads call-level facts directly and matches the legacy-candidate
	// verdict instead of failing trajectory validation only because the
	// candidate is ordered. Adaptation and feasibility stay strict.
	emptyLegacy := aipapi.Call{}
	emptyAdapted, emptyAdaptErr := aipapi.AdaptCallForCandidate(emptyLegacy, orderedTarget)
	require.Error(t, emptyAdaptErr)
	require.Equal(t, aipapi.Call{}, emptyAdapted)
	require.Error(t, aipapi.CheckProjectionFeasibility(emptyLegacy, orderedTarget))
	emptyReqs, err := aipapi.DeriveCandidateRequirements(emptyLegacy, orderedTarget.Caps, orderedTarget)
	require.NoError(t, err)
	require.Equal(t, aipapi.DeriveProtocolRequirements(emptyLegacy), emptyReqs)
	legacyEmptyReqs, err := aipapi.DeriveCandidateRequirements(emptyLegacy, legacyTarget.Caps, legacyTarget)
	require.NoError(t, err)
	require.Equal(t, legacyEmptyReqs, emptyReqs)
	// The effective capability argument controls the target authority, not target.Caps.
	adapted, err := aipapi.AdaptCallForCandidate(items, orderedTarget)
	require.NoError(t, err)
	reqs, err := aipapi.DeriveCandidateRequirements(items, orderedTarget.Caps, legacyTarget)
	require.NoError(t, err)
	require.Equal(t, aipapi.DeriveProtocolRequirements(adapted), reqs)
}

func TestCandidateProjectionIndependentEnvelope(t *testing.T) {
	value := 0.2
	call := envelopeCall(t, nil, []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}})
	call.Options = aipapi.GenerationOptions{Temperature: &value}
	call.Tools = []aipapi.ToolDef{{Name: "t", Parameters: json.RawMessage(`{"type":"object"}`)}}
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	before := aipapi.CloneCall(call)
	// Callers clone before adaptation (the executor does); adaptation
	// itself returns the call it was given.
	a, positions, err := aipapi.AdaptCallForCandidateWithPositions(aipapi.CloneCall(call), target)
	require.NoError(t, err)
	require.Nil(t, positions, "no adaptation is required for an ordered candidate")
	b, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	require.NoError(t, err)
	*a.Options.Temperature = 0.9
	a.Tools[0].Parameters[0] = '['
	a.Items[0].Content[0].Text = "changed"
	require.Equal(t, before, call)
	require.Equal(t, 0.2, *b.Options.Temperature)
	require.Equal(t, before.Tools, b.Tools)
	require.Equal(t, "hello", b.Items[0].Content[0].Text)
}

func TestReverseProjectionInstructionIsolation(t *testing.T) {
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	call := aipapi.Call{
		Instructions: []aipapi.Message{
			{
				Role: aipapi.RoleDeveloper, Name: new("guide"), Metadata: map[string]string{"marker": "original"},
				Parts: []aipapi.Part{aipapi.TextPart("original"), {Kind: aipapi.PartImageRef, ImageRef: "image", Content: json.RawMessage(`"high"`)}},
			},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialect("openai-responses"), Text: "reasoning", Opaque: json.RawMessage(`{"x":1}`),
			}}}},
		},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "history"}}}},
	}
	require.NoError(t, call.Validate())
	before := aipapi.CloneCall(call)
	project := func() []aipapi.Message {
		view, err := aipapi.ProjectItemsToLegacyView(call, target)
		require.NoError(t, err)
		return view.Instructions
	}
	a, sibling := project(), project()
	a[0].Parts[0].Text = "candidate mutation"
	a[0].Parts[1].Content[1] = 'l'
	*a[0].Name = "changed"
	a[0].Metadata["marker"] = "changed"
	a[1].Parts[0].Reasoning.Text = "changed"
	a[1].Parts[0].Reasoning.Opaque[2] = 'y'
	require.Equal(t, before, call, "projected instructions must not mutate the source")
	require.Equal(t, before.Instructions, sibling, "independent projections must not share mutable instructions")
}

type projectionFileBlob struct {
	path   string
	length int64
	digest [32]byte
}

func (s projectionFileBlob) Len() int64                   { return s.length }
func (s projectionFileBlob) SHA256() [32]byte             { return s.digest }
func (s projectionFileBlob) Open() (io.ReadCloser, error) { return os.Open(s.path) }

func TestCandidateProjectionRawResult(t *testing.T) {
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"object", " \t{\"x\":\"雪\\u003c\"}\r\n", " \t{\"x\":\"雪\\u003c\"}\r\n"},
		{"array", "[ 1,\"x\" ]", "[ 1,\"x\" ]"},
		{"malformed-object", "{unfinished", "{unfinished"},
		{"quoted", `"decoded\noutput"`, `"decoded\noutput"`},
		{"null", " null ", " null "},
		{"scalar", " 12 ", " 12 "},
		{"late-object", strings.Repeat(" ", 4096) + "{}", strings.Repeat(" ", 4096) + "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &testBlobSource{blobString: blobString(tc.raw)}
			blob := contentBlob(t, source)
			call := envelopeCall(t,
				[]aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("directive")}}},
				[]aipapi.Message{
					{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: json.RawMessage(`{}`)}}},
					{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "work", ContentBlob: blob}}},
				})
			before := aipapi.CloneCall(call)
			a, positions, err := aipapi.AdaptCallForCandidateWithPositions(aipapi.CloneCall(call), target)
			require.NoError(t, err)
			require.Nil(t, positions, "no adaptation is required for an ordered candidate")
			require.Zero(t, source.opens, "identity adaptation must not open the raw blob")
			require.Same(t, blob, a.Items[1].ToolResult.OutputBlob)
			require.Empty(t, a.Items[1].ToolResult.Output)
			b, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
			require.NoError(t, err)
			require.NoError(t, aipapi.CheckProjectionFeasibility(call, target))
			candidateReq, err := aipapi.DeriveCandidateRequirements(call, target.Caps, target)
			require.NoError(t, err)
			require.Equal(t, aipapi.DeriveProtocolRequirements(a), candidateReq)
			materialized, err := aipapi.MaterializeBlobs(a)
			require.NoError(t, err)
			require.Equal(t, tc.want, materialized.Items[1].ToolResult.Output)
			envelope := materialized.Items[1].MessageEnvelope
			require.NotNil(t, envelope)
			require.NotEmpty(t, envelope.GroupID)
			require.Equal(t, a.Items[1].MessageEnvelope, envelope, "materialization must retain envelope identity")
			require.Equal(t, b.Items[1].MessageEnvelope.GroupID, envelope.GroupID, "independent clones of the same logical call are fingerprint-equal")
			require.Equal(t, aipapi.Item{
				Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "work", Output: tc.want, RawOutput: true},
				MessageEnvelope: &aipapi.MessageEnvelope{
					GroupID: envelope.GroupID, Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleTool,
				},
			}, materialized.Items[1])
			legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
			view, err := aipapi.ProjectItemsToLegacyView(a, legacyTarget)
			require.NoError(t, err)
			require.Same(t, blob, view.Messages[1].Parts[0].ContentBlob)
			baselineView, err := aipapi.ProjectItemsToLegacyView(materialized, legacyTarget)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(baselineView.Messages[1].Parts[0].Content))
			a.Items[1].ToolResult.Name = "changed"
			require.Equal(t, "work", b.Items[1].ToolResult.Name)
			require.Equal(t, before, call)
		})
	}
}

func TestToolResultEnvelopeCorrelationUnavailableMarking(t *testing.T) {
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	resultPart := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", Content: []byte(`{"ok":true}`)}
	callPart := aipapi.Part{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: []byte(`{}`)}
	cases := []struct {
		name        string
		messages    []aipapi.Message
		wantUnavail bool
		wantCalls   []bool
	}{
		{
			name: "orphan results without preceding call",
			messages: []aipapi.Message{
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{resultPart, resultPart}},
			},
			wantUnavail: true,
		},
		{
			name: "result correlated with preceding call",
			messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{callPart}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{resultPart}},
			},
			wantUnavail: false,
			wantCalls:   []bool{false},
		},
		{
			name: "duplicate preceding calls",
			messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{callPart}},
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{callPart}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{resultPart}},
			},
			wantUnavail: true,
			wantCalls:   []bool{false, true},
		},
	}
	instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("directive")}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := envelopeCall(t, instructions, tc.messages)
			// Mark correlation exactly as the deleted conversion did:
			// orphan or ambiguously correlated results carry the
			// unavailable flag on their envelopes.
			for i := range call.Items {
				switch {
				case call.Items[i].Kind == aipapi.ItemKindToolResult && tc.wantUnavail:
					call.Items[i].MessageEnvelope.ToolCorrelationUnavailable = true
				case call.Items[i].Kind == aipapi.ItemKindToolCall && tc.wantCalls != nil:
					// overwritten below by ordinal
				}
			}
			calls := 0
			for i := range call.Items {
				if call.Items[i].Kind == aipapi.ItemKindToolCall {
					if tc.wantCalls != nil {
						call.Items[i].MessageEnvelope.ToolCorrelationUnavailable = tc.wantCalls[calls]
					}
					calls++
				}
			}
			adapted, _, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
			require.NoError(t, err)
			require.NoError(t, adapted.Validate())
			seen := 0
			calls = 0
			for _, item := range adapted.Items {
				if item.Kind == aipapi.ItemKindToolCall {
					if tc.wantCalls != nil {
						require.Less(t, calls, len(tc.wantCalls))
						require.NotNil(t, item.MessageEnvelope)
						require.Equal(t, tc.wantCalls[calls], item.MessageEnvelope.ToolCorrelationUnavailable)
					}
					calls++
					continue
				}
				if item.Kind != aipapi.ItemKindToolResult {
					continue
				}
				seen++
				require.NotNil(t, item.MessageEnvelope)
				require.Equal(t, tc.wantUnavail, item.MessageEnvelope.ToolCorrelationUnavailable)
			}
			require.Positive(t, seen)
			if tc.wantCalls != nil {
				require.Equal(t, len(tc.wantCalls), calls)
			}
		})
	}
}

func TestRawResultPrecedence(t *testing.T) {
	t.Run("explicit text wins", func(t *testing.T) {
		call := aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: "explicit"}},
		}}
		require.NoError(t, call.Validate())
		require.False(t, call.Items[1].ToolResult.RawOutput, "explicit text must not acquire ordinary raw semantics")
		require.Equal(t, "explicit", call.Items[1].ToolResult.Output)
		require.Nil(t, call.Items[1].ToolResult.OutputBlob)
	})
	t.Run("custom blob retained", func(t *testing.T) {
		source := &testBlobSource{blobString: `"custom"`}
		blob := contentBlob(t, source)
		call := aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: "custom"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", CustomOutputBlob: blob}},
		}}
		require.NoError(t, call.Validate())
		require.False(t, call.Items[1].ToolResult.RawOutput, "custom precedence must not acquire ordinary raw semantics")
		require.Same(t, blob, call.Items[1].ToolResult.CustomOutputBlob)
		require.Empty(t, call.Items[1].ToolResult.Output)
	})
}

func BenchmarkCandidateRawResultProjection(b *testing.B) {
	for _, size := range []struct {
		name         string
		width, count int
	}{
		{"32KiB", 32 << 10, 1}, {"1MiB", 1 << 20, 1}, {"5MiB", 5 << 20, 1}, {"20MiB", 5 << 20, 4},
	} {
		for _, kind := range []string{"object", "array", "inline", "text", "custom", "quoted", "long-whitespace", "same-authority"} {
			b.Run(size.name+"/"+kind, func(b *testing.B) {
				raw := `{"data":"` + strings.Repeat("x", size.width-11) + `"}`
				want := raw
				switch kind {
				case "array":
					raw = `["` + strings.Repeat("x", size.width-4) + `"]`
					want = raw
				case "quoted", "custom":
					want = strings.Repeat("x", size.width-2)
					raw = `"` + want + `"`
				case "long-whitespace":
					raw = strings.Repeat(" ", 4096) + `{"data":"` + strings.Repeat("x", size.width-4096-11) + `"}`
					want = raw
				}
				path := filepath.Join(b.TempDir(), "raw-result")
				require.NoError(b, os.WriteFile(path, []byte(raw), 0o600))
				blob, err := aipapi.NewContentBlob(projectionFileBlob{path: path, length: int64(len(raw)), digest: sha256.Sum256([]byte(raw))})
				require.NoError(b, err)
				var call aipapi.Call
				for i := range size.count {
					id := fmt.Sprint(i)
					call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: id, Name: "work"}})
					tr := &aipapi.ToolResultItem{CallID: id, RawOutput: true, OutputBlob: blob}
					switch kind {
					case "inline":
						tr.Output, tr.OutputBlob = raw, nil
					case "text":
						tr.RawOutput, tr.OutputBlob = false, blob
					case "custom":
						tr.RawOutput, tr.CustomOutputBlob, tr.OutputBlob = false, blob, nil
					}
					call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: tr})
				}
				caps := aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
				if kind == "same-authority" {
					caps = nil
				}
				target := aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
				out, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
				require.NoError(b, err)
				materialized, err := aipapi.MaterializeBlobs(out)
				require.NoError(b, err)
				if kind != "custom" && kind != "same-authority" {
					require.Equal(b, want, materialized.Items[1].ToolResult.Output)
				}
				b.Logf("fixture bytes=%d parts=%d sha256=%x storage=plain-file", len(raw), size.count, sha256.Sum256([]byte(raw)))
				b.SetBytes(int64(len(raw) * size.count))
				b.ReportAllocs()
				for b.Loop() {
					out, err = aipapi.AdaptCallForCandidate(call, target)
					if err != nil {
						b.Fatal(err)
					}
				}
				runtime.KeepAlive(out)
			})
		}
	}
}

func BenchmarkCandidateProjectionSameAuthority(b *testing.B) {
	text := strings.Repeat("a", 4096)
	var call aipapi.Call
	for range 8 {
		call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}})
	}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	target := aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
	b.ReportAllocs()
	for b.Loop() {
		_, err := aipapi.DeriveCandidateRequirements(call, caps, target)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCandidateProjectionRequirements(b *testing.B) {
	for _, size := range []struct {
		name         string
		count, width int
	}{{"32KiB", 8, 4096}, {"1MiB", 32, 32768}, {"5MiB", 128, 40960}, {"20MiB", 256, 81920}} {
		for _, spilled := range []bool{false, true} {
			name := size.name + "/inline/items-to-legacy"
			if spilled {
				name = size.name + "/spilled/items-to-legacy"
			}
			b.Run(name, func(b *testing.B) {
				text := strings.Repeat("a", size.width)
				var blob *aipapi.ContentBlob
				if spilled {
					path := filepath.Join(b.TempDir(), "fragment")
					require.NoError(b, os.WriteFile(path, []byte(text), 0o600))
					var err error
					blob, err = aipapi.NewContentBlob(projectionFileBlob{path: path, length: int64(len(text)), digest: sha256.Sum256([]byte(text))})
					require.NoError(b, err)
					text = ""
				}
				var call aipapi.Call
				for range size.count {
					call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text, TextBlob: blob}}})
				}
				caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
				target := aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
				b.ReportAllocs()
				for b.Loop() {
					_, err := aipapi.DeriveCandidateRequirements(call, caps, target)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
