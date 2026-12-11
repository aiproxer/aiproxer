package gemini_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Proxy validation/error parity, including implementation-specific limits;
// these expectations do not establish vendor validity or vendor-required bounds.
func TestTransientDecode_SourceValidationParity(t *testing.T) {
	for _, tc := range []struct {
		name, content, field, detail string
	}{
		{"text bound", `{"text":"` + strings.Repeat("x", aipapi.MaxPartTextBytes+1) + `"}`, ".Text", "text exceeds 8388608 bytes"},
		{"image reference bound", `{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("x", aipapi.MaxRefStringBytes) + `"}}`, ".ImageRef", "exceeds 8192 bytes"},
		{"call ID bound", `{"functionCall":{"id":"` + strings.Repeat("x", aipapi.MaxRefStringBytes+1) + `","name":"f","args":{}}}`, ".ToolCallID", "exceeds 8192 bytes"},
		{"call name bound", `{"functionCall":{"name":"` + strings.Repeat("x", aipapi.MaxRefStringBytes+1) + `","args":{}}}`, ".ToolName", "exceeds 8192 bytes"},
		{"result name bound", `{"functionResponse":{"name":"` + strings.Repeat("x", aipapi.MaxToolNameBytes+1) + `","response":{}}}`, ".ToolName", "exceeds 256 bytes"},
		{"result name whitespace", `{"functionResponse":{"name":" f ","response":{}}}`, ".ToolName", "must not contain leading or trailing whitespace"},
		{"invalid argument UTF8", "{\"functionCall\":{\"name\":\"f\",\"args\":\"" + string([]byte{255}) + "\"}}", "", "json part Content must be valid UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[{"role":"model","parts":[`+tc.content+`]}]}`), gemini.DecodeOptions{RouteSelector: "stub:m", Model: "m"})
			var invalid *aipapi.ValidationError
			require.ErrorAs(t, err, &invalid)
			require.ErrorIs(t, err, aipapi.ErrInvalidCall)
			require.Equal(t, "Messages[0].Parts[0]"+tc.field, invalid.Field)
			require.Equal(t, tc.detail, invalid.Message)
			require.EqualError(t, err, fmt.Sprintf("gemini: contents: %s: %s", invalid.Field, tc.detail))
		})
	}
}
