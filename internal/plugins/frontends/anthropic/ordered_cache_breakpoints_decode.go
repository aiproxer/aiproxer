package anthropic

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

var (
	errOrderedCacheLayout         = errors.New("anthropic: cache_control layout is invalid")
	errMalformedBlockCacheControl = errors.New("anthropic: cache_control is malformed")
)

// mayContainCacheControl reports whether raw could carry a cache_control
// member under any spelling: the literal key, or an escaped spelling, which
// necessarily contains a \u escape. Skipping the full field decode when both
// are absent cannot change any outcome, because no cache_control member can
// decode from such bytes.
func mayContainCacheControl(raw []byte) bool {
	return bytes.Contains(raw, []byte(cacheControlWireKey)) || bytes.Contains(raw, []byte(`\u`))
}

func duplicateCacheControlField(err error) bool {
	return err != nil && strings.Contains(err.Error(), `duplicate field "cache_control"`)
}

// extractOrderedCacheBreakpoints turns supported block directives into one
// bounded canonical carrier and counts every remaining breakpoint as a
// content-free reduction. Supported positions are tools, top-level system text
// blocks, and direct message text blocks. Nested tool-result content and
// non-text blocks stay unsupported and explicit.
func extractOrderedCacheBreakpoints(w wireCreate, instructions []aipapi.Message, tools []aipapi.ToolDef, messageIndex []int) ([]aipapi.OrderedCacheAnchor, CacheControlBlockReduction, error) {
	var anchors []aipapi.OrderedCacheAnchor
	var blocks CacheControlBlockReduction

	for i, raw := range rawObjectArray(w.Tools) {
		if !mayContainCacheControl(raw) {
			continue
		}
		fields, err := decodeObjectFields(raw)
		if err != nil {
			if duplicateCacheControlField(err) {
				return nil, CacheControlBlockReduction{}, errMalformedBlockCacheControl
			}
			continue // parseTools already refuses this body.
		}
		ttl, present, err := parseBlockCacheControl(fields[cacheControlWireKey])
		if err != nil {
			return nil, CacheControlBlockReduction{}, fmt.Errorf("anthropic: tools[%d]: %w", i, err)
		}
		if !present {
			continue
		}
		anchor, err := orderedAnchor("tool", i, 0, ttl, tools[i].Name)
		if err != nil {
			return nil, CacheControlBlockReduction{}, err
		}
		anchors = append(anchors, anchor)
	}

	var systemBlocks []jsoncodec.RawMessage
	if jsoncodec.UnmarshalValidated(w.System, &systemBlocks) == nil {
		for j, raw := range systemBlocks {
			if !mayContainCacheControl(raw) {
				continue
			}
			fields, err := decodeObjectFields(raw)
			if err != nil {
				if duplicateCacheControlField(err) {
					return nil, CacheControlBlockReduction{}, errMalformedBlockCacheControl
				}
				continue // parseSystem already refuses this body.
			}
			if !jsonpresence.IsPresentNonNullJSON(fields[cacheControlWireKey]) {
				continue
			}
			if blockType(fields) != "text" {
				blocks.System++
				continue
			}
			ttl, _, err := parseBlockCacheControl(fields[cacheControlWireKey])
			if err != nil {
				return nil, CacheControlBlockReduction{}, fmt.Errorf("anthropic: system block[%d]: %w", j, err)
			}
			if len(instructions) == 0 || j >= len(instructions[0].Parts) {
				return nil, CacheControlBlockReduction{}, errOrderedCacheLayout
			}
			anchor, err := orderedAnchor("system", 0, j, ttl, instructions[0].Parts[j].Text)
			if err != nil {
				return nil, CacheControlBlockReduction{}, err
			}
			anchors = append(anchors, anchor)
		}
	}

	for i, raw := range w.Messages {
		if !mayContainCacheControl(raw) {
			continue
		}
		var probe map[string]jsoncodec.RawMessage
		if jsoncodec.UnmarshalValidated(raw, &probe) != nil {
			continue // Message decoding already refuses this body.
		}
		content := probe["content"]
		var shorthand string
		if jsoncodec.UnmarshalValidated(content, &shorthand) == nil {
			continue
		}
		var contentBlocks []jsoncodec.RawMessage
		if jsoncodec.UnmarshalValidated(content, &contentBlocks) != nil {
			continue
		}
		for j, block := range contentBlocks {
			fields, err := decodeObjectFields(block)
			if err != nil {
				if duplicateCacheControlField(err) {
					return nil, CacheControlBlockReduction{}, errMalformedBlockCacheControl
				}
				continue // Content decoding already refuses this body.
			}
			typ := blockType(fields)
			if typ == "tool_result" {
				blocks.recordNestedCacheControls(fields["content"])
			}
			if !jsonpresence.IsPresentNonNullJSON(fields[cacheControlWireKey]) {
				continue
			}
			if typ == "text" {
				ttl, _, err := parseBlockCacheControl(fields[cacheControlWireKey])
				if err != nil {
					return nil, CacheControlBlockReduction{}, fmt.Errorf("anthropic: messages[%d].content[%d]: %w", i, j, err)
				}
				if i >= len(messageIndex) || messageIndex[i] < 0 {
					return nil, CacheControlBlockReduction{}, errOrderedCacheLayout
				}
				part, err := parseTextBlock(block)
				if err != nil {
					return nil, CacheControlBlockReduction{}, errOrderedCacheLayout
				}
				anchor, err := orderedAnchor("message", messageIndex[i], j, ttl, part.Text)
				if err != nil {
					return nil, CacheControlBlockReduction{}, err
				}
				anchors = append(anchors, anchor)
				continue
			}
			switch typ {
			case "image", "document", "tool_use", "tool_result":
				blocks.recordUnsupportedMessageBreakpoint(fields[cacheControlWireKey], true)
			default:
				blocks.MessageContent++
			}
		}
	}
	return anchors, blocks, nil
}

