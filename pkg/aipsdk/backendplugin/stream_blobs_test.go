package backendplugin_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func TestStreamingBlobNegotiationMatrix(t *testing.T) {
	t.Parallel()
	hostNew := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorStreamingBlobs,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}, {Name: backendplugin.FeatureStreamingBlobs}},
		DisableTransportRetries: true,
	}
	hostOld := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorReasoningEffortValues,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
		DisableTransportRetries: true,
	}
	pluginNew := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorStreamingBlobs,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}, {Name: backendplugin.FeatureStreamingBlobs}},
		DisableTransportRetries: true,
	}
	pluginOld := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorReasoningEffortValues,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
		DisableTransportRetries: true,
	}

	neg, err := backendplugin.Negotiate(hostNew, pluginNew)
	require.NoError(t, err)
	require.Equal(t, backendplugin.ProtocolMinorStreamingBlobs, neg.NegotiatedMinor)
	require.True(t, backendplugin.BlobStreamingNegotiated(neg))

	for name, tc := range map[string]struct {
		host, plugin backendplugin.ProtocolOffer
		wantMinor    uint32
	}{
		"new host old connector": {host: hostNew, plugin: pluginOld, wantMinor: backendplugin.ProtocolMinorReasoningEffortValues},
		"old host new connector": {host: hostOld, plugin: pluginNew, wantMinor: backendplugin.ProtocolMinorReasoningEffortValues},
		"new host plugin no feature": {host: hostNew, plugin: backendplugin.ProtocolOffer{
			Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorStreamingBlobs, DisableTransportRetries: true,
			Features: []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
		}, wantMinor: backendplugin.ProtocolMinorStreamingBlobs},
	} {
		t.Run(name, func(t *testing.T) {
			neg, err := backendplugin.Negotiate(tc.host, tc.plugin)
			require.NoError(t, err)
			require.Equal(t, tc.wantMinor, neg.NegotiatedMinor)
			require.False(t, backendplugin.BlobStreamingNegotiated(neg))
			require.NoError(t, backendplugin.ValidateNegotiationResult(tc.host, neg))
		})
	}
}

func TestStreamedInvocationBlobDescriptorRoundTrip(t *testing.T) {
	t.Parallel()
	payload := []byte("spilled connector payload")
	inv := streamedTextInvocation(payload)
	wire, err := backendplugin.InvocationToProto(inv)
	require.NoError(t, err)
	require.Len(t, wire.Blobs, 1)
	require.Len(t, wire.Blobs[0].Sha256, sha256.Size)

	decoded, err := backendplugin.InvocationFromProto(wire)
	require.NoError(t, err)
	require.Len(t, decoded.Blobs, 1)
	require.Equal(t, inv.Blobs[0].Slot, decoded.Blobs[0].Slot)
	require.NoError(t, decoded.Validate())
	require.ErrorIs(t, callFromInvocationError(decoded), backendplugin.ErrInvalidInvocation)

	stream := &scriptedStream{frames: []backendplugin.ClientFrame{chunkFrame("0", 0, payload, true)}}
	require.NoError(t, backendplugin.ResolveStreamedInvocation(stream, &decoded))
	require.Empty(t, decoded.Blobs)
	call, err := backendplugin.CallFromInvocation(decoded)
	require.NoError(t, err)
	require.True(t, call.HasItemAuthority())
	require.Equal(t, string(payload), call.Items[0].Content[0].Text)
	require.Equal(t, sha256.Sum256(payload), call.Items[0].Content[0].TextSHA256())
}

