package bedrock_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	"github.com/aiproxer/aiproxer/internal/refbackend/bedrock"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const anthropicBedrockModel = "anthropic.claude-3-7-sonnet-20250219-v1:0"

func thinkingContentPart(text, signature string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      text,
		Signature: signature,
	}}
}

func redactedContentPart(data string) aipapi.ContentPart {
	opaque, err := json.Marshal(map[string]string{"type": "redacted_thinking", "data": data})
	if err != nil {
		panic(err)
	}
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		Opaque:  opaque,
	}}
}

func callWithAssistantContent(content []aipapi.ContentPart) aipapi.Call {
	return aipapi.Call{
		ID: "bedrock-reasoning",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: content},
			{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next"}}},
		},
	}
}

func assistantReasoningBlocks(t *testing.T, in *bedrockruntime.ConverseStreamInput) []types.ReasoningContentBlock {
	t.Helper()
	for _, msg := range in.Messages {
		if msg.Role != types.ConversationRoleAssistant {
			continue
		}
		var out []types.ReasoningContentBlock
		for _, block := range msg.Content {
			if rc, ok := block.(*types.ContentBlockMemberReasoningContent); ok {
				out = append(out, rc.Value)
			}
		}
		return out
	}
	t.Fatal("no assistant message in Converse input")
	return nil
}

func TestModelCapabilities_reasoningReplayClaimByFamily(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool
	}{
		{"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-3-7-sonnet-20250219-v1:0", true},
		{anthropicBedrockModel, true},
		{"us.anthropic.claude-sonnet-4-6", true},
		{"eu.anthropic.claude-haiku-4-5-20251001-v1:0", true},
		{"anthropic.claude-v2", false},
		{"anthropic.claude-2", false},
		{"anthropic.claude-instant-1", false},
		{"amazon.titan-text-express-v1", false},
		{"amazon.nova-pro-v1:0", false},
		{"us.amazon.nova-lite-v1:0", false},
		{"meta.llama3-70b-instruct-v1:0", false},
		{"", false},
		{"m", false},
	}
	for _, tc := range cases {
		_, ok := backend.ModelCapabilities(tc.model)[aipapi.CapabilityReasoningReplay]
		if ok != tc.want {
			t.Errorf("ModelCapabilities(%q) reasoning_replay=%v want %v", tc.model, ok, tc.want)
		}
	}
}

func TestModelReplaySupport_byFamilyAndUnsignedNarrowing(t *testing.T) {
	t.Parallel()
	signed := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", "sig-a"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	signedEmptyText := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("", "sig-only"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	unsigned := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", ""),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	mixed := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("one", "sig-a"),
		thinkingContentPart("two", ""),
		redactedContentPart("blob"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	redactedOnly := callWithAssistantContent([]aipapi.ContentPart{
		redactedContentPart("blob"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})

	both := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1, aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	redactedOnlyWant := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	cases := []struct {
		name  string
		model string
		call  aipapi.Call
		want  []aipapi.ReasoningDialect
	}{
		{"anthropic signed", anthropicBedrockModel, signed, both},
		{"anthropic signed empty text", anthropicBedrockModel, signedEmptyText, both},
		{"anthropic unsigned withheld", anthropicBedrockModel, unsigned, redactedOnlyWant},
		{"anthropic mixed withheld", anthropicBedrockModel, mixed, redactedOnlyWant},
		{"anthropic redacted only keeps both claims", anthropicBedrockModel, redactedOnly, both},
		{"anthropic arn signed", "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-3-7-sonnet-20250219-v1:0", signed, both},
		{"titan signed claiming nothing", "amazon.titan-text-express-v1", signed, nil},
		{"nova signed claiming nothing", "amazon.nova-pro-v1:0", signed, nil},
		{"claude-v2 signed claiming nothing", "anthropic.claude-v2", signed, nil},
		{"empty model claiming nothing", "", signed, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := backend.ModelReplaySupport(tc.model, tc.call)
			for _, d := range tc.want {
				if !slices.Contains(got.Dialects, d) {
					t.Fatalf("dialects = %v want contains %v (all %v)", got.Dialects, d, tc.want)
				}
			}
			if len(got.Dialects) != len(tc.want) {
				t.Fatalf("dialects = %v want exactly %v", got.Dialects, tc.want)
			}
		})
	}
}

