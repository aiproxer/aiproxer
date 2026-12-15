package openairesponses

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// DecodeCreateRequestResume decodes a Responses HTTP create request reusing
// any verified item prefix and parsing all current non-history fields and
// suffix items through the existing decoder. It falls back to a full cold
// decode whenever the prefix is absent, mismatched, shape-ineligible or its
// namespace replay cannot be proven equivalent under current declarations.
//
// Returns the decoded create, one coverage item per source input item in
// source order (prefix + suffix), and any error. Items is nil on decode error.
func DecodeCreateRequestResume(body []byte, opts DecodeOptions, prefix prefixreuse.VerifiedPrefix) (*DecodedCreate, []prefixreuse.DecodedItem, error) {
	return decodeCreateRequest(body, opts, &prefix, func() bool { return toolprovenance.ValidCarrier(body) })
}

func assignInputItemID(item aipapi.Item, emitted int) aipapi.Item {
	prefix := string(item.Kind)
	if item.Kind == aipapi.ItemKindMessage {
		prefix = "msg"
	}
	var idBuf [48]byte
	id := append(idBuf[:0], prefix...)
	id = append(id, '-')
	id = strconv.AppendInt(id, int64(emitted), 10)
	if len(id) > len(idBuf) {
		item.ID = fmt.Sprintf("%s-%d", prefix, emitted)
	} else {
		item.ID = string(id)
	}
	return item
}

// parseInputRecorded is parseInput with per-source-item coverage recording
// (active when prefix is non-nil) and verified-prefix resume. The boolean
// result reports complete source mapping coverage exactly as parseInput did.
func parseInputRecorded(raw jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string, prefix *prefixreuse.VerifiedPrefix, canResume bool) ([]aipapi.Item, []prefixreuse.DecodedItem, bool, error) {
	if len(raw) == 0 {
		return nil, nil, false, errors.New("openairesponses: input is empty")
	}
	switch raw[0] {
	case '"':
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return nil, nil, false, fmt.Errorf("openairesponses: input string: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return nil, nil, false, errors.New("openairesponses: input string is empty")
		}
		items, err := inputMessageItems(aipapi.Message{
			Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(s)},
		})
		return items, nil, true, err
	case '[':
		var rawItems []jsoncodec.RawMessage
		if err := jsoncodec.UnmarshalValidated(raw, &rawItems); err != nil {
			return nil, nil, false, fmt.Errorf("openairesponses: input array: %w", err)
		}
		return parseInputArrayItems(rawItems, namespaceTools, policy, prefix, canResume)
	default:
		return nil, nil, false, errors.New("openairesponses: input must be a string or array")
	}
}

// parseInputColdRange parses rawItems[start:] through the existing item
// decoder, appending canonical items with cold ID assignment and, when
// recorded is non-nil, one coverage entry per source item. The boolean
// reports whether every parsed source item produced canonical output.
func parseInputColdRange(rawItems []jsoncodec.RawMessage, start int, namespaceTools *namespaceToolMapping, policy string, out []aipapi.Item, recorded []prefixreuse.DecodedItem) ([]aipapi.Item, []prefixreuse.DecodedItem, bool, error) {
	complete := true
	for i := start; i < len(rawItems); i++ {
		parsed, replay, err := parseOrderedInputItem(rawItems[i], namespaceTools, policy)
		if err != nil {
			if errors.Is(err, errSkipMalformedHistory) {
				complete = false
				if recorded != nil {
					recorded[i] = prefixreuse.DecodedItem{SourceIndex: i, Outcome: prefixreuse.OmittedMalformedHistory}
				}
				continue
			}
			return nil, nil, false, fmt.Errorf("openairesponses: input[%d]: %w", i, err)
		}
		var emitted []aipapi.Item
		if recorded != nil {
			emitted = make([]aipapi.Item, 0, len(parsed))
		}
		for _, item := range parsed {
			item = assignInputItemID(item, len(out))
			out = append(out, item)
			if recorded != nil {
				emitted = append(emitted, item)
			}
		}
		if recorded != nil {
			recorded[i] = prefixreuse.DecodedItem{
				SourceIndex: i, Outcome: prefixreuse.DecodedItems, Items: emitted, Namespace: replay,
			}
		}
	}
	return out, recorded, complete, nil
}

