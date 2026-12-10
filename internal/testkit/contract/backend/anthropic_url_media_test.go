package backend_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/bedrock"
	backchat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	backresponses "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	anthropic "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	gemini "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	frontanthropic "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	anthropicMediaImageURL    = "https://media.example.invalid/image.png?signature=a%2Fb"
	anthropicMediaDocumentURL = "https://media.example.invalid/document.pdf?signature=a%2Fb"
)

func decodeAnthropicMedia(t *testing.T, content string) *aipapi.Call {
	t.Helper()
	raw := []byte(`{"model":"fixture","max_tokens":64,"messages":[{"role":"user","content":[` + content + `]}]}`)
	decoded, err := frontanthropic.DecodeMessageRequest(raw, frontanthropic.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	return legacyAnthropicCall(t, decoded.Call)
}

func TestAnthropicURLMedia_NativeSources(t *testing.T) {
	t.Parallel()
	// Claude Messages, Vision and PDF support describe these URL and base64 source unions.
	// https://platform.claude.com/docs/en/claude_api_primer#vision
	// https://platform.claude.com/docs/en/build-with-claude/pdf-support#process-pdfs-with-claude
	call := decodeAnthropicMedia(t, `
		{"type":"image","source":{"type":"url","url":"`+anthropicMediaImageURL+`"}},
		{"type":"document","source":{"type":"url","url":"`+anthropicMediaDocumentURL+`"}},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}},
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}}
	`)
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}
	params, err := anthropic.ParamsForCall(call, candidate)
	require.NoError(t, err)
	require.Len(t, params.Messages, 1)
	raw, err := json.Marshal(params.Messages[0].Content)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"type":"image","source":{"type":"url","url":"`+anthropicMediaImageURL+`"}},
		{"type":"document","source":{"type":"url","url":"`+anthropicMediaDocumentURL+`"}},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}},
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}}
	]`, string(raw))
}

func TestAnthropicURLMedia_ImageCarrierByBackend(t *testing.T) {
	t.Parallel()
	call := decodeAnthropicMedia(t, `{"type":"image","source":{"type":"url","url":"`+anthropicMediaImageURL+`"}}`)
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}
	// OpenAI Images and vision, Giving a model images as input.
	// https://developers.openai.com/api/docs/guides/images-vision#giving-a-model-images-as-input
	chat, err := backchat.ParamsForCall(call, candidate)
	require.NoError(t, err)
	raw, err := json.Marshal(chat.Messages)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+anthropicMediaImageURL+`"}}]}]`, string(raw))

	responses, err := backresponses.ParamsForCall(call, candidate)
	require.NoError(t, err)
	raw, err = json.Marshal(responses.Input)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","content":[{"type":"input_image","image_url":"`+anthropicMediaImageURL+`","detail":"auto"}]}]`, string(raw))

	// Gemini File input methods, External HTTP / Signed URLs.
	// https://aistudio.google.com/docs/file-input-methods#external-urls
	modernGemini := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-4-hydrogen"}}
	gen, err := gemini.StreamParamsForCall(call, modernGemini)
	require.NoError(t, err)
	require.Len(t, gen.Contents, 1)
	require.Len(t, gen.Contents[0].Parts, 1)
	require.NotNil(t, gen.Contents[0].Parts[0].FileData)
	assert.Equal(t, anthropicMediaImageURL, gen.Contents[0].Parts[0].FileData.FileURI)

	legacyGemini := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	_, err = gemini.StreamParamsForCall(call, legacyGemini)
	checkURLCapabilityRefusal(t, err, "image_url", anthropicMediaImageURL)

	// Bedrock Converse ImageSource members are bytes and s3Location.
	// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ImageSource.html
	_, err = bedrock.ConverseStreamInputForCall(call, candidate)
	checkURLCapabilityRefusal(t, err, "image_url", anthropicMediaImageURL)
}

