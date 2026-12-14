//go:build productsmoke

package productsmoke

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

// capacityUpstream is a fast scripted provider for the capacity experiment. It
// drains request bodies, never retains their content, and streams a response at
// a configurable cadence. It is deliberately separate from fakeProvider, whose
// bounded body capture is a correctness aid rather than a load-path tool.
type capacityUpstream struct {
	t      *testing.T
	plan   *capacity.CapacityPlan
	srv    *httptest.Server
	suffix string

	chatChunk       []byte
	chatFinal       []byte
	respCreated     []byte
	respDelta       []byte
	respFinal       []byte
	done            []byte
	pacedChatChunks [][]byte
	pacedRespChunks [][]byte
	// pacedChatTS/pacedRespTS hold, per sequence, the byte offset of the
	// 16 sender-timestamp digits inside the prebuilt chunk templates.
	pacedChatTS []int
	pacedRespTS []int

	active      atomic.Int64
	maxActive   atomic.Int64
	requests    atomic.Int64
	bytes       atomic.Int64
	cancelled   atomic.Int64
	writeErrors atomic.Int64
	badRequests atomic.Int64
}

func newCapacityUpstream(t *testing.T, plan *capacity.CapacityPlan) *capacityUpstream {
	t.Helper()
	suffix, err := plan.UpstreamPath()
	if err != nil {
		t.Fatalf("capacity upstream: %v", err)
	}
	u := &capacityUpstream{t: t, plan: plan, suffix: suffix}
	u.buildPayloads()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", u.handleModels)
	mux.HandleFunc("/", u.handle)
	u.srv = httptest.NewUnstartedServer(mux)
	_ = u.srv.Listener.Close()
	u.srv.Listener = listenSmokeLoopback(t)
	u.srv.Start()
	t.Cleanup(func() {
		u.srv.CloseClientConnections()
		u.srv.Close()
	})
	return u
}

func (u *capacityUpstream) URL() string { return u.srv.URL }

func (u *capacityUpstream) buildPayloads() {
	tokens := max(1, u.plan.Output.Tokens)
	events := max(1, u.plan.Output.ChunkEvents)
	tokensPerEvent := max(1, (tokens+events-1)/events)
	chunk := strings.Repeat("token ", tokensPerEvent)
	full := strings.Repeat(chunk, events)
	if u.plan.IsPaced() {
		u.pacedChatChunks = make([][]byte, events)
		u.pacedRespChunks = make([][]byte, events)
		u.pacedChatTS = make([]int, events)
		u.pacedRespTS = make([]int, events)
		var sb strings.Builder
		for seq := range events {
			text := pacedDeltaText(seq, u.plan.PacedDeltaTextBytes(), time.UnixMicro(0))
			sb.WriteString(text)
			chat := mustSSELine(map[string]any{
				"id": "chatcmpl-capacity", "object": "chat.completion.chunk", "created": 1700000000, "model": u.plan.Model,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}, "finish_reason": nil}},
			})
			resp := mustSSELine(map[string]any{
				"type": "response.output_text.delta", "item_id": "msg_capacity", "output_index": 0, "content_index": 0, "delta": text,
			})
			u.pacedChatChunks[seq] = chat
			u.pacedRespChunks[seq] = resp
			u.pacedChatTS[seq] = bytes.Index(chat, []byte(text)) + 12
			u.pacedRespTS[seq] = bytes.Index(resp, []byte(text)) + 12
		}
		full = sb.String()
	}

	u.chatChunk = mustSSELine(map[string]any{
		"id":      "chatcmpl-capacity",
		"object":  "chat.completion.chunk",
		"created": 1700000000,
		"model":   u.plan.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"content": chunk},
			"finish_reason": nil,
		}},
	})
	u.chatFinal = mustSSELine(map[string]any{
		"id":      "chatcmpl-capacity",
		"object":  "chat.completion.chunk",
		"created": 1700000000,
		"model":   u.plan.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":     tokens,
			"completion_tokens": tokens,
			"total_tokens":      tokens * 2,
		},
	})
	u.respCreated = mustSSELine(map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":     "resp_capacity",
			"object": "response",
			"model":  u.plan.Model,
			"status": "in_progress",
		},
	})
	u.respDelta = mustSSELine(map[string]any{
		"type":          "response.output_text.delta",
		"item_id":       "msg_capacity",
		"output_index":  0,
		"content_index": 0,
		"delta":         chunk,
	})
	u.respFinal = mustSSELine(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":         "resp_capacity",
			"object":     "response",
			"created_at": 1700000000,
			"model":      u.plan.Model,
			"status":     "completed",
			"output": []any{map[string]any{
				"type":   "message",
				"id":     "msg_capacity",
				"role":   "assistant",
				"status": "completed",
				"content": []any{map[string]any{
					"type": "output_text",
					"text": full,
				}},
			}},
			"usage": map[string]any{
				"input_tokens":  tokens,
				"output_tokens": tokens,
				"total_tokens":  tokens * 2,
			},
		},
	})
	u.done = []byte("data: [DONE]\n\n")
}