// resumePrefixItems rebuilds the canonical prefix from verified coverage
// items: each recorded namespace operation is replayed in source order
// against a clone of the current mapping, projected tool names are re-derived
// from that replay, and source IDs are reassigned by emitted position, so
// the result equals cold decode element-for-element. Any operation or shape
// that cannot be proven equivalent returns ok=false and the caller cold
// decodes the full current input on the untouched mapping. On success the
// replayed mapping (including suffix effects) replaces the caller's mapping.
func resumePrefixItems(rawItems []jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string, prefix *prefixreuse.VerifiedPrefix) ([]aipapi.Item, []prefixreuse.DecodedItem, bool, bool) {
	if prefix == nil || namespaceTools == nil || !prefix.Present || prefix.SourceCount != len(rawItems) ||
		len(prefix.Items) == 0 || len(prefix.Items) > len(rawItems) {
		return nil, nil, false, false
	}
	for i, item := range prefix.Items {
		if item.SourceIndex != i {
			return nil, nil, false, false
		}
		switch item.Outcome {
		case prefixreuse.DecodedItems:
			if len(item.Items) == 0 {
				return nil, nil, false, false
			}
		case prefixreuse.OmittedMalformedHistory:
			if len(item.Items) != 0 || item.Namespace.Kind != prefixreuse.NamespaceReplayNone {
				return nil, nil, false, false
			}
		default:
			return nil, nil, false, false
		}
		switch item.Namespace.Kind {
		case prefixreuse.NamespaceReplayNone:
		case prefixreuse.NamespaceReplayFlat:
			if item.Namespace.Name == "" {
				return nil, nil, false, false
			}
		case prefixreuse.NamespaceReplayProjected:
			if item.Namespace.Namespace == "" || item.Namespace.Name == "" {
				return nil, nil, false, false
			}
		case prefixreuse.NamespaceReplayResult:
			if item.Namespace.Namespace == "" {
				return nil, nil, false, false
			}
		default:
			return nil, nil, false, false
		}
	}
	replayMapping := namespaceTools.clone()
	out := make([]aipapi.Item, 0, len(rawItems))
	recorded := make([]prefixreuse.DecodedItem, len(rawItems))
	complete := true
	for i, item := range prefix.Items {
		projected := ""
		switch item.Namespace.Kind {
		case prefixreuse.NamespaceReplayNone:
		case prefixreuse.NamespaceReplayFlat:
			if err := replayMapping.mapFlatHistory(item.Namespace.Name); err != nil {
				return nil, nil, false, false
			}
		case prefixreuse.NamespaceReplayProjected:
			if policy == namespaceToolPolicyReject {
				return nil, nil, false, false
			}
			name, err := replayMapping.mapHistory(item.Namespace.Namespace, item.Namespace.Name)
			if err != nil {
				return nil, nil, false, false
			}
			projected = name
		case prefixreuse.NamespaceReplayResult:
			if policy == namespaceToolPolicyReject {
				return nil, nil, false, false
			}
		}
		if item.Outcome == prefixreuse.OmittedMalformedHistory {
			complete = false
			recorded[i] = prefixreuse.DecodedItem{SourceIndex: i, Outcome: prefixreuse.OmittedMalformedHistory}
			continue
		}
		emitted := make([]aipapi.Item, 0, len(item.Items))
		foundToolCall := false
		for _, it := range item.Items {
			clone := it
			if clone.ToolCall != nil {
				foundToolCall = true
				if projected != "" {
					tc := *clone.ToolCall
					tc.Name = projected
					clone.ToolCall = &tc
				}
			}
			clone = assignInputItemID(clone, len(out))
			out = append(out, clone)
			emitted = append(emitted, clone)
		}
		if item.Namespace.Kind == prefixreuse.NamespaceReplayProjected && !foundToolCall {
			return nil, nil, false, false
		}
		recorded[i] = prefixreuse.DecodedItem{
			SourceIndex: i, Outcome: prefixreuse.DecodedItems, Items: emitted, Namespace: item.Namespace,
		}
	}
	out, recorded, suffixComplete, err := parseInputColdRange(rawItems, len(prefix.Items), replayMapping, policy, out, recorded)
	if err != nil {
		return nil, nil, false, false
	}
	*namespaceTools = *replayMapping
	return out, recorded, complete && suffixComplete, true
}

