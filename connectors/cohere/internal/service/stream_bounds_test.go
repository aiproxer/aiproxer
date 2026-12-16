package service

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestSSEChatStream_BoundsDistinctToolIndexes(t *testing.T) {
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader("")))
	for i := 0; i <= maxCohereToolSlots; i++ {
		raw := jsoncodec.RawMessage(fmt.Sprintf(`{"id":"id-%d","function":{"name":"f"}}`, i))
		s.handleStreamEvent("tool-call-start", i, "", "", raw, "", "", "")
		if s.streamErr != nil {
			break
		}
	}
	if s.streamErr == nil || !strings.Contains(s.streamErr.Error(), "tool call indexes") {
		t.Fatalf("streamErr = %v, want tool index bound", s.streamErr)
	}
	if len(s.toolOrder) > maxCohereToolSlots {
		t.Fatalf("toolOrder grew to %d, want bound %d", len(s.toolOrder), maxCohereToolSlots)
	}
}

func TestSSEChatStream_BoundsPendingToolArguments(t *testing.T) {
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader("")))
	chunk := strings.Repeat("x", 1<<20)
	raw := jsoncodec.RawMessage(fmt.Sprintf(`{"function":{"arguments":%q}}`, chunk))
	for i := 0; i <= maxCoherePendingToolArgBytes/(1<<20); i++ {
		s.handleStreamEvent("tool-call-delta", 1, "", "", raw, "", "", "")
		if s.streamErr != nil {
			break
		}
	}
	if s.streamErr == nil || !strings.Contains(s.streamErr.Error(), "pending tool arguments") {
		t.Fatalf("streamErr = %v, want pending tool argument bound", s.streamErr)
	}
}

func TestSSEChatStream_StreamErrIsStickyAfterEOF(t *testing.T) {
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader("")))
	for i := 0; i <= maxCohereToolSlots; i++ {
		raw := jsoncodec.RawMessage(fmt.Sprintf(`{"id":"id-%d","function":{"name":"f"}}`, i))
		s.handleStreamEvent("tool-call-start", i, "", "", raw, "", "", "")
		if s.streamErr != nil {
			break
		}
	}
	if s.streamErr == nil {
		t.Fatal("streamErr = nil, want tool index bound")
	}
	if ev, err := s.Recv(context.Background()); err != nil || ev.Kind != aipapi.EventResponseStarted {
		t.Fatalf("first Recv = {%v, %v}, want response started", ev.Kind, err)
	}
	if _, err := s.Recv(context.Background()); err == nil || !strings.Contains(err.Error(), "tool call indexes") {
		t.Fatalf("second Recv err = %v, want sticky tool index bound", err)
	}
}

func TestSSEChatStream_CyclesToolCallsWithoutTrippingIndexCap(t *testing.T) {
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader("")))
	for i := 0; i < maxCohereToolSlots+100; i++ {
		raw := jsoncodec.RawMessage(fmt.Sprintf(`{"id":"id-%d","function":{"name":"f"}}`, i))
		s.handleStreamEvent("tool-call-start", i, "", "", raw, "", "", "")
		s.handleStreamEvent("tool-call-end", i, "", "", jsoncodec.RawMessage(""), "", "", "")
		s.pending = nil // simulate the consumer draining queued events
		if s.streamErr != nil {
			t.Fatalf("streamErr after %d start/end cycles = %v, want nil", i+1, s.streamErr)
		}
	}
}

func TestSSEChatStream_PendingArgsChargePerEntryOverhead(t *testing.T) {
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader("")))
	s.pendingToolArgBytes = maxCoherePendingToolArgBytes - 8
	raw := jsoncodec.RawMessage(`{"function":{"arguments":"x"}}`)
	s.handleStreamEvent("tool-call-delta", 1, "", "", raw, "", "", "")
	if s.streamErr == nil || !strings.Contains(s.streamErr.Error(), "pending tool arguments") {
		t.Fatalf("streamErr = %v, want pending arguments bound with entry overhead", s.streamErr)
	}
}

func TestSSEChatStream_AcceptsLineAboveScannerDefault(t *testing.T) {
	text := strings.Repeat("a", 100<<10)
	body := `data: {"type":"content-delta","index":0,"delta":{"message":{"content":{"text":"` + text + `"}}}}` + "\n\n"
	s := newSSEChatStream(context.Background(), io.NopCloser(strings.NewReader(body)))

	ev, err := s.Recv(context.Background())
	if err != nil || ev.Kind != aipapi.EventResponseStarted {
		t.Fatalf("first Recv = {%v, %v}, want response started", ev.Kind, err)
	}
	for {
		ev, err = s.Recv(context.Background())
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if ev.Kind == aipapi.EventTextDelta {
			if ev.Delta != text {
				t.Fatalf("text delta = %d bytes, want %d bytes", len(ev.Delta), len(text))
			}
			break
		}
	}
}