func mustSSELine(payload any) []byte {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return []byte("data: " + string(raw) + "\n\n")
}

func (u *capacityUpstream) handleModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":%q}]}`, u.plan.Model)
}

func (u *capacityUpstream) handle(w http.ResponseWriter, r *http.Request) {
	n := u.active.Add(1)
	for {
		current := u.maxActive.Load()
		if n <= current || u.maxActive.CompareAndSwap(current, n) {
			break
		}
	}
	defer u.active.Add(-1)

	body, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		u.badRequests.Add(1)
		http.Error(w, "capacity upstream: read body", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(r.URL.Path, u.suffix) {
		u.badRequests.Add(1)
		http.Error(w, "capacity upstream: unexpected path", http.StatusNotFound)
		return
	}
	if body < 2 {
		u.badRequests.Add(1)
		http.Error(w, "capacity upstream: empty body", http.StatusBadRequest)
		return
	}
	u.requests.Add(1)
	u.bytes.Add(body)
	if !u.wait(r, time.Duration(u.plan.Output.TTFTms)*time.Millisecond) {
		u.cancelled.Add(1)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)

	if u.plan.Frontend != "openai-legacy" {
		if !u.write(r, w, rc, u.respCreated) {
			return
		}
	}
	for seq := range max(1, u.plan.Output.ChunkEvents) {
		payload := u.chatChunk
		if u.plan.Frontend != "openai-legacy" {
			payload = u.respDelta
		}
		if u.plan.IsPaced() {
			var template []byte
			var tsOffset int
			if u.plan.Frontend == "openai-legacy" {
				template = u.pacedChatChunks[seq]
				tsOffset = u.pacedChatTS[seq]
			} else {
				template = u.pacedRespChunks[seq]
				tsOffset = u.pacedRespTS[seq]
			}
			payload = pacedPayloadAtSend(template, tsOffset, time.Now())
		}
		if !u.write(r, w, rc, payload) {
			return
		}
		if !u.wait(r, u.plan.PacedInterval()) {
			u.cancelled.Add(1)
			return
		}
	}
	final := u.chatFinal
	if u.plan.Frontend != "openai-legacy" {
		final = u.respFinal
	}
	if !u.write(r, w, rc, final) {
		return
	}
	_ = u.write(r, w, rc, u.done)
}

// pacedPayloadAtSend copies a prebuilt paced chunk template and patches
// the sender timestamp (UnixMicro, 16 digits) at the recorded offset, so
// each send carries its own emission instant at unchanged wire size.
func pacedPayloadAtSend(template []byte, tsOffset int, at time.Time) []byte {
	out := append([]byte(nil), template...)
	micros := at.UnixMicro()
	for i := 15; i >= 0; i-- {
		out[tsOffset+i] = byte('0' + micros%10)
		micros /= 10
	}
	return out
}

func (u *capacityUpstream) wait(r *http.Request, d time.Duration) bool {
	if d <= 0 {
		return r.Context().Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.Context().Done():
		return false
	case <-t.C:
		return true
	}
}

func (u *capacityUpstream) write(r *http.Request, w http.ResponseWriter, rc *http.ResponseController, payload []byte) bool {
	if r.Context().Err() != nil {
		return false
	}
	if _, err := w.Write(payload); err != nil {
		if r.Context().Err() != nil {
			u.cancelled.Add(1)
		} else {
			u.writeErrors.Add(1)
		}
		return false
	}
	if err := rc.Flush(); err != nil {
		if r.Context().Err() != nil {
			u.cancelled.Add(1)
		} else {
			u.writeErrors.Add(1)
		}
		return false
	}
	return true
}

func (u *capacityUpstream) Snapshot() capacity.CapacityUpstreamSnapshot {
	return capacity.CapacityUpstreamSnapshot{
		Requests:    u.requests.Load(),
		Bytes:       u.bytes.Load(),
		Cancelled:   u.cancelled.Load(),
		WriteErrors: u.writeErrors.Load(),
		BadRequests: u.badRequests.Load(),
		Active:      u.active.Load(),
		MaxActive:   u.maxActive.Load(),
	}
}

// ResetCounters clears tier-scoped counters after warmup. It must only run with
// no in-flight requests.
func (u *capacityUpstream) ResetCounters() {
	u.requests.Store(0)
	u.bytes.Store(0)
	u.cancelled.Store(0)
	u.writeErrors.Store(0)
	u.badRequests.Store(0)
	u.maxActive.Store(0)
}