func TestStreamedInvocationIntegrityFailures(t *testing.T) {
	t.Parallel()
	payload := []byte("0123456789abcdef")
	inv := streamedTextInvocation(payload)

	tests := map[string]struct {
		frames []backendplugin.ClientFrame
		want   error
	}{
		"offset gap": {
			frames: []backendplugin.ClientFrame{chunkFrame("0", 1, payload[1:], true)},
			want:   backendplugin.ErrStreamedBlobCorrupt,
		},
		"early final": {
			frames: []backendplugin.ClientFrame{chunkFrame("0", 0, payload[:4], true)},
			want:   backendplugin.ErrStreamedBlobCorrupt,
		},
		"digest mismatch": {
			frames: []backendplugin.ClientFrame{chunkFrame("0", 0, []byte("not-the-payload"), true)},
			want:   backendplugin.ErrStreamedBlobCorrupt,
		},
		"wrong id": {
			frames: []backendplugin.ClientFrame{chunkFrame("other", 0, payload, true)},
			want:   backendplugin.ErrStreamedBlobCorrupt,
		},
		"abort": {
			frames: []backendplugin.ClientFrame{{Kind: backendplugin.ClientFrameBlobChunk, InstanceID: "i", BlobChunk: &backendplugin.InvocationBlobChunk{ID: "0", Abort: true}}},
			want:   backendplugin.ErrStreamedBlobTransfer,
		},
		"cancel": {
			frames: []backendplugin.ClientFrame{{Kind: backendplugin.ClientFrameCancel, InstanceID: "i", CancelReason: backendplugin.CancelReasonClient}},
			want:   context.Canceled,
		},
		"stream end": {
			frames: nil,
			want:   backendplugin.ErrStreamedBlobTransfer,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			candidate := inv
			stream := &scriptedStream{frames: tc.frames}
			err := backendplugin.ResolveStreamedInvocation(stream, &candidate)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestStreamedInvocationChunkBound(t *testing.T) {
	t.Parallel()
	payload := make([]byte, int(backendplugin.DefaultStreamedBlobChunkBytes)*2)
	inv := streamedTextInvocation(payload)
	oversized := backendplugin.DefaultStreamedBlobChunkBytes + 1
	stream := &scriptedStream{frames: []backendplugin.ClientFrame{
		chunkFrame("0", 0, payload[:oversized], false),
		chunkFrame("0", oversized, payload[oversized:], true),
	}}
	err := backendplugin.ResolveStreamedInvocation(stream, &inv)
	require.ErrorIs(t, err, backendplugin.ErrOversizedMessage)

	frame := backendplugin.ClientFrame{Kind: backendplugin.ClientFrameBlobChunk, InstanceID: "i", BlobChunk: &backendplugin.InvocationBlobChunk{
		ID: "0", Data: make([]byte, backendplugin.DefaultStreamedBlobChunkBytes+1),
	}}
	require.ErrorIs(t, frame.ValidateShape(), backendplugin.ErrOversizedMessage)
}

func TestPlanBlobTransferFallsBackForCustomOutput(t *testing.T) {
	t.Parallel()
	blob := mustBlob(t, "custom")
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "n", CustomOutputBlob: blob},
	}}}
	neg := backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs, EnabledFeatures: []string{backendplugin.FeatureStreamingBlobs, backendplugin.FeatureOrderedItems, backendplugin.FeatureExactOpenResponsesFields}}
	require.Empty(t, backendplugin.PlanBlobTransfer(neg, call))
}

func streamedTextInvocation(payload []byte) backendplugin.Invocation {
	text := ""
	inv := backendplugin.Invocation{
		RequestID: "req", AttemptID: "attempt", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "model",
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "m1", Status: "completed", Role: backendplugin.RoleUser,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Blobs: []backendplugin.InvocationBlob{{
			ID:     "0",
			Length: uint64(len(payload)),
			SHA256: sha256.Sum256(payload),
			Slot:   backendplugin.InvocationBlobSlot{Plane: backendplugin.InvocationBlobPlaneItemContent, ItemIndex: 0, PartIndex: 0, Field: backendplugin.InvocationBlobFieldText},
		}},
	}
	return inv
}

func chunkFrame(id string, offset uint64, data []byte, final bool) backendplugin.ClientFrame {
	return backendplugin.ClientFrame{
		Kind:       backendplugin.ClientFrameBlobChunk,
		InstanceID: "instance",
		BlobChunk:  &backendplugin.InvocationBlobChunk{ID: id, Offset: offset, Data: data, Final: final},
	}
}

func callFromInvocationError(inv backendplugin.Invocation) error {
	_, err := backendplugin.CallFromInvocation(inv)
	return err
}

type scriptedStream struct {
	frames []backendplugin.ClientFrame
	next   int
	sent   []backendplugin.ServerFrame
	neg    backendplugin.Negotiation
}

func (s *scriptedStream) Negotiation() backendplugin.Negotiation { return s.neg }

func (s *scriptedStream) Context() context.Context { return context.Background() }

func (s *scriptedStream) Recv() (backendplugin.ClientFrame, error) {
	if s.next >= len(s.frames) {
		return backendplugin.ClientFrame{}, io.EOF
	}
	frame := s.frames[s.next]
	s.next++
	return frame, nil
}

func (s *scriptedStream) Send(frame backendplugin.ServerFrame) error {
	s.sent = append(s.sent, frame)
	return nil
}

