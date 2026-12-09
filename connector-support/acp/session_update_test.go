package acp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestJSONRPCIDEqual_jsonNumberBeyondFloat53(t *testing.T) {
	t.Parallel()
	// 2^53+1: not every integer is representable in float64; json.Number preserves it.
	const id = int64(1<<53 + 1)
	n := json.Number("9007199254740993")
	if !jsonRPCIDEqual(n, id) {
		t.Fatalf("json.Number should match int64 id")
	}
}

func TestJSONRPCIDEqual_stringID(t *testing.T) {
	t.Parallel()
	if !jsonRPCIDEqual("42", 42) {
		t.Fatalf("string id should match")
	}
	if jsonRPCIDEqual("41", 42) {
		t.Fatalf("mismatch should not match")
	}
}

func TestParseNDJSONLine_resultMatchesLargeID(t *testing.T) {
	t.Parallel()
	// Same as TestJSONRPCIDEqual — terminal result must associate with this request id.
	const want = int64(1<<53 + 1)
	line := `{"jsonrpc":"2.0","id":9007199254740993,"result":{"stopReason":"end_turn"}}`
	evs, err := parseNDJSONLine(context.Background(), mergeMapperOptions(Config{}), line, want)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != aipapi.EventResponseFinished {
		t.Fatalf("got %#v", evs)
	}
}

func TestParseNDJSONLine_resultLargeIDMismatch(t *testing.T) {
	t.Parallel()
	const want = int64(1<<53 + 2)
	line := `{"jsonrpc":"2.0","id":9007199254740993,"result":{"stopReason":"end_turn"}}`
	evs, err := parseNDJSONLine(context.Background(), mergeMapperOptions(Config{}), line, want)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("expected no events for id mismatch, got %#v", evs)
	}
}

func TestParseNDJSONLine_errorIncludesStructuredDetail(t *testing.T) {
	t.Parallel()
	line := `{"jsonrpc":"2.0","id":99,"method":"session/prompt","error":{"code":-32603,"message":"Internal error","data":{"error":"Gemini quota exhausted for this account"}}}`
	evs, err := parseNDJSONLine(context.Background(), mergeMapperOptions(Config{}), line, 99)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != aipapi.EventError || evs[1].Kind != aipapi.EventResponseFinished {
		t.Fatalf("got %#v", evs)
	}
	if got, want := evs[0].ErrorMessage, "Internal error: Gemini quota exhausted for this account"; got != want {
		t.Fatalf("error message = %q, want %q", got, want)
	}
}

func TestParseNDJSONLine_errorDoesNotDuplicateDetail(t *testing.T) {
	t.Parallel()
	line := `{"jsonrpc":"2.0","id":99,"method":"session/prompt","error":{"code":-32003,"message":"Quota exceeded: no tokens left","data":{"error":"no tokens left"}}}`
	evs, err := parseNDJSONLine(context.Background(), mergeMapperOptions(Config{}), line, 99)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != aipapi.EventError || evs[1].Kind != aipapi.EventResponseFinished {
		t.Fatalf("got %#v", evs)
	}
	if got, want := evs[0].ErrorMessage, "Quota exceeded: no tokens left"; got != want {
		t.Fatalf("error message = %q, want %q", got, want)
	}
}

func TestParseNDJSONLine_stringIDResult(t *testing.T) {
	t.Parallel()
	line := `{"jsonrpc":"2.0","id":"99","result":{}}`
	evs, err := parseNDJSONLine(context.Background(), mergeMapperOptions(Config{}), line, 99)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != aipapi.EventResponseFinished {
		t.Fatalf("got %#v", evs)
	}
}

func TestParseNDJSONLine_mapsTerminalStopReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ wire, want string }{
		{"end_turn", "stop"},
		{"max_tokens", "length"},
		{"max_turn_requests", "length"},
		{"refusal", "content_filter"},
		{"cancelled", "cancelled"},
		{"vendor_specific", "vendor_specific"},
	} {
		t.Run(tc.wire, func(t *testing.T) {
			t.Parallel()
			line := `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"` + tc.wire + `"}}`
			evs, err := parseNDJSONLine(context.Background(), SessionUpdateMapperOptions{MapStopReason: true}, line, 7)
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != 1 || evs[0].Kind != aipapi.EventResponseFinished {
				t.Fatalf("got %#v", evs)
			}
			if evs[0].FinishReason != tc.want {
				t.Fatalf("FinishReason = %q, want %q", evs[0].FinishReason, tc.want)
			}
		})
	}
}

func TestMapSessionUpdate_suppressesContextOccupancyUsage(t *testing.T) {
	t.Parallel()
	upd := map[string]any{"sessionUpdate": "usage_update", "used": float64(53000), "size": float64(200000)}
	evs, err := mapSessionUpdateToEvents(context.Background(), SessionUpdateMapperOptions{SuppressContextOccupancyUsage: true}, upd)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("suppressed occupancy produced %#v", evs)
	}
	evs, err = mapSessionUpdateToEvents(context.Background(), SessionUpdateMapperOptions{}, upd)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != aipapi.EventUsageDelta || evs[0].TotalTokens != 53000 {
		t.Fatalf("default mapping changed: %#v", evs)
	}
}

func TestParseNDJSONLine_terminalRPCErrorIsCorrelated(t *testing.T) {
	t.Parallel()
	quota := errors.New("quota")
	o := SessionUpdateMapperOptions{TerminalRPCError: func(rpc *RPCError) error {
		if rpc.Code != -32003 {
			t.Fatalf("unexpected error code %d", rpc.Code)
		}
		return quota
	}}
	line := `{"jsonrpc":"2.0","id":3,"error":{"code":-32003,"message":"vendor detail"}}`
	if evs, err := parseNDJSONLine(t.Context(), o, line, 4); len(evs) != 0 || err != nil {
		t.Fatalf("unrelated response: events=%v error=%v", evs, err)
	}
	if evs, err := parseNDJSONLine(t.Context(), o, line, 3); len(evs) != 0 || !errors.Is(err, quota) {
		t.Fatalf("correlated response: events=%v error=%v", evs, err)
	}
}

func TestParseNDJSONLine_terminalErrorDoesNotEmitSuccess(t *testing.T) {
	t.Parallel()
	refused := errors.New("vendor refused")
	o := SessionUpdateMapperOptions{MapStopReason: true, TerminalResultError: func(result map[string]any) error {
		if result["stopReason"] == "refusal" {
			return refused
		}
		return nil
	}}
	line := `{"jsonrpc":"2.0","id":3,"result":{"stopReason":"refusal"}}`
	evs, err := parseNDJSONLine(context.Background(), o, line, 3)
	if len(evs) != 0 || !errors.Is(err, refused) {
		t.Fatalf("events=%v error=%v", evs, err)
	}
	line = `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}`
	evs, err = parseNDJSONLine(context.Background(), o, line, 4)
	if err != nil || len(evs) != 1 || evs[0].FinishReason != "stop" {
		t.Fatalf("default mapping changed: events=%v error=%v", evs, err)
	}
}