func TestAnthropicURLMedia_DocumentCarrierByBackend(t *testing.T) {
	t.Parallel()
	call := decodeAnthropicMedia(t, `{"type":"document","source":{"type":"url","url":"`+anthropicMediaDocumentURL+`"}}`)
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}
	// OpenAI File inputs, File URLs specifies Responses file_url and excludes Chat.
	// https://developers.openai.com/api/docs/guides/file-inputs#file-urls
	responses, err := backresponses.ParamsForCall(call, candidate)
	require.NoError(t, err)
	raw, err := json.Marshal(responses.Input)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","content":[{"type":"input_file","file_url":"`+anthropicMediaDocumentURL+`"}]}]`, string(raw))

	_, err = backchat.ParamsForCall(call, candidate)
	checkURLCapabilityRefusal(t, err, "document_url", anthropicMediaDocumentURL)

	// Gemini File input methods, External HTTP / Signed URLs includes PDF and excludes Gemini 2.0.
	// https://aistudio.google.com/docs/file-input-methods#external-urls
	modernGemini := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-4-hydrogen"}}
	gen, err := gemini.StreamParamsForCall(call, modernGemini)
	require.NoError(t, err)
	require.Len(t, gen.Contents, 1)
	require.Len(t, gen.Contents[0].Parts, 1)
	file := gen.Contents[0].Parts[0].FileData
	require.NotNil(t, file)
	assert.Equal(t, anthropicMediaDocumentURL, file.FileURI)
	assert.Equal(t, "application/pdf", file.MIMEType)

	legacyGemini := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	_, err = gemini.StreamParamsForCall(call, legacyGemini)
	checkURLCapabilityRefusal(t, err, "document_url", anthropicMediaDocumentURL)

	// Bedrock Converse DocumentSource members are bytes, content, s3Location and text.
	// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_DocumentSource.html
	_, err = bedrock.ConverseStreamInputForCall(call, candidate)
	checkURLCapabilityRefusal(t, err, "document_url", anthropicMediaDocumentURL)
}

func checkURLCapabilityRefusal(t *testing.T, err error, capability, ref string) {
	t.Helper()
	require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
	assert.True(t, aipapi.IsRecoverablePreOutput(err))
	assert.ErrorContains(t, err, capability)
	assert.NotContains(t, err.Error(), ref)
}

func TestAnthropicURLMedia_GeminiFilesAPIReferencesOn20(t *testing.T) {
	t.Parallel()

	// Google File input methods separates Files API uploads from External HTTP / Signed URLs.
	// https://aistudio.google.com/docs/file-input-methods#file-api
	// https://aistudio.google.com/docs/file-input-methods#external-urls
	// Google's File API quickstart shows the returned URI authority and resource path.
	// https://colab.research.google.com/github/google-gemini/cookbook/blob/main/quickstarts/File_API.ipynb
	const image = "https://generativelanguage.googleapis.com/v1beta/files/image-fixture"
	const document = "https://generativelanguage.googleapis.com/v1beta/files/document-fixture"
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}}
	call := decodeAnthropicMedia(t, `{"type":"image","source":{"type":"url","url":"`+image+`"}},
		{"type":"document","source":{"type":"url","url":"`+document+`"}}`)
	params, err := gemini.StreamParamsForCall(call, candidate)
	require.NoError(t, err)
	require.Len(t, params.Contents, 1)
	require.Len(t, params.Contents[0].Parts, 2)
	for i, ref := range []string{image, document} {
		part := params.Contents[0].Parts[i]
		require.NotNil(t, part.FileData)
		assert.Equal(t, ref, part.FileData.FileURI)
	}

	for _, external := range []string{
		"https://generativelanguage.googleapis.com.example.invalid/v1beta/files/fixture-1",
		"https://generativelanguage.googleapis.com/v1beta/files",
		"https://generativelanguage.googleapis.com/v1beta/files/fixture-1:download",
	} {
		call := decodeAnthropicMedia(t, `{"type":"image","source":{"type":"url","url":"`+external+`"}}`)
		_, err := gemini.StreamParamsForCall(call, candidate)
		checkURLCapabilityRefusal(t, err, "image_url", external)
	}
}

func TestAnthropicURLMedia_GeminiURLImageMIME(t *testing.T) {
	t.Parallel()

	// GenerateContent, FileData defines mimeType as optional.
	// https://aistudio.google.com/api-reference/generate-content
	candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-4-hydrogen"}}
	for _, ref := range []string{
		"https://media.example.invalid/image.jpg?sig=a%2Fb",
		"https://media.example.invalid/image.webp",
		"https://media.example.invalid/object?sig=a%2Fb",
	} {
		call := decodeAnthropicMedia(t, `{"type":"image","source":{"type":"url","url":"`+ref+`"}}`)
		params, err := gemini.StreamParamsForCall(call, candidate)
		require.NoError(t, err)
		raw, err := json.Marshal(params.Contents)
		require.NoError(t, err)
		assert.JSONEq(t, `[{"role":"user","parts":[{"fileData":{"fileUri":"`+ref+`"}}]}]`, string(raw))
	}

	call := decodeAnthropicMedia(t, `{"type":"image","source":{"type":"url","url":"`+anthropicMediaImageURL+`"}}`)
	call.Messages[0].Parts[0].ImageMIME = "image/png"
	params, err := gemini.StreamParamsForCall(call, candidate)
	require.NoError(t, err)
	raw, err := json.Marshal(params.Contents)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","parts":[{"fileData":{"fileUri":"`+anthropicMediaImageURL+`","mimeType":"image/png"}}]}]`, string(raw))
}
