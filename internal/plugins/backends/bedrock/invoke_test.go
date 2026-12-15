package bedrock_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	"github.com/aiproxer/aiproxer/internal/refclient/refclienttest"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// orderedCall converts an ordinary legacy fixture to its ordered
// item-authority equivalent via the production candidate adaptation, so
// mapper tests exercise the ordered path at equal assertion strength.
func orderedCall(t *testing.T, call aipapi.Call) aipapi.Call {
	t.Helper()
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	ordered, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	if err != nil {
		t.Fatalf("adapt fixture to ordered: %v", err)
	}
	if !ordered.HasItemAuthority() {
		t.Fatal("fixture must carry item authority after adaptation")
	}
	return ordered
}

func TestConverseStreamInputForCall_validateRejectsInvalidCall(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{ID: "bad", Items: nil}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	_, err := backend.ConverseStreamInputForCall(&call, cand)
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestConverseStreamInputForCall_textOnly(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:      "t1",
		Options: aipapi.GenerationOptions{StopSequences: []string{"END", "done"}},
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	}
	cand := routing.AttemptCandidate{
		Primary: routing.Primary{Backend: backend.ID, Model: "anthropic.claude-3-haiku-20240307-v1:0"},
	}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(in.ModelId) != "anthropic.claude-3-haiku-20240307-v1:0" {
		t.Fatalf("model: %v", in.ModelId)
	}
	if in.InferenceConfig == nil || !slices.Equal(in.InferenceConfig.StopSequences, []string{"END", "done"}) {
		t.Fatalf("stop sequences: %+v", in.InferenceConfig)
	}
	if len(in.Messages) != 1 || in.Messages[0].Role != "user" {
		t.Fatalf("messages: %+v", in.Messages)
	}
}

func TestConverseStreamInputForCall_modelFromExtensions(t *testing.T) {
	t.Parallel()
	rawModel, _ := json.Marshal("us.anthropic.foo")
	call := aipapi.Call{
		ID:         "t2",
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
		Extensions: map[string]json.RawMessage{"bedrock.modelId": rawModel},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID}}
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(in.ModelId) != "us.anthropic.foo" {
		t.Fatalf("model: %v", in.ModelId)
	}
}

func TestConverseStreamInputForCall_systemInstructions(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "sys",
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("Be brief.")},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.System) != 1 {
		t.Fatalf("system len: %d", len(in.System))
	}
}

// The Converse Message role allows system in the ordered messages array.
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Message.html
func TestConverseStreamInputForCall_preservesInlineSystemHistory(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "leading instruction"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}}, {Kind: aipapi.ItemKindMessage, ID: "m4", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next question"}}}, {Kind: aipapi.ItemKindMessage, ID: "m5", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline instruction"}}}}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.System) != 1 || len(in.Messages) != 4 {
		t.Fatalf("want one leading system block and four conversation turns, got %d and %d", len(in.System), len(in.Messages))
	}
	leading, ok := in.System[0].(*types.SystemContentBlockMemberText)
	if !ok || leading.Value != "leading instruction" {
		t.Fatalf("leading system block = %+v", in.System[0])
	}
	wantRoles := []types.ConversationRole{"user", "assistant", "user", "system"}
	wantText := []string{"question", "answer", "next question", "inline instruction"}
	for i, message := range in.Messages {
		if message.Role != wantRoles[i] || len(message.Content) != 1 {
			t.Fatalf("message %d: %+v", i, message)
		}
		block, ok := message.Content[0].(*types.ContentBlockMemberText)
		if !ok || block.Value != wantText[i] {
			t.Fatalf("message %d content = %+v, want %q", i, message.Content, wantText[i])
		}
	}
}

