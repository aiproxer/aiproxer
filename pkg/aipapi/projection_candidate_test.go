package aipapi_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCandidateProjectionEntryPoints(t *testing.T) {
	legacy := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("instructions")}}}, Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}}
	items := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
	legacyTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
	orderedTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
	for _, tc := range []struct {
		name   string
		call   aipapi.Call
		target aipapi.LegacyProjectionTarget
	}{
		{"legacy-to-items", legacy, orderedTarget},
		{"items-to-legacy", items, legacyTarget},
		{"legacy unchanged", legacy, legacyTarget},
		{"items unchanged", items, orderedTarget},
		{"empty continuation", aipapi.Call{Items: []aipapi.Item{}, PreviousResponseID: "parent"}, legacyTarget},
		{"conflicting authority", aipapi.Call{Items: items.Items, Messages: legacy.Messages}, legacyTarget},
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
			require.Equal(t, aipapi.DeriveProtocolRequirements(adapted), reqs)
			if !aipapi.RequiresProjectionAdaptation(tc.call, tc.target.Caps) {
				require.Nil(t, positions)
				require.Equal(t, tc.call, adapted)
			}
		})
	}
	// A trajectory-less legacy call has no parts to project, so derivation
	// reads call-level facts directly and matches the legacy-candidate
	// verdict instead of failing trajectory validation only because the
	// candidate is ordered. Adaptation and feasibility stay strict: neither
	// can materialize it as items.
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
	adapted, err := aipapi.AdaptCallForCandidate(legacy, orderedTarget)
	require.NoError(t, err)
	reqs, err := aipapi.DeriveCandidateRequirements(legacy, orderedTarget.Caps, legacyTarget)
	require.NoError(t, err)
	require.Equal(t, aipapi.DeriveProtocolRequirements(adapted), reqs)
}

func TestCandidateProjectionIndependentEnvelope(t *testing.T) {
	value := 0.2
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}, Options: aipapi.GenerationOptions{Temperature: &value}, Tools: []aipapi.ToolDef{{Name: "t", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	before := aipapi.CloneCall(call)
	a, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
	require.NoError(t, err)
	require.Equal(t, []aipapi.AuthorityPosition{{Region: aipapi.AuthorityItems, Index: 0}}, positions)
	b, err := aipapi.AdaptCallForCandidate(call, target)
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
	for _, entry := range []string{"direct", "candidate", "candidate-with-positions"} {
		t.Run(entry, func(t *testing.T) {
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
				switch entry {
				case "direct":
					view, err := aipapi.ProjectItemsToLegacyView(call, target)
					require.NoError(t, err)
					return view.Instructions
				case "candidate":
					view, err := aipapi.AdaptCallForCandidate(call, target)
					require.NoError(t, err)
					return view.Instructions
				default:
					view, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
					require.NoError(t, err)
					require.Equal(t, []aipapi.AuthorityPosition{
						{Region: aipapi.AuthorityInstructions, Index: 0},
						{Region: aipapi.AuthorityInstructions, Index: 1},
						{Region: aipapi.AuthorityMessages, Index: 0},
					}, positions)
					return view.Instructions
				}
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
		})
	}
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
			call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("directive")}}}, Messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: json.RawMessage(`{}`)}}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "work", ContentBlob: blob}}},
			}}
			before := aipapi.CloneCall(call)
			a, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
			require.NoError(t, err)
			require.Nil(t, positions, "tool expansion must not invent occurrence coverage")
			require.Equal(t, 1, source.opens)
			require.Same(t, blob, a.Items[2].ToolResult.OutputBlob)
			require.Empty(t, a.Items[2].ToolResult.Output)
			b, err := aipapi.AdaptCallForCandidate(call, target)
			require.NoError(t, err)
			items, req, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
			require.NoError(t, err)
			candidateContent := aipapi.CloneCall(a).Items
			for i := range items {
				require.Nil(t, items[i].MessageEnvelope, "native helper must remain unmarked")
				require.NotNil(t, candidateContent[i].MessageEnvelope)
				candidateContent[i].MessageEnvelope = nil
			}
			require.Equal(t, candidateContent, items)
			require.NoError(t, aipapi.CheckProjectionFeasibility(call, target))
			candidateReq, err := aipapi.DeriveCandidateRequirements(call, target.Caps, target)
			require.NoError(t, err)
			require.Equal(t, aipapi.DeriveProtocolRequirements(a), candidateReq)
			require.Equal(t, aipapi.DeriveProtocolRequirements(call), req)
			require.Equal(t, 5, source.opens, "each conversion must independently verify the source")
			materialized, err := aipapi.MaterializeBlobs(a)
			require.NoError(t, err)
			require.Equal(t, tc.want, materialized.Items[2].ToolResult.Output)
			envelope := materialized.Items[2].MessageEnvelope
			require.NotNil(t, envelope)
			require.NotEmpty(t, envelope.GroupID)
			require.Equal(t, a.Items[2].MessageEnvelope, envelope, "materialization must retain conversion identity")
			require.Equal(t, b.Items[2].MessageEnvelope.GroupID, envelope.GroupID, "independent conversions of the same logical call are fingerprint-equal")
			require.Equal(t, aipapi.Item{
				Kind: aipapi.ItemKindToolResult, ID: "tool-result-2", Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "work", Output: tc.want, RawOutput: true},
				MessageEnvelope: &aipapi.MessageEnvelope{
					GroupID: envelope.GroupID, Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleTool,
				},
			}, materialized.Items[2])
			legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
			view, err := aipapi.ProjectItemsToLegacyView(a, legacyTarget)
			require.NoError(t, err)
			baselineView, err := aipapi.ProjectItemsToLegacyView(materialized, legacyTarget)
			require.NoError(t, err)
			got, err := aipapi.MaterializeBlobs(aipapi.Call{Instructions: view.Instructions, Messages: view.Messages})
			require.NoError(t, err)
			require.Equal(t, baselineView.Messages, got.Messages)
			a.Items[2].ToolResult.Name = "changed"
			require.Equal(t, "work", b.Items[2].ToolResult.Name)
			require.Equal(t, before, call)
		})
	}
}

