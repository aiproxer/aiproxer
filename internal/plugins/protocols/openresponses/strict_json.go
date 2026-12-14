package openresponses

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// validateJSONStrictWithLimits translates the protocol limits into the shared
// structural profile. Protocol-specific item/schema limits remain validated by
// their owning decoder after this generic pass.
func strictShapeLimits(configured Limits) jsonshape.Limits {
	defaults := DefaultLimits()
	if configured == (Limits{}) {
		configured = defaults
	}
	if configured.MaxRequestSizeBytes <= 0 {
		configured.MaxRequestSizeBytes = defaults.MaxRequestSizeBytes
	}
	if configured.MaxItemDepth <= 0 {
		configured.MaxItemDepth = defaults.MaxItemDepth
	}
	shape := jsonshape.RequestEnvelopeLimits()
	shape.MaxBytes = int64(configured.MaxRequestSizeBytes)
	shape.MaxDepth = configured.MaxItemDepth
	shape.RejectDuplicateNames = true
	return shape
}

func validateJSONStrictWithLimits(data []byte, configured Limits) error {
	defaults := DefaultLimits()
	if configured == (Limits{}) {
		configured = defaults
	}
	if configured.MaxRequestSizeBytes <= 0 {
		configured.MaxRequestSizeBytes = defaults.MaxRequestSizeBytes
	}
	if configured.MaxItemDepth <= 0 {
		configured.MaxItemDepth = defaults.MaxItemDepth
	}

	shape := strictShapeLimits(configured)
	_, err := jsonshape.Preflight(data, shape)
	if err == nil {
		return nil
	}
	return mapStrictJSONError(err)
}

func mapStrictJSONError(err error) error {
	if err == nil {
		return nil
	}
	var shapeErr *jsonshape.Error
	if !errors.As(err, &shapeErr) {
		return fmt.Errorf("%w: invalid JSON", ErrDecodeFailed)
	}
	switch shapeErr.Kind {
	case jsonshape.KindTooLarge:
		return &LimitExceededError{
			Param:   "request_size",
			Limit:   shapeErr.Limit,
			Actual:  shapeErr.Value,
			Message: "request payload size exceeds limit",
			Err:     ErrLimitExceeded,
		}
	case jsonshape.KindTooDeep:
		return &LimitExceededError{
			Param:   "item_depth",
			Limit:   shapeErr.Limit,
			Actual:  shapeErr.Value,
			Message: fmt.Sprintf("JSON depth %d exceeds limit %d", shapeErr.Value, shapeErr.Limit),
			Err:     ErrLimitExceeded,
		}
	case jsonshape.KindTooManyTokens, jsonshape.KindTooManyItems,
		jsonshape.KindStringTooLong, jsonshape.KindKeyTooLong, jsonshape.KindNumberTooLong:
		return &LimitExceededError{
			Param:   "request_shape",
			Limit:   shapeErr.Limit,
			Actual:  shapeErr.Value,
			Message: "request JSON shape exceeds limit",
			Err:     ErrLimitExceeded,
		}
	case jsonshape.KindCanceled:
		return fmt.Errorf("%w: request canceled", ErrDecodeFailed)
	case jsonshape.KindDuplicateName:
		return fmt.Errorf("%w: duplicate key", ErrDecodeFailed)
	case jsonshape.KindInvalidUTF8:
		return fmt.Errorf("%w: invalid UTF-8 encoding", ErrDecodeFailed)
	case jsonshape.KindMalformed:
		switch shapeErr.Reason {
		case jsonshape.MalformedTrailingData, jsonshape.MalformedMultipleValues:
			return ErrTrailingData
		case jsonshape.MalformedIncomplete:
			return fmt.Errorf("%w: unclosed JSON structure", ErrDecodeFailed)
		default:
			return fmt.Errorf("%w: malformed JSON", ErrDecodeFailed)
		}
	default:
		return fmt.Errorf("%w: malformed JSON", ErrDecodeFailed)
	}
}

type scanMember struct {
	key  string
	span jsonshape.Span
}

// requestScan collects the strict scan's top-level member spans and
// input-array item keys for decodeRequest's single-scan fast path.
type requestScan struct {
	members      []scanMember
	inputSpan    jsonshape.Span
	inputPresent bool
	foldedInput  bool
	itemFacts    []*wireItemFacts
}

