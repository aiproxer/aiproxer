package geminigenerate

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

func expectedSigOpaque(sig []byte) string {
	raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(sig))
	return string(raw)
}

func TestHandleResponse_thoughtSignaturePart_emitsExactReasoningPartOnce(t *testing.T) {
	t.Parallel()
	s := &genaiStream{}
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{
				Parts: []*genai.Part{{
					Text:             "step-1",
					Thought:          true,
					ThoughtSignature: []byte("sig-1"),
				}},
			},
		}},
	}
	require.NoError(t, s.handleResponse(resp))
	events := stream.DrainPending(&s.pending)
	var exact, deltas int
	for _, ev := range events {
		switch ev.Kind {
		case aipapi.EventReasoningPart:
			exact++
			require.Equal(t, aipapi.ReasoningDialectGeminiThoughtV1, ev.Reasoning.Dialect)
			require.Equal(t, "step-1", ev.Reasoning.Text)
			require.Equal(t, expectedSigOpaque([]byte("sig-1")), string(ev.Reasoning.Opaque))
			require.NoError(t, aipapi.ValidateEventEnvelope(&ev))
		case aipapi.EventReasoningDelta:
			deltas++
		}
	}
	require.Equal(t, 1, exact)
	require.Zero(t, deltas, "exact part must not also emit a reasoning delta (no text duplication)")
}

func TestHandleResponse_functionCallSignature_emitsExactBeforeToolCall(t *testing.T) {
	t.Parallel()
	s := &genaiStream{}
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{
				Parts: []*genai.Part{{
					FunctionCall:     &genai.FunctionCall{Name: "search", Args: map[string]any{"q": "x"}},
					ThoughtSignature: []byte("sig-call"),
				}},
			},
		}},
	}
	require.NoError(t, s.handleResponse(resp))
	events := stream.DrainPending(&s.pending)
	events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished})
	exactIdx, toolIdx := -1, -1
	for i, ev := range events {
		if ev.Kind == aipapi.EventReasoningPart {
			exactIdx = i
			require.Empty(t, ev.Reasoning.Text)
			require.Equal(t, expectedSigOpaque([]byte("sig-call")), string(ev.Reasoning.Opaque))
		}
		if ev.Kind == aipapi.EventToolCallStarted {
			toolIdx = i
		}
	}
	require.GreaterOrEqual(t, exactIdx, 0)
	require.Greater(t, toolIdx, exactIdx)

	// Through the collector: exact part collected once, no delta text duplication.
	col, err := aipapi.Collect(context.Background(), aipapi.NewFixedEventStream(events))
	require.NoError(t, err)
	require.Len(t, col.ReasoningParts, 1)
	require.Zero(t, col.Reasoning.Len())
	require.Len(t, col.OrderedToolCalls(), 1)
}

func TestHandleResponse_signatureOnlyPart_emitsExact(t *testing.T) {
	t.Parallel()
	s := &genaiStream{}
	resp := &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{
				Parts: []*genai.Part{{ThoughtSignature: []byte("sig-solo")}},
			},
		}},
	}
	require.NoError(t, s.handleResponse(resp))
	events := stream.DrainPending(&s.pending)
	var exact int
	for _, ev := range events {
		if ev.Kind == aipapi.EventReasoningPart {
			exact++
			require.Equal(t, expectedSigOpaque([]byte("sig-solo")), string(ev.Reasoning.Opaque))
		}
	}
	require.Equal(t, 1, exact)
}

// A signature on a media part must not swallow the media: the exact sig
// part and the media event are both emitted (vendor shapes
// file_data_with_signature / inline_data_with_signature carry both).
func TestHandleResponse_signedMediaParts_emitSignatureAndMedia(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		part     *genai.Part
		wantSig  string
		wantKind aipapi.EventKind
		wantRef  string
	}{
		{
			name:     "fileData",
			part:     &genai.Part{FileData: &genai.FileData{FileURI: "https://example.test/img.png", MIMEType: "image/png"}, ThoughtSignature: []byte("sig-file")},
			wantSig:  "sig-file",
			wantKind: aipapi.EventAssistantImageRef,
			wantRef:  "https://example.test/img.png",
		},
		{
			name:     "inlineData",
			part:     &genai.Part{InlineData: &genai.Blob{Data: []byte("imgbytes"), MIMEType: "image/png"}, ThoughtSignature: []byte("sig-inline")},
			wantSig:  "sig-inline",
			wantKind: aipapi.EventAssistantImageRef,
			wantRef:  "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("imgbytes")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &genaiStream{}
			resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
				Content: &genai.Content{Parts: []*genai.Part{tc.part}},
			}}}
			require.NoError(t, s.handleResponse(resp))
			events := stream.DrainPending(&s.pending)
			var exact int
			var sawMedia bool
			for _, ev := range events {
				if ev.Kind == aipapi.EventReasoningPart {
					exact++
					require.Equal(t, expectedSigOpaque([]byte(tc.wantSig)), string(ev.Reasoning.Opaque))
				}
				if ev.Kind == tc.wantKind {
					sawMedia = true
					require.Equal(t, tc.wantRef, ev.AssistantRef)
				}
			}
			require.Equal(t, 1, exact, "signature must emit exactly one exact reasoning part")
			require.True(t, sawMedia, "signed media part must also emit its media event")
		})
	}
}