// spannedResponsesEnvelope replaces the capture-spanned input array with an
// empty one so the controls decodes do not copy every item twice (once as
// wire RawMessages, once as the raw-body map values). The caller slices
// each item from the validated body for the duration of the decode and the
// item parsers copy every retained string or raw part out, so no decoded
// value aliases the body.
func spannedResponsesEnvelope(body []byte, opts DecodeOptions) ([]byte, bool) {
	if len(opts.historyItems) == 0 {
		return body, false
	}
	span := opts.historySpan
	end, err := span.End()
	if err != nil || span.Offset < 0 || span.Length < 2 || end > int64(len(body)) || body[span.Offset] != '[' || body[end-1] != ']' {
		return body, false
	}
	last := span.Offset + 1
	for _, item := range opts.historyItems {
		next, err := item.End()
		if err != nil || item.Offset < last || item.Length <= 0 || next > end-1 {
			return body, false
		}
		last = next
	}
	size := len(body) - int(span.Length) + 2
	// Do not add a large controls copy when history cannot pay for it.
	if int64(size) > span.Length {
		return body, false
	}
	controls := make([]byte, size)
	start := int(span.Offset)
	copy(controls, body[:start])
	controls[start], controls[start+1] = '[', ']'
	copy(controls[start+2:], body[end:])
	return controls, true
}

// parseInputArrayItems is the array branch of parseInputRecorded: it
// resumes any verified prefix, then cold-parses the remaining items. It
// takes already-split raw items so the capture-spanned decode can feed
// item slices without re-joining and re-parsing the whole input array.
func parseInputArrayItems(rawItems []jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string, prefix *prefixreuse.VerifiedPrefix, canResume bool) ([]aipapi.Item, []prefixreuse.DecodedItem, bool, error) {
	if err := frontendlimits.Count("input", len(rawItems), frontendlimits.MaxMessages); err != nil {
		return nil, nil, false, err
	}
	if canResume {
		if out, recorded, complete, ok := resumePrefixItems(rawItems, namespaceTools, policy, prefix); ok {
			return out, recorded, complete, nil
		}
	}
	var recorded []prefixreuse.DecodedItem
	if prefix != nil {
		recorded = make([]prefixreuse.DecodedItem, len(rawItems))
	}
	out, recorded, complete, err := parseInputColdRange(rawItems, 0, namespaceTools, policy, nil, recorded)
	if err != nil {
		return nil, nil, false, err
	}
	return out, recorded, complete, nil
}

// spannedRawItems slices each capture-spanned input item out of the scanned
// body without copying a byte. The item parsers copy every retained string
// or raw part out of these slices, so no decoded value aliases the body
// beyond this synchronous decode.
func spannedRawItems(body []byte, items []jsonshape.Span) []jsoncodec.RawMessage {
	rawItems := make([]jsoncodec.RawMessage, len(items))
	for i, item := range items {
		rawItems[i] = body[item.Offset : item.Offset+item.Length : item.Offset+item.Length]
	}
	return rawItems
}

// envelopeInputKeyOK reports whether the spliced controls envelope contains
// exactly one top-level input member under its exact spelling. Folded or
// duplicate members change which array the plain struct decode selects, so
// the caller must fall back to the original body when they are present.
func envelopeInputKeyOK(envelope []byte) bool {
	exact, folded := 0, 0
	handler := jsonshape.EventHandlerFunc(func(e jsonshape.Event) error {
		if e.Type == jsonshape.EventKey && e.TopLevel {
			switch {
			case e.Key == "input":
				exact++
			case strings.EqualFold(e.Key, "input"):
				folded++
			}
		}
		return nil
	})
	limits := jsonshape.Limits{MaxBytes: int64(len(envelope))}.Normalized(jsonshape.RequestEnvelopeLimits())
	scanner := jsonshape.NewScanner(context.Background(), limits, jsonshape.WithKeyEvents(), jsonshape.WithEventHandler(handler))
	if err := scanner.Feed(envelope); err != nil {
		return false
	}
	if _, err := scanner.Finish(); err != nil {
		return false
	}
	return exact == 1 && folded == 0
}
