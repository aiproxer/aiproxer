package openairesponses_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Proxy validation/error parity, including implementation-specific limits;
// these expectations do not establish vendor validity or vendor-required bounds.
func TestTransientDecode_SourceValidationParity(t *testing.T) {
	for _, tc := range []struct {
		name, input, field, detail string
	}{
		{"empty content", `{"role":"assistant","content":[]}`, "Messages[0].Parts", "at least one part is required"},
		{"text bound", `{"role":"user","content":"` + strings.Repeat("x", aipapi.MaxPartTextBytes+1) + `"}`, "Messages[0].Parts[0].Text", "text exceeds 8388608 bytes"},
		{"image bound", `{"role":"user","content":[{"type":"input_image","image_url":"` + strings.Repeat("x", aipapi.MaxRefStringBytes+1) + `"}]}`, "Messages[0].Parts[0].ImageRef", "exceeds 8192 bytes"},
		{"custom call ID missing", `{"type":"custom_tool_call","name":"code","input":"a"}`, "Messages[0].Parts[0]", "custom tool requires a call ID and a bounded provider item ID"},
		{"custom provider ID bound", `{"type":"custom_tool_call","id":"` + strings.Repeat("x", aipapi.MaxRefStringBytes+1) + `","call_id":"c","name":"code","input":"a"}`, "Messages[0].Parts[0]", "custom tool requires a call ID and a bounded provider item ID"},
		{"custom call name bound", `{"type":"custom_tool_call","call_id":"c","name":"` + strings.Repeat("x", aipapi.MaxToolNameBytes+1) + `","input":"a"}`, "Messages[0].Parts[0]", "custom tool invocation requires a name and string input"},
		{"custom input shape", `{"type":"custom_tool_call","call_id":"c","name":"code","input":{}}`, "Messages[0].Parts[0]", "custom tool invocation requires a name and string input"},
		{"custom output shape", `{"type":"custom_tool_call_output","call_id":"c","output":null}`, "Messages[0].Parts[0]", "custom tool result requires a string or content array"},
		{"result ID bound", `{"type":"function_call_output","call_id":"` + strings.Repeat("x", aipapi.MaxRefStringBytes+1) + `","output":"ok"}`, "Messages[0].Parts[0].ToolCallID", "exceeds 8192 bytes"},
		// No "total reasoning bound" row: with MaxReasoningBytesPerCall aligned
		// to the 32 MiB transport cap, a single item's payload cannot exceed it
		// here because decode already rejects reasoning items over the 8 MiB
		// per-item opaque cap. The aggregate bound remains enforced (and
		// tested) at canonical Call.Validate level in pkg/aipapi.
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","input":[`+tc.input+`]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			var invalid *aipapi.ValidationError
			require.ErrorAs(t, err, &invalid)
			require.ErrorIs(t, err, aipapi.ErrInvalidCall)
			require.Equal(t, tc.field, invalid.Field)
			require.Equal(t, tc.detail, invalid.Message)
			require.EqualError(t, err, "openairesponses: input: openairesponses: input[0]: "+tc.field+": "+tc.detail)
		})
	}
	t.Run("tool role ordinary content", func(t *testing.T) {
		_, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","input":[{"role":"tool","content":"ordinary"}]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
		var projection *aipapi.ProjectionError
		require.ErrorAs(t, err, &projection)
		require.ErrorIs(t, err, aipapi.ErrProjectionNotRepresentable)
		require.Equal(t, &aipapi.ProjectionError{Reason: aipapi.ProjectionReasonUnsupportedContent, Field: "Messages[0]", Detail: "tool role requires tool_result parts"}, projection)
		require.EqualError(t, err, "openairesponses: input: openairesponses: input[0]: unsupported_content at Messages[0]: tool role requires tool_result parts")
	})
}