func TestCandidateProjectionOrphanToolResultGroupMarkedUnavailable(t *testing.T) {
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("directive")}}},
				Messages:     tc.messages,
			}
			adapted, _, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
			require.NoError(t, err)
			require.NoError(t, adapted.Validate())
			seen := 0
			calls := 0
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

func TestCandidateProjectionRawResultPrecedenceAndFailure(t *testing.T) {
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	source := &testBlobSource{blobString: `{"unused":true}`, open: func() (io.ReadCloser, error) { return nil, errors.New("private path") }}
	blob := contentBlob(t, source)
	for _, custom := range []bool{false, true} {
		if custom {
			source = &testBlobSource{blobString: `"custom"`}
			blob = contentBlob(t, source)
		}
		call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
			Kind: aipapi.PartToolResult, ToolCallID: "c", Text: "explicit", ContentBlob: blob, CustomTool: custom,
		}}}}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
		require.NoError(t, err)
		require.False(t, items[0].ToolResult.RawOutput, "custom and explicit text precedence must not acquire ordinary raw semantics")
		if custom {
			require.Same(t, blob, items[0].ToolResult.CustomOutputBlob)
			require.Empty(t, items[0].ToolResult.Output)
		} else {
			require.Equal(t, "explicit", items[0].ToolResult.Output)
			require.Nil(t, items[0].ToolResult.OutputBlob)
		}
		if custom {
			require.Equal(t, 1, source.opens, "existing custom-result validation still reads its used raw output")
		} else {
			require.Zero(t, source.opens)
		}
	}
	data := "{" + strings.Repeat(" ", 8192) + "}"
	source = &testBlobSource{blobString: blobString(data), open: func() (io.ReadCloser, error) {
		return io.NopCloser(io.MultiReader(strings.NewReader(data[:5000]), iotest.ErrReader(errors.New("private path")))), nil
	}}
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("before")}},
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", ContentBlob: contentBlob(t, source)}}},
	}}
	got, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, target)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Equal(t, "Messages[1].Parts[0]: Part.Content: "+aipapi.ErrContentBlobRead.Error(), err.Error())
	require.Equal(t, aipapi.Call{}, got)
	require.Nil(t, positions)
	items, req, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Nil(t, items)
	require.Equal(t, aipapi.ProtocolRequirements{}, req)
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
					p := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: fmt.Sprint(i), ContentBlob: blob}
					switch kind {
					case "inline":
						p.ContentBlob, p.Content = nil, json.RawMessage(raw)
					case "text":
						p.ContentBlob, p.TextBlob = nil, blob
					case "custom":
						p.CustomTool = true
					}
					call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}})
				}
				caps := aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
				if kind == "same-authority" {
					caps = nil
				}
				target := aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
				out, err := aipapi.AdaptCallForCandidate(call, target)
				require.NoError(b, err)
				materialized, err := aipapi.MaterializeBlobs(out)
				require.NoError(b, err)
				if kind != "custom" && kind != "same-authority" {
					require.Equal(b, want, materialized.Items[0].ToolResult.Output)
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
		call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}})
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
			for _, ordered := range []bool{false, true} {
				name := size.name + "/inline/legacy-to-items"
				if spilled {
					name = size.name + "/spilled/legacy-to-items"
				}
				if ordered {
					name = strings.Replace(name, "legacy-to-items", "items-to-legacy", 1)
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
						if ordered {
							call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text, TextBlob: blob}}})
						} else {
							call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text, TextBlob: blob}}})
						}
					}
					caps := aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
					if ordered {
						caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
					}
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
}
