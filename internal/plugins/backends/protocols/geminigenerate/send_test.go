package geminigenerate

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestOpenRejectsOversizedSpilledPartBeforeProjection(t *testing.T) {
	reached := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	blob, err := aipapi.NewContentBlob(declaredSource(aipapi.MaxPartTextBytes + 1))
	require.NoError(t, err)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	be := NewBackend(Config{BaseURL: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
	_, err = be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}})
	require.ErrorContains(t, err, "text exceeds")
	require.False(t, reached)
}

func TestStreamParamsForCall_OrderedSpilledMatchesInline(t *testing.T) {
	const instruction = " hello\n\u2603 "
	const prompt = " read <foo> & \"report\" "
	const output = `{"result":[1,true,"<report>"]}`
	build := func(spilled bool) aipapi.Call {
		instr := aipapi.TextPart(instruction)
		textPart := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: prompt}
		result := &aipapi.ToolResultItem{CallID: "call_1", Name: "read", Output: output, RawOutput: true}
		if spilled {
			instr.Text, instr.TextBlob = "", mustBlob(t, instruction)
			textPart.Text, textPart.TextBlob = "", mustBlob(t, prompt)
			result.Output, result.OutputBlob = "", mustBlob(t, output)
		}
		return aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{instr}}},
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{textPart, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,YQ=="}}},
				{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "read", Arguments: string(json.RawMessage(`{"id":2}`))}},
				{Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: result},
			},
			Options: aipapi.GenerationOptions{StopSequences: []string{}},
		}
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
	inline := build(false)
	want, err := StreamParamsForCall(&inline, cand)
	require.NoError(t, err)
	spilled := build(true)
	promptBlob := spilled.Items[0].Content[0].TextBlob
	for range 2 {
		got, err := StreamParamsForCall(&spilled, cand)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Same(t, promptBlob, spilled.Items[0].Content[0].TextBlob)
	}
	raw, err := json.Marshal(gotResponse(t, want))
	require.NoError(t, err)
	require.JSONEq(t, output, string(raw))
}

func gotResponse(t *testing.T, sp StreamParams) map[string]any {
	t.Helper()
	for _, content := range sp.Contents {
		for _, part := range content.Parts {
			if part.FunctionResponse != nil {
				return part.FunctionResponse.Response
			}
		}
	}
	t.Fatal("no function response part in params")
	return nil
}

func TestStreamParamsForCall_OrderedSpilledToolResultPayloads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		raw      bool
		response string
	}{
		{"object", ` {"result":1} `, true, `{"result":1}`},
		{"empty_object", `{}`, true, `{"output":{}}`},
		{"array", `[1,true,"<x>"]`, true, `{"output":[1,true,"<x>"]}`},
		{"invalid_object", `{broken`, false, `{"output":"{broken"}`},
		{"plain_text", `done`, false, `{"output":"done"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func(spilled bool) aipapi.Call {
				result := &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", Output: tc.text, RawOutput: tc.raw}
				if spilled {
					result.Output, result.OutputBlob = "", mustBlob(t, tc.text)
				}
				return aipapi.Call{Items: []aipapi.Item{
					{Kind: aipapi.ItemKindToolCall, ID: "m1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: "{}"}},
					{Kind: aipapi.ItemKindToolResult, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolResult: result},
				}}
			}
			cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
			inline := build(false)
			want, err := StreamParamsForCall(&inline, cand)
			require.NoError(t, err)
			spilled := build(true)
			got, err := StreamParamsForCall(&spilled, cand)
			require.NoError(t, err)
			require.Equal(t, want, got, "spilled params differ from inline")
			raw, err := json.Marshal(gotResponse(t, got))
			require.NoError(t, err)
			require.JSONEq(t, tc.response, string(raw))
		})
	}
}

func TestStreamParamsForCall_OrderedWithdrawnBlob(t *testing.T) {
	text, withdraw := blobfixture.New(t, " \u2603 \"payload\"\n")
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: text}}},
	}}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}}
	withdraw()
	got, err := StreamParamsForCall(&call, cand)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.NotContains(t, err.Error(), "payload")
	require.Zero(t, got)
}

func mustBlob(t *testing.T, data string) *aipapi.ContentBlob {
	t.Helper()
	blob, _ := blobfixture.New(t, data)
	return blob
}

func TestOpenOrderedSpilledMatchesInlineAcrossCredentialFailover(t *testing.T) {
	const instruction = " hello\n\u2603 "
	const prompt = " read <foo> & \"report\" "
	const output = `{"result":[1,true,"<report>"]}`
	build := func(spilled bool) aipapi.Call {
		instr := aipapi.TextPart(instruction)
		textPart := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: prompt}
		result := &aipapi.ToolResultItem{CallID: "call_1", Name: "read", Output: output, RawOutput: true}
		if spilled {
			instr.Text, instr.TextBlob = "", mustBlob(t, instruction)
			textPart.Text, textPart.TextBlob = "", mustBlob(t, prompt)
			result.Output, result.OutputBlob = "", mustBlob(t, output)
		}
		return aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{instr}}},
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{textPart, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,YQ=="}}},
				{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "read", Arguments: string(json.RawMessage(`{"id":2}`))}},
				{Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: result},
			},
			Options: aipapi.GenerationOptions{StopSequences: []string{}},
		}
	}
	inlineSends := captureOrderedGenerateAttempts(t, build(false))
	spilledSends := captureOrderedGenerateAttempts(t, build(true))
	require.Len(t, spilledSends, len(inlineSends))
	require.GreaterOrEqual(t, len(inlineSends), 2, "expected failover across both credentials")
	for i := range inlineSends {
		require.True(t, bytes.Equal(inlineSends[i], spilledSends[i]), "provider request %d changed when spilled:\ninline:  %s\nspilled: %s", i+1, inlineSends[i], spilledSends[i])
	}
}

func captureOrderedGenerateAttempts(t *testing.T, call aipapi.Call) [][]byte {
	t.Helper()
	const done = "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done\"}]},\"finishReason\":\"STOP\"}]}\n\n"
	type send struct {
		key string
		raw []byte
	}
	sends := make(chan send, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || r.ContentLength != int64(len(raw)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		key := r.Header.Get("x-goog-api-key")
		select {
		case sends <- send{key, raw}:
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if key == "first" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, googleErrorBody(401, "API key not valid.", "UNAUTHENTICATED", ""))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, done)
	}))
	defer srv.Close()

	be := NewBackend(Config{BaseURL: srv.URL, APIKeys: []string{"first", "second"}, HTTPClient: srv.Client()})
	stream, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}})
	require.NoError(t, err)
	collected, err := aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.Equal(t, "Done", collected.Text.String())
	close(sends)
	var raw [][]byte
	var keys []string
	for sent := range sends {
		raw = append(raw, sent.raw)
		keys = append(keys, sent.key)
	}
	require.NotEmpty(t, raw)
	require.Equal(t, "first", keys[0], "first send must use the rejected credential")
	for _, key := range keys[1:] {
		require.Equal(t, "second", key)
	}
	return raw
}

type declaredSource int64

func (s declaredSource) Len() int64                   { return int64(s) }
func (s declaredSource) SHA256() [32]byte             { return [32]byte{} }
func (s declaredSource) Open() (io.ReadCloser, error) { return nil, io.ErrUnexpectedEOF }