func TestConverseStreamInputForCall_maxOutputTokensInt32Bound(t *testing.T) {
	t.Parallel()
	maxTok := math.MaxInt32
	call := aipapi.Call{
		ID:      "mt",
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Options: aipapi.GenerationOptions{MaxOutputTokens: &maxTok},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if in.InferenceConfig == nil || in.InferenceConfig.MaxTokens == nil {
		t.Fatal("expected InferenceConfig.MaxTokens")
	}
	if aws.ToInt32(in.InferenceConfig.MaxTokens) != math.MaxInt32 {
		t.Fatalf("MaxTokens: %v", in.InferenceConfig.MaxTokens)
	}
}

func TestConverseStreamInputForCall_multimodalWireJSON(t *testing.T) {
	t.Parallel()
	png := refclienttest.ReadRefclientFixture(t, "tiny.png")
	pdf := refclienttest.ReadRefclientFixture(t, "minimal.pdf")
	pngB64 := base64.StdEncoding.EncodeToString(png)
	pdfB64 := base64.StdEncoding.EncodeToString(pdf)

	call := aipapi.Call{
		ID:    "mm",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64," + pngB64}, {Kind: aipapi.ContentPartFileRef, FileRef: "data:application/pdf;base64," + pdfB64, FileMIME: "application/pdf", FileName: "f.pdf"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, pngB64) || !strings.Contains(s, `"Format":"png"`) {
		t.Fatalf("expected png image payload in wire json: %s", s)
	}
	if !strings.Contains(s, pdfB64) || !strings.Contains(s, `"Format":"pdf"`) {
		t.Fatalf("expected pdf document payload in wire json: %s", s)
	}
}

func TestConverseStreamInputForCall_toolsAndToolChoice(t *testing.T) {
	t.Parallel()
	schema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"q": map[string]any{"type": "string"},
		},
	})
	call := aipapi.Call{
		ID:    "tools",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "weather?"}}}},
		Tools: []aipapi.ToolDef{{
			Name:        "get_weather",
			Description: "wx",
			Parameters:  schema,
		}},
		ToolChoice: aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: "get_weather"},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	if in.ToolConfig == nil || len(in.ToolConfig.Tools) != 1 {
		t.Fatalf("tool config: %+v", in.ToolConfig)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "get_weather") {
		t.Fatalf("expected tool name in json: %s", s)
	}
}

func TestUpstreamError_returnsResponseError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"invalid request","__type":"ValidationException"}`))
	}))
	t.Cleanup(srv.Close)

	cfg, err := awsconfig.LoadDefaultConfig(
		context.Background(),
		awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")),
	)
	if err != nil {
		t.Fatal(err)
	}
	cli := bedrockruntime.NewFromConfig(cfg, func(o *bedrockruntime.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.EndpointOptions.DisableHTTPS = true
	})
	_, err = cli.ConverseStream(context.Background(), &bedrockruntime.ConverseStreamInput{
		ModelId: aws.String("m"),
		Messages: []types.Message{{
			Role:    types.ConversationRoleUser,
			Content: []types.ContentBlock{&types.ContentBlockMemberText{Value: "x"}},
		}},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	var respErr *smithyhttp.ResponseError
	if !errors.As(err, &respErr) {
		t.Fatalf("expected *smithyhttp.ResponseError, got %T: %v", err, err)
	}
	if respErr.HTTPStatusCode() != http.StatusBadRequest {
		t.Fatalf("status: %d", respErr.HTTPStatusCode())
	}
}

func TestConverseStreamInputForCall_toolResultMessage(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "tool-res",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "call the tool"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "toolu_01", Name: "tool", Arguments: string(json.RawMessage(`{}`))}}, {Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "toolu_01", Output: string(json.RawMessage(`{"ok":true}`)), RawOutput: true}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
	call = orderedCall(t, call)
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "ToolUseId") || !strings.Contains(s, "toolu_01") {
		t.Fatalf("expected toolResult mapping, got: %s", s)
	}
}

func TestConverseStreamInputForCall_envelopeToolCallWirePreserved(t *testing.T) {
	t.Parallel()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "m"}}
	// 2601-06A: canonical tool-call carrier (id/name on the part); the
	// checked projection no longer accepts envelope-only legacy carriers.
	envelope := aipapi.Call{
		ID:    "wire-envelope",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "go"}}}, {Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c9", Name: "w", Arguments: string(json.RawMessage(`{"x":2}`))}}},
		Tools: []aipapi.ToolDef{{Name: "w", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	envelopeIn, err := backend.ConverseStreamInputForCall(&envelope, cand)
	if err != nil {
		t.Fatalf("envelope legacy: %v", err)
	}
	ordered := aipapi.Call{
		ID: "wire-envelope",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "go"}}},
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c9", Name: "w", Arguments: `{"x":2}`}},
		},
		Tools: []aipapi.ToolDef{{Name: "w", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	orderedIn, err := backend.ConverseStreamInputForCall(&ordered, cand)
	if err != nil {
		t.Fatalf("ordered: %v", err)
	}
	envelopeWire, err := json.Marshal(envelopeIn)
	if err != nil {
		t.Fatal(err)
	}
	orderedWire, err := json.Marshal(orderedIn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(orderedWire), "c9") {
		t.Fatalf("ordered wire missing tool use id: %s", orderedWire)
	}
	if string(envelopeWire) != string(orderedWire) {
		t.Fatalf("ordered wire differs from envelope legacy wire\nenvelope: %s\nordered: %s", envelopeWire, orderedWire)
	}
}
