package anthropic_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: two consecutive signed thinking blocks stream as two Anthropic
// thinking content blocks, each closed by its own signature_delta before
// content_block_stop.
// Source: Anthropic Messages wire semantics — a signature_delta signs the
// enclosing thinking block only; concatenating two blocks' signatures
// into one block produces a signature that verifies neither text.
// Mutant: drop the close-on-reasoning-after-signature ->
// one thinking block whose signature_delta is "sig-asig-b" -> FAIL.
func TestWriteStreamSSE_ConsecutiveThinkingBlocksSplit(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-a"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-b"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-b"},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	call := &aipapi.Call{
		Route:      aipapi.RouteIntent{Selector: "x:y"},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "p"}}}},
		Extensions: mustModelExt(t, "claude-3-5-haiku-20241022"),
	}
	rec := httptest.NewRecorder()
	if err := anthropic.WriteStreamSSE(context.Background(), rec, call, es, anthropic.EncodeOptions{MessageID: "msg_two_thinking"}); err != nil {
		t.Fatal(err)
	}
	frames := testkit.ParseRecorderSSE(rec)
	type blockSig struct {
		index     int
		text      string
		signature string
		sigCount  int
		startedAt int
		sigAt     int
		stoppedAt int
	}
	var blocks []*blockSig
	byIndex := map[int]*blockSig{}
	for pos, fr := range frames {
		switch fr.Event {
		case "content_block_start":
			var v struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
				} `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(fr.Data), &v); err != nil {
				t.Fatal(err)
			}
			if v.ContentBlock.Type == "thinking" {
				b := &blockSig{index: v.Index, startedAt: pos, sigAt: -1, stoppedAt: -1}
				blocks = append(blocks, b)
				byIndex[v.Index] = b
			}
		case "content_block_delta":
			var v struct {
				Index int `json:"index"`
				Delta struct {
					Type      string `json:"type"`
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
				} `json:"delta"`
			}
			if err := json.Unmarshal([]byte(fr.Data), &v); err != nil {
				t.Fatal(err)
			}
			if b, ok := byIndex[v.Index]; ok {
				switch v.Delta.Type {
				case "thinking_delta":
					b.text += v.Delta.Thinking
				case "signature_delta":
					b.signature += v.Delta.Signature
					b.sigCount++
					b.sigAt = pos
				}
			}
		case "content_block_stop":
			var v struct {
				Index int `json:"index"`
			}
			if err := json.Unmarshal([]byte(fr.Data), &v); err != nil {
				t.Fatal(err)
			}
			if b, ok := byIndex[v.Index]; ok && b.stoppedAt < 0 {
				b.stoppedAt = pos
			}
		}
	}
	if len(blocks) != 2 {
		t.Fatalf("thinking blocks = %d, want 2", len(blocks))
	}
	want := []struct{ text, sig string }{{"plan-a", "sig-a"}, {"plan-b", "sig-b"}}
	for i, b := range blocks {
		if b.text != want[i].text {
			t.Fatalf("block %d (index %d) thinking text=%q want %s", i, b.index, b.text, want[i].text)
		}
		if b.sigCount != 1 || b.signature != want[i].sig {
			t.Fatalf("block %d (index %d) signature deltas=%d signature=%q want 1 x %s", i, b.index, b.sigCount, b.signature, want[i].sig)
		}
		if b.stoppedAt < 0 {
			t.Fatalf("block %d (index %d) never stopped", i, b.index)
		}
		if b.startedAt >= b.sigAt || b.sigAt >= b.stoppedAt {
			t.Fatalf("block %d order start=%d signature=%d stop=%d, want signature strictly between start and stop", i, b.startedAt, b.sigAt, b.stoppedAt)
		}
	}
	if blocks[0].stoppedAt > blocks[1].startedAt {
		t.Fatalf("block 0 stop at frame %d after block 1 start at %d: blocks overlap", blocks[0].stoppedAt, blocks[1].startedAt)
	}
}