func (r *CacheControlBlockReduction) recordNestedCacheControls(raw jsoncodec.RawMessage) {
	if !mayContainCacheControl(raw) {
		return
	}
	for _, block := range rawObjectArray(raw) {
		var fields map[string]jsoncodec.RawMessage
		if jsoncodec.UnmarshalValidated(block, &fields) != nil {
			continue
		}
		marker := fields[cacheControlWireKey]
		if jsonpresence.IsAbsentOrJSONNull(marker) {
			continue
		}
		r.recordUnsupportedMessageBreakpoint(marker, !r.messageBreakpointDropped && knownNestedCacheBreakpoint(block))
	}
}

func knownNestedCacheBreakpoint(block jsoncodec.RawMessage) bool {
	fields, err := decodeObjectFields(block)
	if err != nil {
		return false
	}
	switch blockType(fields) {
	case "text":
		return isNonemptyText(fields["text"])
	case "image", "document", "search_result", "tool_reference", "browser_state":
		return true
	default:
		return false
	}
}

func (r *CacheControlBlockReduction) recordUnsupportedMessageBreakpoint(raw jsoncodec.RawMessage, knownPlacement bool) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return
	}
	r.MessageContent++
	if knownPlacement && !r.messageBreakpointDropped {
		_, present, err := parseBlockCacheControl(raw)
		r.messageBreakpointDropped = present && err == nil
	}
}

func orderedAnchor(scope string, index, part int, ttl aipapi.AutomaticCacheTTL, content string) (aipapi.OrderedCacheAnchor, error) {
	anchor, err := aipapi.NewOrderedCacheAnchor(scope, index, part, ttl, content)
	if err != nil {
		return aipapi.OrderedCacheAnchor{}, fmt.Errorf("anthropic: cache_control: %w", err)
	}
	return anchor, nil
}

func rawObjectArray(raw jsoncodec.RawMessage) []jsoncodec.RawMessage {
	var out []jsoncodec.RawMessage
	if jsoncodec.UnmarshalValidated(raw, &out) != nil {
		return nil
	}
	return out
}

func blockType(fields map[string]jsoncodec.RawMessage) string {
	var typ string
	if jsoncodec.UnmarshalValidated(fields["type"], &typ) != nil {
		return ""
	}
	return typ
}

// decodeObjectFields reads one object's top-level fields, rejecting duplicate
// keys so a second cache_control cannot override the authoritative first.
func decodeObjectFields(raw jsoncodec.RawMessage) (map[string]jsoncodec.RawMessage, error) {
	dec := jsoncodec.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := token.(jsoncodec.Delim); !ok || delim != '{' {
		return nil, errors.New("expected a JSON object")
	}
	fields := make(map[string]jsoncodec.RawMessage, 4)
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("invalid object key")
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		var value jsoncodec.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	return fields, nil
}

// parseBlockCacheControl accepts only an ephemeral directive with optional
// 5m/1h TTL. Omitted TTL stays distinct from an explicit one; null is absence.
func parseBlockCacheControl(raw jsoncodec.RawMessage) (aipapi.AutomaticCacheTTL, bool, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return "", false, nil
	}
	if err := frontendlimits.Bytes("cache_control", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return "", false, err
	}
	fields, err := decodeObjectFields(raw)
	if err != nil {
		return "", false, errors.New("cache_control must be an object")
	}
	for key := range fields {
		if key != cacheControlTypeField && key != cacheControlTTLField {
			return "", false, errors.New("cache_control has an unknown field")
		}
	}
	typeRaw, ok := fields[cacheControlTypeField]
	if !ok {
		return "", false, errors.New("cache_control.type is required")
	}
	var directiveType string
	if jsoncodec.UnmarshalValidated(typeRaw, &directiveType) != nil || directiveType != cacheControlTypeEphemeral {
		return "", false, errors.New("cache_control.type must be ephemeral")
	}
	ttlRaw, ok := fields[cacheControlTTLField]
	if !ok {
		return aipapi.AutomaticCacheTTLDefault, true, nil
	}
	if jsonpresence.IsAbsentOrJSONNull(ttlRaw) {
		return "", false, errors.New("cache_control.ttl is invalid")
	}
	var ttl string
	if jsoncodec.UnmarshalValidated(ttlRaw, &ttl) != nil {
		return "", false, errors.New("cache_control.ttl is invalid")
	}
	switch aipapi.AutomaticCacheTTL(ttl) {
	case aipapi.AutomaticCacheTTL5m, aipapi.AutomaticCacheTTL1h:
		return aipapi.AutomaticCacheTTL(ttl), true, nil
	default:
		return "", false, errors.New("cache_control.ttl is invalid")
	}
}
