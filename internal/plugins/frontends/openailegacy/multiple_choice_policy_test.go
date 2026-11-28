package openailegacy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/openai/openai-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// OpenAI defines n as the optional choice count with a default of one.
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
// JSON object member names are compared as exact strings.
// https://www.rfc-editor.org/rfc/rfc8259#section-8.3
// Issue #2216 tracks AIProxer's interactive single-choice limit.
// https://github.com/aiproxer/aiproxer-enterprise/issues/2216
// The parameter-specific HTTP 400 uses the existing OpenAI error envelope.
// https://developers.openai.com/api/docs/guides/error-codes
func TestMountedChat_MultipleChoicePolicy(t *testing.T) {
	t.Parallel()

	var upstreamCalls atomic.Int32
	var captured atomic.Value
	upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
		StreamSSE: testChatSSEPayloadStream,
		OnRequestBody: func(body []byte) {
			captured.Store(body)
			upstreamCalls.Add(1)
		},
	}))
	t.Cleanup(upstream.Close)
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
	ex.Backends["stub"] = openailegacy.New(openailegacy.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test"})

	for _, tc := range []struct {
		name, control, errorCode, uppercase string
		stream, retained                    bool
	}{
		{name: "omitted"},
		{name: "ordinary null", control: `,"n":null`},
		{name: "retained null", control: `,"n":null`, stream: true, retained: true},
		{name: "ordinary single", control: `,"n":1`, stream: true},
		{name: "retained single", control: `,"n":1`, stream: true, retained: true},
		{name: "ordinary multiple", control: `,"n":2`, errorCode: "unsupported_parameter"},
		{name: "retained multiple", control: `,"n":2`, stream: true, retained: true, errorCode: "unsupported_parameter"},
		{name: "ordinary case shadow", control: `,"n":2,"N":1`, errorCode: "unsupported_parameter"},
		{name: "retained case shadow", control: `,"n":2,"N":1`, stream: true, retained: true, errorCode: "unsupported_parameter"},
		{name: "ordinary custom uppercase", control: `,"N":2`, uppercase: "2"},
		{name: "retained custom uppercase", control: `,"N":2`, stream: true, retained: true, uppercase: "2"},
		{name: "ordinary decimal", control: `,"n":2.0`, errorCode: "invalid_value"},
		{name: "retained decimal", control: `,"n":2.0`, stream: true, retained: true, errorCode: "invalid_value"},
		{name: "ordinary exponent", control: `,"n":2e0`, errorCode: "invalid_value"},
		{name: "retained exponent", control: `,"n":2e0`, stream: true, retained: true, errorCode: "invalid_value"},
		{name: "ordinary overflow", control: `,"n":9223372036854775808`, errorCode: "invalid_value"},
		{name: "retained overflow", control: `,"n":9223372036854775808`, stream: true, retained: true, errorCode: "invalid_value"},
		{name: "nonpositive", control: `,"n":0`, errorCode: "invalid_value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uppercase string
			exec := &lane2TestAssessorExecutor{canonicalExecFunc: func(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				uppercase = string(call.Extensions[openrouterwire.ExtraBodyExtPrefix+"N"])
				return ex.Execute(ctx, call)
			}}
			mux := http.NewServeMux()
			require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{
				Exec: exec, DefaultRoute: "stub:gpt-4o",
				LargePayload: frontendpipe.LargePayloadConfig{Enabled: tc.retained, ThresholdBytes: 20},
			}))
			body := fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"preserve my message"}],"stream":%t%s}`, tc.stream, tc.control)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			var proofErr error
			if tc.retained {
				handler, _ := mux.Handler(req)
				mounted, ok := handler.(*front.Handler)
				require.True(t, ok, "mounted handler type %T", handler)
				mounted.Spec().OnCandidateProof = func(_ *http.Request, res frontendpipe.CandidateProofResult) {
					proofErr = res.Err
				}
			}

			before := upstreamCalls.Load()
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if tc.retained {
				require.ErrorContains(t, proofErr, "unsupported or unknown body key")
				assert.Zero(t, exec.assessCalls.Load())
				assert.Zero(t, exec.executeLargeCalls.Load())
			}
			if tc.errorCode != "" {
				assert.Equal(t, http.StatusBadRequest, rr.Code, "%s", rr.Body)
				assert.Equal(t, before, upstreamCalls.Load(), "rejected request reached upstream")
				assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
				message := "n > 1 is unsupported, so set n to 1 or omit it"
				if tc.errorCode == "invalid_value" {
					message = "invalid value for n, which must be 1, null, or omitted"
				}
				wantError := fmt.Sprintf(`{"error":{"message":%q,"type":"invalid_request_error","param":"n","code":%q}}`, message, tc.errorCode)
				assert.JSONEq(t, wantError, rr.Body.String())
				return
			}

			require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
			require.Equal(t, before+1, upstreamCalls.Load())
			assert.Equal(t, tc.uppercase, uppercase)
			raw, ok := captured.Load().([]byte)
			require.True(t, ok, "missing upstream request")
			var sent struct{ Messages json.RawMessage }
			require.NoError(t, json.Unmarshal(raw, &sent))
			assert.JSONEq(t, `[{"role":"user","content":"preserve my message"}]`, string(sent.Messages))
			if tc.stream {
				assert.Contains(t, rr.Header().Get("Content-Type"), "text/event-stream")
				assert.Contains(t, rr.Body.String(), "hello from lane-2 wire E2E")
				assert.Contains(t, rr.Body.String(), "data: [DONE]")
				return
			}
			var completion openai.ChatCompletion
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &completion))
			require.Len(t, completion.Choices, 1)
			assert.Equal(t, "ok", completion.Choices[0].Message.Content)
		})
	}
}

func TestDecodeChatRequest_NativeMultipleChoiceFacts(t *testing.T) {
	t.Parallel()

	for _, count := range []string{"2", "2.0"} {
		t.Run(count, func(t *testing.T) {
			payload := fmt.Sprintf(`{"model":"gpt-4o","messages":[{"role":"user","content":"native batch"}],"n":%s}`, count)
			decoded, err := front.DecodeChatRequest([]byte(payload), front.DecodeOptions{RouteSelector: "stub:gpt-4o"})
			require.NoError(t, err)
			assert.Equal(t, "gpt-4o", decoded.Model)
			assert.Equal(t, []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("native batch")}}}, decoded.Call.Messages)
		})
	}
}
