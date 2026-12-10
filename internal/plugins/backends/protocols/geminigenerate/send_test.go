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
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	be := NewBackend(Config{BaseURL: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
	_, err = be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}})
	require.ErrorContains(t, err, "text exceeds")
	require.False(t, reached)
}

type declaredSource int64

func (s declaredSource) Len() int64                   { return int64(s) }
func (s declaredSource) SHA256() [32]byte             { return [32]byte{} }
func (s declaredSource) Open() (io.ReadCloser, error) { return nil, io.ErrUnexpectedEOF }

func TestSpilledInputsMatchInlineAcrossRetries(t *testing.T) {
	const instruction = " hello\n☃ "
	const prompt = " read <foo> & \"report\" "
	const output = `{"result":[1,true,"<report>"]}`
	inline := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(instruction)}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(prompt), {Kind: aipapi.PartImageRef, ImageRef: "data:image/png;base64,YQ=="}}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "call_1", ToolName: "read", Content: json.RawMessage(`{"id":2}`)}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1", Content: json.RawMessage(output)}}},
		},
		Options: aipapi.GenerationOptions{StopSequences: []string{}},
	}
	spilled := aipapi.CloneCall(inline)
	systemBlob, _ := blobfixture.New(t, instruction)
	promptBlob, _ := blobfixture.New(t, prompt)
	outputBlob, _ := blobfixture.New(t, output)
	spilled.Instructions[0].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: systemBlob}
	spilled.Messages[0].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: promptBlob}
	spilled.Messages[2].Parts[0].Content, spilled.Messages[2].Parts[0].ContentBlob = nil, outputBlob

	inlineSends := captureGenerateAttempts(t, inline)
	spilledSends := captureGenerateAttempts(t, spilled)
	for i := range inlineSends {
		require.True(t, bytes.Equal(inlineSends[i], spilledSends[i]), "provider request %d changed when spilled", i+1)
	}
}

func TestSpilledToolResultTextPreservesResponseObjectAcrossRetries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		response string
	}{
		{"object", ` {"result":1} `, `{"result":1}`},
		{"empty_object", `{}`, `{"output":{}}`},
		{"invalid_object", `{broken`, `{"output":"{broken"}`},
		{"plain_text", `done`, `{"output":"done"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inline := aipapi.Call{Messages: []aipapi.Message{
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "lookup", Text: tc.text}}},
			}}
			spilled := aipapi.CloneCall(inline)
			blob, _ := blobfixture.New(t, tc.text)
			spilled.Messages[0].Parts[0].Text, spilled.Messages[0].Parts[0].TextBlob = "", blob
			inlineSends := captureGenerateAttempts(t, inline)
			spilledSends := captureGenerateAttempts(t, spilled)
			for i := range inlineSends {
				require.JSONEq(t, string(inlineSends[i]), string(spilledSends[i]))
				var request struct {
					Contents []struct {
						Parts []struct {
							FunctionResponse struct{ Response json.RawMessage }
						}
					}
				}
				require.NoError(t, json.Unmarshal(spilledSends[i], &request))
				require.Len(t, request.Contents, 1)
				require.Len(t, request.Contents[0].Parts, 1)
				require.JSONEq(t, tc.response, string(request.Contents[0].Parts[0].FunctionResponse.Response))
			}
		})
	}
}

func captureGenerateAttempts(t *testing.T, call aipapi.Call) [][]byte {
	t.Helper()
	const firstHop = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"part-"}]},"continuationToken":"Y2hlY2twb2ludA==","finishReason":"CONTINUATION"}]}` + "\n\n"
	const lastHop = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"two"}]},"finishReason":"STOP"}]}` + "\n\n"
	type send struct {
		key string
		raw []byte
	}
	sends := make(chan send, 4)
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
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, googleErrorBody(401, "API key not valid.", "UNAUTHENTICATED", ""))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if bytes.Contains(raw, []byte(`"continuationToken":"Y2hlY2twb2ludA=="`)) {
			_, _ = io.WriteString(w, lastHop)
			return
		}
		if r.URL.Path != "/redirected" {
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, firstHop)
	}))
	defer srv.Close()

	be := NewBackend(Config{BaseURL: srv.URL, APIKeys: []string{"first", "second"}, HTTPClient: srv.Client()})
	stream, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.5-flash"}})
	require.NoError(t, err)
	collected, err := aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.Equal(t, "part-two", collected.Text.String())
	require.Len(t, sends, 4)
	var raw [][]byte
	for _, key := range []string{"first", "second", "second", "second"} {
		sent := <-sends
		require.Equal(t, key, sent.key)
		raw = append(raw, sent.raw)
	}
	return raw
}