func TestForwardExecute_CancelDuringBlobTransferAcknowledgesWithdrawal(t *testing.T) {
	t.Parallel()
	inv := streamedTextInvocation([]byte("pending payload"))
	stream := &scriptedStream{
		neg: backendplugin.Negotiation{
			Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs,
			EnabledFeatures: []string{backendplugin.FeatureOrderedItems, backendplugin.FeatureStreamingBlobs, backendplugin.FeatureCancellationHandshake},
		},
		frames: []backendplugin.ClientFrame{
			{Kind: backendplugin.ClientFrameStart, InstanceID: "i", Invocation: &inv},
			{Kind: backendplugin.ClientFrameCancel, InstanceID: "i", CancelReason: backendplugin.CancelReasonClient},
		},
	}
	opened := false
	err := backendplugin.ForwardExecute(stream, func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
		opened = true
		return nil, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, opened)
	var validator backendplugin.StreamValidator
	for _, frame := range stream.sent {
		require.NoError(t, validator.Push(frame))
	}
	require.Len(t, stream.sent, 3)
	require.Equal(t, &backendplugin.CancelOutcome{Acknowledged: true, Reason: backendplugin.CancelReasonClient, Mode: backendplugin.CancelModeCloseOnly}, stream.sent[1].CancelOutcome)
	require.Equal(t, backendplugin.TerminalCancelled, stream.sent[2].Terminal.Status)
}

func mustBlob(t *testing.T, text string) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(testBlobSource{data: []byte(text)})
	require.NoError(t, err)
	return blob
}

type testBlobSource struct{ data []byte }

func (s testBlobSource) Len() int64       { return int64(len(s.data)) }
func (s testBlobSource) SHA256() [32]byte { return sha256.Sum256(s.data) }
func (s testBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func TestStreamedItemSlotsResolveToMaterializedCall(t *testing.T) {
	t.Parallel()
	textBlob := mustBlob(t, "item text")
	refusalBlob := mustBlob(t, "item refusal")
	fileBlob := mustBlob(t, "item file data")
	outputBlob := mustBlob(t, "tool output")
	partBlob := mustBlob(t, "structured part")
	call := aipapi.Call{
		ID: "req-items", Session: aipapi.SessionRef{ALegID: "aleg"},
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: textBlob}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, RefusalBlob: refusalBlob}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: fileBlob, FileMIME: "text/plain"}},
			},
			{
				Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted,
				ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup", Arguments: `{"q":"x"}`},
			},
			{
				Kind: aipapi.ItemKindToolResult, ID: "tr1", Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Name: "lookup", OutputBlob: outputBlob},
			},
			{
				Kind: aipapi.ItemKindToolCall, ID: "tc2", Status: aipapi.ItemStatusCompleted,
				ToolCall: &aipapi.ToolCallItem{CallID: "call-2", Name: "lookup2", Arguments: `{"q":"y"}`},
			},
			{
				Kind: aipapi.ItemKindToolResult, ID: "tr2", Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "call-2", Name: "lookup2", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: partBlob}}},
			},
		},
	}
	baseline, err := aipapi.MaterializeBlobs(call)
	require.NoError(t, err)

	neg := backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs, EnabledFeatures: []string{backendplugin.FeatureStreamingBlobs, backendplugin.FeatureOrderedItems, backendplugin.FeatureExactOpenResponsesFields}}
	inv := backendplugin.Invocation{RequestID: "req-items", AttemptID: "attempt", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "model", Blobs: backendplugin.PlanBlobTransfer(neg, call)}
	require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, neg))
	require.Len(t, inv.Blobs, 5)
	require.NoError(t, inv.Validate())
	blobs := append([]backendplugin.InvocationBlob(nil), inv.Blobs...)

	var frames []backendplugin.ClientFrame
	for _, blob := range blobs {
		data, err := io.ReadAll(mustOpen(t, blob.Source))
		require.NoError(t, err)
		require.Len(t, data, int(blob.Length))
		frames = append(frames, chunkFrame(blob.ID, 0, data, true))
	}
	require.NoError(t, backendplugin.ResolveStreamedInvocation(&scriptedStream{frames: frames}, &inv))
	decoded, err := backendplugin.CallFromInvocation(inv)
	require.NoError(t, err)
	require.Equal(t, baseline.Items, decoded.Items)
}

func mustOpen(t *testing.T, blob *aipapi.ContentBlob) io.ReadCloser {
	t.Helper()
	require.NotNil(t, blob)
	r, err := blob.Open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func toolCallItem(callID, name string, args []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(args)}
}
