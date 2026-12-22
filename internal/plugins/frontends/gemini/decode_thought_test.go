package gemini_test

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func geminiSigOpaque(t *testing.T, sig []byte) string {
	t.Helper()
	raw, err := json.Marshal(base64.StdEncoding.EncodeToString(sig))
	require.NoError(t, err)
	return string(raw)
}

func decodeGeminiThoughtBody(t *testing.T, contents string) *aipapi.Call {
	t.Helper()
	body := []byte(`{"contents":[` + contents + `]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	return d.Call
}

func reasoningPartsOf(call *aipapi.Call) []*aipapi.ReasoningPart {
	var out []*aipapi.ReasoningPart
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartReasoning {
				out = append(out, cp.Reasoning)
			}
		}
	}
	return out
}

func TestDecodeGemini_thoughtTextIsReasoningNotVisibleText(t *testing.T) {
	t.Parallel()
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"text":"thinking aloud","thought":true},{"text":"visible answer"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Equal(t, aipapi.ReasoningDialectGeminiThoughtV1, rps[0].Dialect)
	require.Equal(t, "thinking aloud", rps[0].Text)
	require.Empty(t, rps[0].Opaque)
	// The thought text must not appear as visible assistant text.
	var visible []string
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartText {
				visible = append(visible, cp.Text)
			}
		}
	}
	require.Equal(t, []string{"hi", "visible answer"}, visible)
}

func TestDecodeGemini_thoughtWithSignatureSingleReasoningPart(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-thought"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"text":"plan","thought":true,"thoughtSignature":"`+sigB64+`"},{"text":"answer"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Equal(t, "plan", rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-thought")), string(rps[0].Opaque))
}

func TestDecodeGemini_functionCallSignatureBecomesPrecedingReasoningPart(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-call"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"search","args":{"q":"x"}},"thoughtSignature":"`+sigB64+`"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-call")), string(rps[0].Opaque))
	// The reasoning part precedes the tool-call item in the trajectory.
	var sawCall bool
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindToolCall {
			sawCall = true
			require.Equal(t, "search", item.ToolCall.Name)
		}
		if sawCall && item.Kind == aipapi.ItemKindMessage {
			for _, cp := range item.Content {
				require.NotEqual(t, aipapi.ContentPartReasoning, cp.Kind, "reasoning must precede tool call")
			}
		}
	}
	require.True(t, sawCall)
}

func TestDecodeGemini_functionResponseSignatureKeptSeparateFromCallSignature(t *testing.T) {
	t.Parallel()
	callSig := base64.StdEncoding.EncodeToString([]byte("sig-call"))
	respSig := base64.StdEncoding.EncodeToString([]byte("sig-response"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"search","args":{}},"thoughtSignature":"`+callSig+`"}]},
		{"role":"user","parts":[{"functionResponse":{"name":"search","response":{"r":1}},"thoughtSignature":"`+respSig+`"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 2)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-call")), string(rps[0].Opaque))
	require.Equal(t, geminiSigOpaque(t, []byte("sig-response")), string(rps[1].Opaque))
}

// The stock SDK sends signature-only parts as {"text":"","thoughtSignature":...}
// (genai keepEmptyTextOnThoughtSignaturePart: the API may reject a
// signature-only Part with no data field), and vendor streams carry the same
// shape. Decode must treat empty text plus a signature as a signature-only
// reasoning part in both roles (user subject to the functionResponse rule).
func TestDecodeGemini_emptyTextSignatureOnlyPart(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-empty-text"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"text":"","thoughtSignature":"`+sigB64+`"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-empty-text")), string(rps[0].Opaque))

	userCall := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"","thoughtSignature":"`+sigB64+`"}]},
		{"role":"user","parts":[{"functionResponse":{"name":"search","response":{"r":1}}}]}`)
	rps = reasoningPartsOf(userCall)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-empty-text")), string(rps[0].Opaque))
}

func TestDecodeGemini_signatureOnlyPartAndVisibleTextWithSignature(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-only"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"thoughtSignature":"`+sigB64+`"},{"text":"answer","thoughtSignature":"`+sigB64+`"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 2)
	for _, rp := range rps {
		require.Empty(t, rp.Text)
		require.Equal(t, geminiSigOpaque(t, []byte("sig-only")), string(rp.Opaque))
	}
	// Visible text stays visible, exactly once.
	var visible []string
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartText && cp.Text == "answer" {
				visible = append(visible, cp.Text)
			}
		}
	}
	require.Len(t, visible, 1)
}

