package anthropicmessages

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type cachePartKey struct {
	index int
	part  int
}

type orderedCacheMarks struct {
	tools    map[int]anthropic.CacheControlEphemeralParam
	system   map[cachePartKey]anthropic.CacheControlEphemeralParam
	messages map[cachePartKey]anthropic.CacheControlEphemeralParam
	count    int
}

func resolveOrderedCacheMarks(call *aipapi.Call, support bool) (orderedCacheMarks, bool, error) {
	if call == nil {
		return orderedCacheMarks{}, false, fmt.Errorf("anthropic: nil call")
	}
	anchors, present, err := call.OrderedCacheBreakpoints()
	if err != nil {
		return orderedCacheMarks{}, false, fmt.Errorf("anthropic: ordered cache breakpoints: %w", err)
	}
	if !present {
		return orderedCacheMarks{}, false, nil
	}
	if !support {
		return orderedCacheMarks{}, false, errors.New("anthropic: client ordered cache breakpoints are not supported by this adapter")
	}
	if err := aipapi.ValidateOrderedCacheBreakpoints(*call); err != nil {
		return orderedCacheMarks{}, false, fmt.Errorf("anthropic: ordered cache breakpoint layout: %w", err)
	}
	if err := aipapi.ResolveOrderedCacheBreakpoints(*call); err != nil {
		return orderedCacheMarks{}, false, fmt.Errorf("anthropic: ordered cache breakpoint anchor mismatch: %w", err)
	}
	marks := orderedCacheMarks{
		tools:    make(map[int]anthropic.CacheControlEphemeralParam),
		system:   make(map[cachePartKey]anthropic.CacheControlEphemeralParam),
		messages: make(map[cachePartKey]anthropic.CacheControlEphemeralParam),
		count:    len(anchors),
	}
	for _, anchor := range anchors {
		param, err := cacheControlParam(anchor.TTL)
		if err != nil {
			return orderedCacheMarks{}, false, err
		}
		switch anchor.Scope {
		case aipapi.OrderedCacheScopeTool:
			marks.tools[anchor.Index] = param
		case aipapi.OrderedCacheScopeSystem:
			marks.system[cachePartKey{index: anchor.Index, part: anchor.PartIndex}] = param
		case aipapi.OrderedCacheScopeMessage:
			marks.messages[cachePartKey{index: anchor.Index, part: anchor.PartIndex}] = param
		}
	}
	return marks, true, nil
}

func marksForMessage(marks map[cachePartKey]anthropic.CacheControlEphemeralParam, index int) map[int]anthropic.CacheControlEphemeralParam {
	if len(marks) == 0 {
		return nil
	}
	out := make(map[int]anthropic.CacheControlEphemeralParam)
	for key, param := range marks {
		if key.index == index {
			out[key.part] = param
		}
	}
	return out
}

type orderedFinalMark struct {
	param anthropic.CacheControlEphemeralParam
	last  bool
}

// finalCacheMarks returns explicit markers in provider prefix order and marks
// the one attached to the last eligible outbound block. A top-level directive
// occupies that final block; an unmarked eligible block after the last marker
// means no explicit marker is on it.
func finalCacheMarks(p anthropic.MessageNewParams) []orderedFinalMark {
	lastKind, lastIndex, lastPart := "", -1, -1
	for i := len(p.Messages) - 1; i >= 0 && lastKind == ""; i-- {
		blocks := p.Messages[i].Content
		for j, block := range slices.Backward(blocks) {
			if block.OfText != nil && strings.TrimSpace(block.OfText.Text) != "" ||
				block.OfImage != nil || block.OfDocument != nil || block.OfToolUse != nil || block.OfToolResult != nil {
				lastKind, lastIndex, lastPart = "message", i, j
				break
			}
		}
	}
	if lastKind == "" {
		for i, v := range slices.Backward(p.System) {
			if strings.TrimSpace(v.Text) != "" {
				lastKind, lastIndex = "system", i
				break
			}
		}
	}
	if lastKind == "" && len(p.Tools) > 0 {
		lastKind, lastIndex = "tool", len(p.Tools)-1
	}

	var marks []orderedFinalMark
	for i, tool := range p.Tools {
		if tool.OfTool != nil && tool.OfTool.CacheControl.Type != "" {
			marks = append(marks, orderedFinalMark{param: tool.OfTool.CacheControl, last: lastKind == "tool" && i == lastIndex})
		}
	}
	for i, block := range p.System {
		if block.CacheControl.Type != "" {
			marks = append(marks, orderedFinalMark{param: block.CacheControl, last: lastKind == "system" && i == lastIndex})
		}
	}
	for i, message := range p.Messages {
		for j, block := range message.Content {
			if block.OfText != nil && block.OfText.CacheControl.Type != "" {
				marks = append(marks, orderedFinalMark{param: block.OfText.CacheControl, last: lastKind == "message" && i == lastIndex && j == lastPart})
			}
		}
	}
	return marks
}

// validateFinalCacheLayout rechecks the typed provider request before I/O.
// It never repairs a layout: a cap, TTL-order, final-block conflict, or lost
// admitted marker is a local error.
func validateFinalCacheLayout(p anthropic.MessageNewParams, expectedExplicit int) error {
	marks := finalCacheMarks(p)
	if expectedExplicit >= 0 && len(marks) != expectedExplicit {
		return errors.New("anthropic: admitted ordered cache breakpoint was lost")
	}
	autoPresent := p.CacheControl.Type != ""
	maxExplicit := 4
	if autoPresent {
		maxExplicit = 3
	}
	if len(marks) > maxExplicit {
		return errors.New("anthropic: too many cache breakpoints")
	}
	shortSeen := false
	for _, mark := range marks {
		ttl, ok := cacheTTLFromParam(mark.param)
		if !ok {
			return errors.New("anthropic: invalid cache breakpoint")
		}
		if effectiveOrderedTTL(ttl) == aipapi.AutomaticCacheTTL5m {
			shortSeen = true
		} else if shortSeen {
			return errors.New("anthropic: longer cache TTL follows a shorter TTL")
		}
	}
	if autoPresent {
		autoTTL, ok := cacheTTLFromParam(p.CacheControl)
		if !ok {
			return errors.New("anthropic: invalid automatic cache directive")
		}
		if effectiveOrderedTTL(autoTTL) == aipapi.AutomaticCacheTTL1h && shortSeen {
			return errors.New("anthropic: longer cache TTL follows a shorter TTL")
		}
		for _, mark := range marks {
			if !mark.last {
				continue
			}
			lastTTL, ok := cacheTTLFromParam(mark.param)
			if !ok || effectiveOrderedTTL(lastTTL) != effectiveOrderedTTL(autoTTL) {
				return errors.New("anthropic: final cache breakpoint conflicts with automatic caching")
			}
		}
	}
	return nil
}

func effectiveOrderedTTL(ttl aipapi.AutomaticCacheTTL) aipapi.AutomaticCacheTTL {
	if ttl == aipapi.AutomaticCacheTTL1h {
		return aipapi.AutomaticCacheTTL1h
	}
	return aipapi.AutomaticCacheTTL5m
}