func (s *requestScan) rawMapValues(data []byte) map[string]jsoncodec.RawMessage {
	m := make(map[string]jsoncodec.RawMessage, len(s.members))
	for _, mem := range s.members {
		m[mem.key] = data[mem.span.Offset : mem.span.Offset+mem.span.Length : mem.span.Offset+mem.span.Length]
	}
	return m
}

func (s *requestScan) canEnvelope(data []byte) bool {
	if !s.inputPresent || s.foldedInput {
		return false
	}
	if s.inputSpan.Offset < 0 || s.inputSpan.Length <= 0 || s.inputSpan.Offset+s.inputSpan.Length > int64(len(data)) {
		return false
	}
	if data[s.inputSpan.Offset] != '[' {
		return false
	}
	// Only splice when the controls copy is smaller than the array dropped.
	return int64(len(data))-s.inputSpan.Length+2 <= s.inputSpan.Length
}

func stripInputSpan(data []byte, span jsonshape.Span) []byte {
	size := len(data) - int(span.Length) + 2
	out := make([]byte, size)
	start := int(span.Offset)
	copy(out, data[:start])
	out[start], out[start+1] = '[', ']'
	copy(out[start+2:], data[int(span.Offset+span.Length):])
	return out
}

// scanRequestStrict runs the strict shape validation scan once, collecting
// top-level member spans and input item keys. A scanner failure is returned
// as the mapped strict-validation error, identical to
// validateJSONStrictWithLimits. ok=false means the caller must take the
// legacy multi-pass path (non-object root, trailing data, unscannable shape).
func scanRequestStrict(data []byte, configured Limits) (*requestScan, bool) {
	shape := strictShapeLimits(configured)
	scan := &requestScan{}
	var (
		depth       int
		rootSeen    bool
		rootObj     bool
		rootDone    bool
		trailing    bool
		currentKey  string
		inInput     bool
		currentItem *wireItemFacts
	)
	completeMember := func(span jsonshape.Span) {
		scan.members = append(scan.members, scanMember{key: currentKey, span: span})
		if currentKey == "input" {
			scan.inputSpan = span
			scan.inputPresent = true
		}
		currentKey = ""
		inInput = false
	}
	handler := jsonshape.EventHandlerFunc(func(e jsonshape.Event) error {
		if rootDone {
			trailing = true
			return nil
		}
		if !rootSeen {
			rootSeen = true
			rootObj = e.Type == jsonshape.EventObjectStart
			if e.Type == jsonshape.EventObjectStart || e.Type == jsonshape.EventArrayStart {
				depth++
			}
			return nil
		}
		switch e.Type {
		case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
			if depth == 1 && currentKey == "input" && e.Type == jsonshape.EventArrayStart {
				inInput = true
			} else if depth == 2 && inInput {
				currentItem = &wireItemFacts{}
				scan.itemFacts = append(scan.itemFacts, currentItem)
			}
			depth++
		case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
			depth--
			if depth == 0 {
				rootDone = true
				return nil
			}
			if depth == 2 && inInput {
				currentItem = nil
			}
			if depth == 1 {
				completeMember(e.Span)
			}
		case jsonshape.EventKey:
			if depth == 1 {
				currentKey = e.Key
				if e.Key != "input" && strings.EqualFold(e.Key, "input") {
					scan.foldedInput = true
				}
			} else if depth == 3 && inInput && currentItem != nil {
				currentItem.keys = append(currentItem.keys, e.Key)
			}
		default:
			if depth == 1 {
				completeMember(e.Span)
			} else if depth == 2 && inInput {
				scan.itemFacts = append(scan.itemFacts, nil)
			}
		}
		return nil
	})
	scanner := jsonshape.NewScanner(context.Background(), shape, jsonshape.WithKeyEvents(), jsonshape.WithEventHandler(handler))
	if err := scanner.Feed(data); err != nil {
		return nil, false
	}
	if _, err := scanner.Finish(); err != nil {
		return nil, false
	}
	if !rootObj || !rootDone || trailing {
		return nil, false
	}
	return scan, true
}
