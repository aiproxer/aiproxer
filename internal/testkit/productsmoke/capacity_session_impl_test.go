//go:build productsmoke

package productsmoke

import (
	"encoding/json"
	"fmt"
	"hash/fnv"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

// capacitySession owns one growing history. A worker keeps the session until
// the next delta would exceed the plan's maximum body; a reset starts a new
// isolated session id and base body.
type capacitySession struct {
	plan       *capacity.CapacityPlan
	shape      capacity.CapacityShape
	baseID     string
	generation int
	maxBody    int64
	toolName   string

	body    map[string]any
	items   []any
	itemKey string

	turn    int
	callSeq int
	prev    []byte
	reset   bool
}

type capacityTurnMeta struct {
	SessionID           string
	Shape               string
	Turn                int
	CommonPrefixBytes   int64
	PreviousRequestSize int64
	Reset               bool
}

type capacityDeltaSizes struct {
	Assistant  int
	ToolCall   int
	ToolResult int
	User       int
}

func newCapacitySession(plan *capacity.CapacityPlan, shape capacity.CapacityShape, worker, epoch int) *capacitySession {
	return &capacitySession{
		plan:    plan,
		shape:   shape,
		baseID:  fmt.Sprintf("capacity-worker-%02d-e%02d", worker, epoch),
		maxBody: plan.Session.MaxBodyBytes,
	}
}

func (s *capacitySession) SessionID() string {
	return fmt.Sprintf("%s-g%03d", s.baseID, s.generation)
}

func (s *capacitySession) next() ([]byte, capacityTurnMeta, error) {
	if s.body == nil {
		if err := s.initBase(); err != nil {
			return nil, capacityTurnMeta{}, err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		s.appendDelta()
		raw, err := json.Marshal(s.body)
		if err != nil {
			return nil, capacityTurnMeta{}, err
		}
		if int64(len(raw)) <= s.maxBody {
			prefix := int64(0)
			if s.prev != nil {
				prefix = capacityCommonPrefix(s.prev, raw)
			}
			meta := capacityTurnMeta{
				SessionID:           s.SessionID(),
				Shape:               s.shape.Name,
				Turn:                s.turn,
				CommonPrefixBytes:   prefix,
				PreviousRequestSize: int64(len(s.prev)),
				Reset:               s.reset,
			}
			s.prev = raw
			s.turn++
			s.reset = false
			return raw, meta, nil
		}
		if attempt == 1 {
			return nil, capacityTurnMeta{}, fmt.Errorf("session %s base plus delta exceeds max_body_bytes %d", s.SessionID(), s.maxBody)
		}
		if err := s.startNewGeneration(); err != nil {
			return nil, capacityTurnMeta{}, err
		}
	}
	return nil, capacityTurnMeta{}, fmt.Errorf("session %s could not produce a bounded body", s.SessionID())
}

func (s *capacitySession) initBase() error {
	raw, body, items, itemKey, err := buildCapacitySessionBase(s.plan, s.shape)
	if err != nil {
		return err
	}
	if int64(len(raw)) > s.maxBody {
		return fmt.Errorf("session base %d exceeds max_body_bytes %d", len(raw), s.maxBody)
	}
	s.body = body
	s.items = items
	s.itemKey = itemKey
	s.toolName = "tool_00"
	return nil
}

func (s *capacitySession) startNewGeneration() error {
	s.generation++
	s.turn = 0
	s.callSeq = 0
	s.prev = nil
	s.reset = true
	return s.initBase()
}

func (s *capacitySession) appendDelta() {
	sizes := s.sampleDelta()
	callID := fmt.Sprintf("call_%s_%06d", s.SessionID(), s.callSeq)
	s.callSeq++
	const argumentsPrefix = `{"path":"README.md","payload":"`
	const argumentsSuffix = `"}`
	argumentsFill := max(0, sizes.ToolCall-len(argumentsPrefix)-len(argumentsSuffix))
	arguments := argumentsPrefix + capacityFiller(argumentsFill) + argumentsSuffix

	if s.itemKey == "messages" {
		s.items = append(s.items,
			map[string]any{
				"role":    "assistant",
				"content": capacityFiller(sizes.Assistant),
				"tool_calls": []any{map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      s.toolName,
						"arguments": arguments,
					},
				}},
			},
			map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      capacityFiller(sizes.ToolResult),
			},
			map[string]any{
				"role":    "user",
				"content": capacityFiller(sizes.User),
			},
		)
	} else {
		s.items = append(s.items,
			map[string]any{
				"type": "message",
				"role": "assistant",
				"content": []any{map[string]any{
					"type": "input_text",
					"text": capacityFiller(sizes.Assistant),
				}},
			},
			map[string]any{
				"type":      "function_call",
				"call_id":   callID,
				"name":      s.toolName,
				"arguments": arguments,
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  capacityFiller(sizes.ToolResult),
			},
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{map[string]any{
					"type": "input_text",
					"text": capacityFiller(sizes.User),
				}},
			},
		)
	}
	s.body[s.itemKey] = s.items
}

func (s *capacitySession) sampleDelta() capacityDeltaSizes {
	total := int(capacitySessionDeltaBytes(s.SessionID(), s.turn, s.plan.Session.DeltaBytesMin, s.plan.Session.DeltaBytesMedian, s.plan.Session.DeltaBytesMax))
	assistant := max(1, total*s.plan.Session.AssistantShare/100)
	toolCall := max(1, total*s.plan.Session.ToolCallShare/100)
	toolResult := max(1, total*s.plan.Session.ToolResultShare/100)
	user := total - assistant - toolCall - toolResult
	if user < 1 {
		user = 1
	}
	return capacityDeltaSizes{Assistant: assistant, ToolCall: toolCall, ToolResult: toolResult, User: user}
}

// capacitySessionDeltaBytes samples deterministically from a triangular-ish
// two-segment distribution whose midpoint is the requested median. It uses only
// plan dimensions and session identity, so a direct control run replays the
// same sequence without shared state.
func capacitySessionDeltaBytes(key string, turn int, min, median, max int64) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	var turnBytes [8]byte
	for i := range turnBytes {
		turnBytes[i] = byte(turn >> (8 * i))
	}
	_, _ = h.Write(turnBytes[:])
	u := float64(h.Sum64()>>11) / float64(uint64(1)<<53)
	if u < 0.5 {
		return min + int64(u*2*float64(median-min))
	}
	return median + int64((u-0.5)*2*float64(max-median))
}

func capacityCommonPrefix(a, b []byte) int64 {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return int64(i)
		}
	}
	return int64(n)
}