func TestBackendResolveReplaySupport_wiring(t *testing.T) {
	t.Parallel()
	be := newTestBedrock(t, backend.Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
	})
	signed := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", "sig-a"),
		redactedContentPart("blob"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	unsigned := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", ""),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cases := []struct {
		name  string
		model string
		call  aipapi.Call
		want  []aipapi.ReasoningDialect
	}{
		{"anthropic signed both", anthropicBedrockModel, signed, []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1, aipapi.ReasoningDialectAnthropicThinkingV1}},
		{"anthropic unsigned redacted only", anthropicBedrockModel, unsigned, []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
		{"titan empty", "amazon.titan-text-express-v1", signed, nil},
		{"nova empty", "amazon.nova-pro-v1:0", signed, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: tc.model}}
			got := execbackend.EffectiveReplaySupport(context.Background(), be, tc.call, cand)
			if !slices.Equal(got.Dialects, tc.want) {
				t.Fatalf("EffectiveReplaySupport = %v want %v", got.Dialects, tc.want)
			}
		})
	}
}

func TestConverseStreamInputForCall_signedThinkingAndRedactedEmit(t *testing.T) {
	t.Parallel()
	data := "ab+c/d=="
	call := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", "sig-a"),
		redactedContentPart(data),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatalf("signed thinking + redacted must project and emit: %v", err)
	}
	blocks := assistantReasoningBlocks(t, in)
	if len(blocks) != 2 {
		t.Fatalf("reasoning blocks = %d want 2: %+v", len(blocks), blocks)
	}
	textBlock, ok := blocks[0].(*types.ReasoningContentBlockMemberReasoningText)
	if !ok {
		t.Fatalf("block 0 type = %T want reasoningText", blocks[0])
	}
	if aws.ToString(textBlock.Value.Text) != "plan" || aws.ToString(textBlock.Value.Signature) != "sig-a" {
		t.Fatalf("reasoningText = %+v want plan/sig-a", textBlock.Value)
	}
	redactedBlock, ok := blocks[1].(*types.ReasoningContentBlockMemberRedactedContent)
	if !ok {
		t.Fatalf("block 1 type = %T want redactedContent", blocks[1])
	}
	if string(redactedBlock.Value) != data {
		t.Fatalf("redacted blob = %q want raw data bytes %q (SDK applies the single wire base64 layer)", redactedBlock.Value, data)
	}
}

func TestConverseStreamInputForCall_emptyTextSignedThinkingPreserved(t *testing.T) {
	t.Parallel()
	call := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("", "sig-only"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
	in, err := backend.ConverseStreamInputForCall(&call, cand)
	if err != nil {
		t.Fatalf("empty-text signed thinking must project: %v", err)
	}
	blocks := assistantReasoningBlocks(t, in)
	if len(blocks) != 1 {
		t.Fatalf("reasoning blocks = %d want 1", len(blocks))
	}
	textBlock, ok := blocks[0].(*types.ReasoningContentBlockMemberReasoningText)
	if !ok {
		t.Fatalf("block type = %T want reasoningText", blocks[0])
	}
	if textBlock.Value.Text == nil || *textBlock.Value.Text != "" {
		t.Fatalf("text pointer = %v want non-nil empty", textBlock.Value.Text)
	}
	if aws.ToString(textBlock.Value.Signature) != "sig-only" {
		t.Fatalf("signature = %q want sig-only", aws.ToString(textBlock.Value.Signature))
	}
}

func TestConverseStreamInputForCall_redactedEmptyDataEmitsEmptyBlob(t *testing.T) {
	t.Parallel()
	for _, opaque := range []string{`{"type":"redacted_thinking","data":""}`, `{"type":"redacted_thinking"}`} {
		call := callWithAssistantContent([]aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
				Opaque:  json.RawMessage(opaque),
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		})
		cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
		in, err := backend.ConverseStreamInputForCall(&call, cand)
		if err != nil {
			t.Fatalf("opaque %s: %v", opaque, err)
		}
		blocks := assistantReasoningBlocks(t, in)
		if len(blocks) != 1 {
			t.Fatalf("opaque %s: reasoning blocks = %d want 1", opaque, len(blocks))
		}
		redactedBlock, ok := blocks[0].(*types.ReasoningContentBlockMemberRedactedContent)
		if !ok {
			t.Fatalf("opaque %s: block type = %T want redactedContent", opaque, blocks[0])
		}
		if len(redactedBlock.Value) != 0 {
			t.Fatalf("opaque %s: blob = %q want empty (mirrors Anthropic backend empty data)", opaque, redactedBlock.Value)
		}
	}
}

