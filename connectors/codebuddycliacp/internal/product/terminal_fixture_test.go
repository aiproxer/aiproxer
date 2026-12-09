package product

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestTerminalProbeResults(t *testing.T) {
	t.Parallel()
	f, err := os.Open("testdata/terminal.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	var failed []backendplugin.ErrorCode
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var frame struct {
			Result map[string]any
		}
		if err := json.Unmarshal(lines.Bytes(), &frame); err != nil {
			t.Fatal(err)
		}
		if err := newTestSpec().TerminalResultError(frame.Result); err != nil {
			var terminal backendplugin.TerminalError
			if !errors.As(err, &terminal) {
				t.Fatalf("unclassified terminal: %v", err)
			}
			failed = append(failed, terminal.TerminalPluginError().Code)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(failed, []backendplugin.ErrorCode{backendplugin.ErrorCodePermissionDenied, backendplugin.ErrorCodeInternal}) {
		t.Fatalf("failed results = %v", failed)
	}
}

func TestTerminalQuotaRequiresStructuredEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		detail string
		want   backendplugin.ErrorCode
	}{
		{`{"code":-32003,"message":"private-detail","data":{"category":"quota"}}`, backendplugin.ErrorCodeResourceExhausted},
		{`{"code":-32002,"data":{"statusCode":429}}`, backendplugin.ErrorCodeResourceExhausted},
		{`{"code":-32002,"data":{"quotaExceed":{"scope":"daily"}}}`, backendplugin.ErrorCodeResourceExhausted},
		{`{"code":-32002,"data":{"category":"auth"}}`, backendplugin.ErrorCodeUnauthenticated},
		{`{"code":-32002,"message":"private-detail daily limit"}`, backendplugin.ErrorCodeInternal},
	} {
		result := map[string]any{
			"stopReason": "refusal",
			"_meta":      map[string]any{"codebuddy.ai/outcome": "FAILED_MODEL_REQUEST", "codebuddy.ai/errorMessage": tc.detail},
		}
		var terminal backendplugin.TerminalError
		err := newTestSpec().TerminalResultError(result)
		if !errors.As(err, &terminal) {
			t.Fatalf("unclassified terminal: %v", err)
		}
		got := terminal.TerminalPluginError()
		if got.Code != tc.want || got.Retryable || strings.Contains(got.Message, "private-detail") {
			t.Fatalf("unexpected error: %+v", got)
		}
	}
}