func decodeGeminiThoughtContents(contents string) (*aipapi.Call, error) {
	body := []byte(`{"contents":[` + contents + `]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		return nil, err
	}
	return d.Call, nil
}

// A thoughtSignature on a user-role part decodes to canonical reasoning
// (detached as a preceding signature-only part) in attachable forms: the
// backend encoder reconstructs them by attaching the signature to the
// following text, media, or functionResponse part. Thought-text parts in a
// user turn are refused at decode (no attachable wire home; see below).
// Admission does not placement-check native-dialect reasoning, so decode
// and the encoder own this placement rule.
func TestDecodeGemini_userSignatureCapturedAsReasoningPart(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-user"))
	wantOpaque := geminiSigOpaque(t, []byte("sig-user"))
	for _, tc := range []struct {
		name        string
		contents    string
		wantRPText  string
		wantUserTxt string
	}{
		{
			name:        "visible text",
			contents:    `{"role":"user","parts":[{"text":"hi","thoughtSignature":"` + sigB64 + `"}]},{"role":"model","parts":[{"text":"ok"}]}`,
			wantRPText:  "",
			wantUserTxt: "hi",
		},
		{
			name:        "inline data",
			contents:    `{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"QUJD"},"thoughtSignature":"` + sigB64 + `"}]},{"role":"model","parts":[{"text":"ok"}]}`,
			wantRPText:  "",
			wantUserTxt: "",
		},
		{
			name:        "duplicate signature",
			contents:    `{"role":"user","parts":[{"text":"hi","thoughtSignature":"` + sigB64 + `","thoughtSignature":"` + sigB64 + `"}]},{"role":"model","parts":[{"text":"ok"}]}`,
			wantRPText:  "",
			wantUserTxt: "hi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := decodeGeminiThoughtBody(t, tc.contents)
			rps := reasoningPartsOf(call)
			require.Len(t, rps, 1)
			require.Equal(t, tc.wantRPText, rps[0].Text)
			require.Equal(t, wantOpaque, string(rps[0].Opaque))
			if tc.wantUserTxt != "" {
				var saw bool
				for _, item := range call.Items {
					for _, cp := range item.Content {
						if cp.Kind == aipapi.ContentPartText && cp.Text == tc.wantUserTxt {
							saw = true
						}
					}
				}
				require.True(t, saw, "visible user text must be preserved")
			}
		})
	}
	// Thought-text parts in a user turn have no attachable wire home (they
	// are model outputs replayed in the wrong role): decode refuses them
	// explicitly instead of capturing a part the encoder must reject.
	_, err := decodeGeminiThoughtContents(`{"role":"user","parts":[{"text":"hi","thought":true,"thoughtSignature":"` + sigB64 + `"}]},{"role":"model","parts":[{"text":"ok"}]}`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "thought")
}

// A signed fileData part keeps both payloads at decode: the signature as a
// preceding reasoning part and the file reference as a file-ref part.
// Unsigned fileData decodes to the file-ref part alone.
func TestDecodeGemini_fileDataPartPreserved(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-file"))
	call := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"fileData":{"fileUri":"gs://bucket/obj.pdf","mimeType":"application/pdf"},"thoughtSignature":"`+sigB64+`"}]}`)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-file")), string(rps[0].Opaque))
	var sawFile bool
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartFileRef {
				sawFile = true
				require.Equal(t, "gs://bucket/obj.pdf", cp.FileRef)
				require.Equal(t, "application/pdf", cp.FileMIME)
			}
		}
	}
	require.True(t, sawFile, "signed fileData payload must not be discarded")

	unsigned := decodeGeminiThoughtBody(t, `
		{"role":"user","parts":[{"fileData":{"fileUri":"gs://bucket/a.txt","mimeType":"text/plain"}}]},`+"\n"+`
		{"role":"model","parts":[{"text":"ok"}]}`)
	var sawUnsigned bool
	for _, item := range unsigned.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartFileRef && cp.FileRef == "gs://bucket/a.txt" {
				sawUnsigned = true
			}
		}
	}
	require.True(t, sawUnsigned)
}

// A signature on a part whose payload this frontend does not decode
// (toolCall/executableCode) fails closed at decode instead of silently
// discarding the payload and keeping only the signature.
func TestDecodeGemini_signedUndecodedPayloadRejected(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-x"))
	for _, payload := range []string{
		`"toolCall":{"id":"t1"}`,
		`"executableCode":{"language":"PYTHON","code":"print(1)"}`,
	} {
		_, err := decodeGeminiThoughtContents(`{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{` + payload + `,"thoughtSignature":"` + sigB64 + `"}]}`)
		require.Error(t, err, "payload %s", payload)
		require.Contains(t, err.Error(), "unsupported")
	}
}

func TestDecodeGemini_userFunctionResponseSignaturePreserved(t *testing.T) {
	t.Parallel()
	respSig := base64.StdEncoding.EncodeToString([]byte("sig-response"))
	call, err := decodeGeminiThoughtContents(`
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"search","args":{}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"search","response":{"r":1}},"thoughtSignature":"` + respSig + `"}]}`)
	require.NoError(t, err)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-response")), string(rps[0].Opaque))
	var sawResult bool
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindToolResult {
			sawResult = true
			require.Equal(t, "search", item.ToolResult.Name)
		}
	}
	require.True(t, sawResult)
}

func TestDecodeGemini_userBareSignaturePartBeforeFunctionResponsePreserved(t *testing.T) {
	t.Parallel()
	respSig := base64.StdEncoding.EncodeToString([]byte("sig-sibling"))
	call, err := decodeGeminiThoughtContents(`
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"search","args":{}}}]},
		{"role":"user","parts":[{"thoughtSignature":"` + respSig + `"},{"functionResponse":{"name":"search","response":{"r":1}}}]}`)
	require.NoError(t, err)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-sibling")), string(rps[0].Opaque))
}

func TestDecodeGemini_assistantTextWithSignatureUnchanged(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-model"))
	call, err := decodeGeminiThoughtContents(`
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"text":"answer","thoughtSignature":"` + sigB64 + `"}]}`)
	require.NoError(t, err)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	require.Equal(t, geminiSigOpaque(t, []byte("sig-model")), string(rps[0].Opaque))
	var visible []string
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartText {
				visible = append(visible, cp.Text)
			}
		}
	}
	require.Equal(t, []string{"hi", "answer"}, visible)
}