func redactedRawContentPart(opaque string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		Opaque:  json.RawMessage(opaque),
	}}
}

func TestModelReplaySupport_whitespaceSignatureAndRedactedEnvelopeNarrowing(t *testing.T) {
	t.Parallel()
	both := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1, aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	thinkingOnly := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1}
	redactedOnlyWant := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	cases := []struct {
		name  string
		parts []aipapi.ContentPart
		want  []aipapi.ReasoningDialect
	}{
		{"whitespace-only signature withheld", []aipapi.ContentPart{thinkingContentPart("plan", "   "), {Kind: aipapi.ContentPartText, Text: "answer"}}, redactedOnlyWant},
		{"whitespace-padded signature signed", []aipapi.ContentPart{thinkingContentPart("plan", "  sig-a  "), {Kind: aipapi.ContentPartText, Text: "answer"}}, both},
		{"wrong-type redacted withheld", []aipapi.ContentPart{redactedRawContentPart(`{"type":"something_else","data":"xyz"}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, thinkingOnly},
		{"malformed redacted withheld", []aipapi.ContentPart{redactedRawContentPart(`{"type":`), {Kind: aipapi.ContentPartText, Text: "answer"}}, thinkingOnly},
		{"missing-type redacted withheld", []aipapi.ContentPart{redactedRawContentPart(`{}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, thinkingOnly},
		{"wrong-type redacted with signed thinking", []aipapi.ContentPart{thinkingContentPart("plan", "sig-a"), redactedRawContentPart(`{"type":"something_else","data":"xyz"}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, thinkingOnly},
		{"wrong-type redacted and unsigned thinking withheld both", []aipapi.ContentPart{thinkingContentPart("plan", ""), redactedRawContentPart(`{"type":"something_else","data":"xyz"}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, nil},
		{"empty data correct type declared", []aipapi.ContentPart{redactedRawContentPart(`{"type":"redacted_thinking","data":""}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, both},
		{"correct type missing data declared", []aipapi.ContentPart{redactedRawContentPart(`{"type":"redacted_thinking"}`), {Kind: aipapi.ContentPartText, Text: "answer"}}, both},
		{"missing opaque declared", []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1}}, {Kind: aipapi.ContentPartText, Text: "answer"}}, both},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := callWithAssistantContent(tc.parts)
			got := backend.ModelReplaySupport(anthropicBedrockModel, call)
			if len(got.Dialects) != len(tc.want) {
				t.Fatalf("dialects = %v want exactly %v", got.Dialects, tc.want)
			}
			for _, d := range tc.want {
				if !slices.Contains(got.Dialects, d) {
					t.Fatalf("dialects = %v want contains %v (all %v)", got.Dialects, d, tc.want)
				}
			}
		})
	}
}

func TestConverseStreamInputForCall_whitespaceSignatureRejected(t *testing.T) {
	t.Parallel()
	call := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", "   "),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
	if _, err := backend.ConverseStreamInputForCall(&call, cand); err == nil {
		t.Fatal("whitespace-only signature must be treated as unsigned and never emit to Bedrock")
	}
}

func TestConverseStreamInputForCall_redactedInvalidEnvelopeRejected(t *testing.T) {
	t.Parallel()
	for _, opaque := range []string{`{"type":"something_else","data":"xyz"}`, `{}`, `{"type":`} {
		call := callWithAssistantContent([]aipapi.ContentPart{
			redactedRawContentPart(opaque),
			{Kind: aipapi.ContentPartText, Text: "answer"},
		})
		cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
		if _, err := backend.ConverseStreamInputForCall(&call, cand); err == nil {
			t.Fatalf("opaque %s: invalid redacted envelope must fail closed, not relabel or admit losslessly", opaque)
		}
	}
}

func TestConverseStreamInputForCall_unsignedThinkingRejected(t *testing.T) {
	t.Parallel()
	call := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", ""),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
	if _, err := backend.ConverseStreamInputForCall(&call, cand); err == nil {
		t.Fatal("unsigned Anthropic thinking must never emit to Bedrock (admission withholds, emit/projection defend)")
	} else if !strings.Contains(strings.ToLower(err.Error()), "reasoning") {
		t.Fatalf("error should name reasoning, got %v", err)
	}
}

func TestConverseStreamInputForCall_foreignDialectRejected(t *testing.T) {
	t.Parallel()
	call := callWithAssistantContent([]aipapi.ContentPart{
		{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    "plan",
		}},
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
	if _, err := backend.ConverseStreamInputForCall(&call, cand); err == nil {
		t.Fatal("foreign reasoning dialect must hard-error at Bedrock emit/projection")
	}
}

func TestConverseStreamInputForCall_nonAnthropicModelReasoningRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		model string
		part  aipapi.ContentPart
	}{
		{"nova signed thinking", "amazon.nova-pro-v1:0", thinkingContentPart("plan", "sig-a")},
		{"nova redacted", "amazon.nova-pro-v1:0", redactedContentPart("blob")},
		{"titan signed thinking", "amazon.titan-text-express-v1", thinkingContentPart("plan", "sig-a")},
		{"claude-v2 signed thinking", "anthropic.claude-v2", thinkingContentPart("plan", "sig-a")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := callWithAssistantContent([]aipapi.ContentPart{
				tc.part,
				{Kind: aipapi.ContentPartText, Text: "answer"},
			})
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: tc.model}}
			if _, err := backend.ConverseStreamInputForCall(&call, cand); err == nil {
				t.Fatalf("%s: reasoning must not emit (no declaration, explicit strip upstream)", tc.name)
			}
		})
	}
}

// TestRedactedSerdeWire_singleBase64Layer pins the byte contract through the
// pinned SDK serializer: canonical Anthropic data string bytes are the SDK
// blob Value, and the wire JSON string is exactly one base64 layer over
// those bytes (LiteLLM converse_redacted_content(data) == base64(data.encode())).
// A data string that is itself valid base64 must survive unchanged: the SDK
// blob decode on capture is the only decode, never a second one.
func TestRedactedSerdeWire_singleBase64Layer(t *testing.T) {
	t.Parallel()
	datas := map[string]string{
		"plus_slash_equals":   "ab+c/d==",
		"valid_base64_itself": "YUhWc2JHOD0=", // base64("aGVsbG8="): a second decode layer would corrupt it
		"non_ascii":           "café-✓-+/=",
	}
	for name, data := range datas {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := callWithAssistantContent([]aipapi.ContentPart{
				redactedContentPart(data),
				{Kind: aipapi.ContentPartText, Text: "answer"},
			})
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
			in, err := backend.ConverseStreamInputForCall(&call, cand)
			if err != nil {
				t.Fatal(err)
			}
			captured := make(chan []byte, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured <- body
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"stop here","__type":"ValidationException"}`))
			}))
			t.Cleanup(srv.Close)
			cfg, err := awsconfig.LoadDefaultConfig(context.Background(),
				awsconfig.WithRegion("us-east-1"),
				awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")))
			if err != nil {
				t.Fatal(err)
			}
			cli := bedrockruntime.NewFromConfig(cfg, func(o *bedrockruntime.Options) {
				o.BaseEndpoint = aws.String(srv.URL)
				o.EndpointOptions.DisableHTTPS = true
			})
			_, _ = cli.ConverseStream(context.Background(), in)
			var body []byte
			select {
			case body = <-captured:
			default:
				t.Fatal("capture server never received the ConverseStream request")
			}
			var wire struct {
				Messages []struct {
					Role    string `json:"role"`
					Content []struct {
						ReasoningContent *struct {
							RedactedContent string `json:"redactedContent"`
						} `json:"reasoningContent"`
					} `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("wire body %s: %v", body, err)
			}
			var got string
			for _, msg := range wire.Messages {
				if msg.Role != "assistant" {
					continue
				}
				for _, block := range msg.Content {
					if block.ReasoningContent != nil {
						got = block.ReasoningContent.RedactedContent
					}
				}
			}
			want := base64.StdEncoding.EncodeToString([]byte(data))
			if got != want {
				t.Fatalf("wire redactedContent = %q want single-base64 %q (body %s)", got, want, body)
			}
			if got == base64.StdEncoding.EncodeToString([]byte(want)) {
				t.Fatalf("wire redactedContent double-encoded: %q", got)
			}
			decoded, err := base64.StdEncoding.DecodeString(got)
			if err != nil || string(decoded) != data {
				t.Fatalf("wire decode = %q err %v want canonical data %q", decoded, err, data)
			}
		})
	}
}

func TestIntegration_bedrockReasoningCaptureSignatureAndRedacted(t *testing.T) {
	t.Parallel()
	datas := map[string]string{
		"plus_slash_equals":   "ab+c/d==",
		"valid_base64_itself": "YUhWc2JHOD0=",
		"non_ascii":           "café-✓-+/=",
	}
	for name, data := range datas {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			enc := eventstream.NewEncoder()
			events := []struct {
				eventType string
				payload   map[string]any
			}{
				{"messageStart", map[string]any{"role": "assistant"}},
				{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"reasoningContent": map[string]any{"text": "plan"}}}},
				{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"reasoningContent": map[string]any{"signature": "sig-a"}}}},
				{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
				{"contentBlockDelta", map[string]any{"contentBlockIndex": 1, "delta": map[string]any{"reasoningContent": map[string]any{"redactedContent": base64.StdEncoding.EncodeToString([]byte(data))}}}},
				{"contentBlockStop", map[string]any{"contentBlockIndex": 1}},
				{"contentBlockDelta", map[string]any{"contentBlockIndex": 2, "delta": map[string]any{"text": "answer"}}},
				{"contentBlockStop", map[string]any{"contentBlockIndex": 2}},
				{"messageStop", map[string]any{"stopReason": "end_turn"}},
			}
			for _, ev := range events {
				appendEventFrame(t, &buf, enc, ev.eventType, ev.payload)
			}
			srv := httptest.NewServer(bedrock.NewHandler(bedrock.Config{StreamEvents: buf.Bytes()}))
			t.Cleanup(srv.Close)
			be := newTestBedrock(t, backend.Config{
				Region:          "us-east-1",
				AccessKeyID:     "AKID",
				SecretAccessKey: "SECRET",
				BaseEndpoint:    srv.URL,
				DisableHTTPS:    true,
				HTTPClient:      srv.Client(),
			})
			call := aipapi.Call{
				ID:    "capture",
				Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
			}
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: anthropicBedrockModel}}
			es, err := be.Open(context.Background(), call, cand)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = es.Close() }()
			var gotEvents []aipapi.Event
			for {
				ev, err := es.Recv(context.Background())
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("recv: %v (events %+v)", err, gotEvents)
				}
				gotEvents = append(gotEvents, ev)
			}
			var sawText, sawSig, sawOpaque bool
			wantOpaque, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": data})
			for _, ev := range gotEvents {
				switch ev.Kind {
				case aipapi.EventReasoningDelta:
					if ev.Delta != "plan" {
						t.Fatalf("reasoning delta = %q want plan", ev.Delta)
					}
					sawText = true
				case aipapi.EventReasoningSignatureDelta:
					if ev.Signature != "sig-a" {
						t.Fatalf("signature delta = %q want sig-a", ev.Signature)
					}
					sawSig = true
				case aipapi.EventReasoningOpaqueDelta:
					sawOpaque = true
					if string(ev.Opaque) != string(wantOpaque) {
						t.Fatalf("opaque = %s want canonical %s", ev.Opaque, wantOpaque)
					}
				}
			}
			if !sawText || !sawSig || !sawOpaque {
				t.Fatalf("capture incomplete text=%v sig=%v opaque=%v events=%+v", sawText, sawSig, sawOpaque, gotEvents)
			}
		})
	}
}

// Claude 3 / 3.5 ids predate extended thinking (3.7 Sonnet was the first
// thinking-capable Claude), so they must not declare reasoning replay:
// admission degrades history explicitly instead of sending reasoningContent
// blocks the model cannot honor.
func TestModelCapabilities_preThinkingClaudeNoReasoningReplayClaim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool
	}{
		{"anthropic.claude-3-sonnet-20240229-v1:0", false},
		{"anthropic.claude-3-opus-20240229-v1:0", false},
		{"anthropic.claude-3-haiku-20240307-v1:0", false},
		{"anthropic.claude-3-5-sonnet-20240620-v1:0", false},
		{"anthropic.claude-3-5-sonnet-20241022-v2:0", false},
		{"anthropic.claude-3-5-haiku-20241022-v1:0", false},
		{"us.anthropic.claude-3-5-sonnet-20241022-v2:0", false},
		{"eu.anthropic.claude-3-5-haiku-20241022-v1:0", false},
		{"arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-3-5-sonnet-20240620-v1:0", false},
		{"anthropic.claude-3-7-sonnet-20250219-v1:0", true},
		{"us.anthropic.claude-3-7-sonnet-20250219-v1:0", true},
	}
	for _, tc := range cases {
		_, ok := backend.ModelCapabilities(tc.model)[aipapi.CapabilityReasoningReplay]
		if ok != tc.want {
			t.Errorf("ModelCapabilities(%q) reasoning_replay=%v want %v", tc.model, ok, tc.want)
		}
	}

	signed := callWithAssistantContent([]aipapi.ContentPart{
		thinkingContentPart("plan", "sig-a"),
		{Kind: aipapi.ContentPartText, Text: "answer"},
	})
	if got := backend.ModelReplaySupport("anthropic.claude-3-5-sonnet-20240620-v1:0", signed); len(got.Dialects) != 0 {
		t.Fatalf("pre-thinking model replay support = %v want empty", got.Dialects)
	}
	// Pre-thinking ids keep the rest of their caps (parallel tool calls).
	caps := backend.ModelCapabilities("anthropic.claude-3-5-sonnet-20240620-v1:0")
	if _, ok := caps[aipapi.CapabilityParallelToolCalls]; !ok {
		t.Fatal("claude-3-5 must keep parallel tool calls; only the replay claim is withheld")
	}
}

// Characterization for the narrowing scan: unsigned thinking that rides in
// Instructions (projected by NormalizedItems) withholds the thinking claim.
func TestModelReplaySupport_instructionsUnsignedThinkingWithheld(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "bedrock-instructions-reasoning",
		Instructions: []aipapi.Message{{
			Role: aipapi.RoleAssistant,
			Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan",
			}}},
		}},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	got := backend.ModelReplaySupport(anthropicBedrockModel, call)
	want := []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}
	if !slices.Equal(got.Dialects, want) {
		t.Fatalf("dialects = %v want %v (unsigned thinking in instructions withheld)", got.Dialects, want)
	}
}

// Signature/redacted deltas are Anthropic-dialect artifacts. On a
// non-Anthropic candidate they must not be captured as Anthropic signed /
// opaque history that a later Claude attempt would replay.
func TestIntegration_bedrockNonAnthropicCaptureOmitsSignatureAndRedacted(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	enc := eventstream.NewEncoder()
	events := []struct {
		eventType string
		payload   map[string]any
	}{
		{"messageStart", map[string]any{"role": "assistant"}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"reasoningContent": map[string]any{"text": "plan"}}}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"reasoningContent": map[string]any{"signature": "sig-a"}}}},
		{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 1, "delta": map[string]any{"reasoningContent": map[string]any{"redactedContent": base64.StdEncoding.EncodeToString([]byte("blob"))}}}},
		{"contentBlockStop", map[string]any{"contentBlockIndex": 1}},
		{"contentBlockDelta", map[string]any{"contentBlockIndex": 2, "delta": map[string]any{"text": "answer"}}},
		{"contentBlockStop", map[string]any{"contentBlockIndex": 2}},
		{"messageStop", map[string]any{"stopReason": "end_turn"}},
	}
	for _, ev := range events {
		appendEventFrame(t, &buf, enc, ev.eventType, ev.payload)
	}
	srv := httptest.NewServer(bedrock.NewHandler(bedrock.Config{StreamEvents: buf.Bytes()}))
	t.Cleanup(srv.Close)
	be := newTestBedrock(t, backend.Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
		BaseEndpoint:    srv.URL,
		DisableHTTPS:    true,
		HTTPClient:      srv.Client(),
	})
	call := aipapi.Call{
		ID:    "capture-nova",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "amazon.nova-pro-v1:0"}}
	es, err := be.Open(context.Background(), call, cand)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	var sawText bool
	for {
		ev, err := es.Recv(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch ev.Kind {
		case aipapi.EventReasoningDelta:
			sawText = true
		case aipapi.EventReasoningSignatureDelta:
			t.Fatalf("non-Anthropic signature delta captured as Anthropic history: %+v", ev)
		case aipapi.EventReasoningOpaqueDelta:
			t.Fatalf("non-Anthropic redacted delta captured as Anthropic history: %+v", ev)
		}
	}
	if !sawText {
		t.Fatal("reasoning text delta must still be captured for non-Anthropic models")
	}
}
