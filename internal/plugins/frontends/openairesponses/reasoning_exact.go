package openairesponses

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func canonExactResponsesReasoning(part *aipapi.ReasoningPart) (jsoncodec.RawMessage, error) {
	if part == nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if aipapi.NormalizeReasoningDialect(part.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return nil, errReasoningDialectSkip
	}
	if len(part.Opaque) == 0 {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	canon, err := openairesponsesitem.CanonizeReasoningItemOpaque(part.Opaque)
	if err != nil {
		return nil, err
	}
	return canon, nil
}

var errReasoningDialectSkip = fmt.Errorf("openairesponses: reasoning dialect not representable")

func exactReasoningWireObject(part *aipapi.ReasoningPart) (map[string]any, error) {
	canon, err := canonExactResponsesReasoning(part)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := jsoncodec.Unmarshal(canon, &obj); err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if obj == nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	return obj, nil
}

func exactReasoningAddedShell(canon jsoncodec.RawMessage) (jsoncodec.RawMessage, error) {
	var obj map[string]jsoncodec.RawMessage
	if err := jsoncodec.Unmarshal(canon, &obj); err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	id := obj["id"]
	typ := obj["type"]
	if len(id) == 0 || len(typ) == 0 {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	status, hasStatus := obj["status"]
	return marshalExactReasoningShell(id, typ, status, hasStatus)
}

func marshalExactReasoningShell(id, typ, status jsoncodec.RawMessage, hasStatus bool) (jsoncodec.RawMessage, error) {
	shell := map[string]jsoncodec.RawMessage{
		"id":      id,
		"type":    typ,
		"summary": jsoncodec.RawMessage("[]"),
	}
	if hasStatus {
		shell["status"] = status
	}
	raw, err := openairesponsesitem.MarshalEnvelope(shell)
	if err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	return jsoncodec.RawMessage(raw), nil
}

type exactReasoningTextWire struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type exactReasoningCanonWire struct {
	ID               jsoncodec.RawMessage      `json:"id"`
	Type             jsoncodec.RawMessage      `json:"type"`
	Status           jsoncodec.RawMessage      `json:"status"`
	EncryptedContent jsoncodec.RawMessage      `json:"encrypted_content"`
	Summary          []exactReasoningTextWire  `json:"summary"`
	Content          *[]exactReasoningTextWire `json:"content"`
}

// parseExactReasoningCanon derives the item ID, summary texts, added-item
// shell, and completed-item object from one parse of canonical reasoning
// bytes. It only runs on CanonizeReasoningItemOpaque output, where scalar
// fields are strings (encrypted_content may be null) and summary/content
// elements are {type,text} objects, so the typed fields reproduce the
// rejects of the separate per-field parses it replaces: a missing or
// blank id, a missing or null type, and non-string scalars are rejected,
// while absent optional fields stay absent in the done object. A
// zero-allocation scan for unknown top-level fields routes any future
// allowlisted envelope field to the generic fallback instead of
// silently dropping it from the completed item.
func parseExactReasoningCanon(canon jsoncodec.RawMessage) (string, []string, jsoncodec.RawMessage, map[string]any, error) {
	invalid := fmt.Errorf("openairesponses: invalid reasoning item")
	var wire exactReasoningCanonWire
	if err := jsoncodec.Unmarshal(canon, &wire); err != nil {
		return "", nil, nil, nil, invalid
	}
	if hasUnknownExactReasoningTopLevelField(canon) {
		return parseExactReasoningCanonGeneric(canon, invalid)
	}
	if len(wire.ID) == 0 {
		return "", nil, nil, nil, invalid
	}
	var rawID string
	if err := jsoncodec.Unmarshal(wire.ID, &rawID); err != nil {
		return "", nil, nil, nil, invalid
	}
	id := strings.TrimSpace(rawID)
	if id == "" {
		return "", nil, nil, nil, invalid
	}
	if len(wire.Type) == 0 || rawIsJSONNull(wire.Type) {
		return "", nil, nil, nil, invalid
	}
	var typ string
	if err := jsoncodec.Unmarshal(wire.Type, &typ); err != nil {
		return "", nil, nil, nil, invalid
	}
	summaries := make([]string, 0, len(wire.Summary))
	for _, s := range wire.Summary {
		summaries = append(summaries, s.Text)
	}
	addedItem, err := marshalExactReasoningShell(wire.ID, wire.Type, wire.Status, wire.Status != nil)
	if err != nil {
		return "", nil, nil, nil, err
	}
	doneObj := make(map[string]any, 4)
	doneObj["id"] = rawID
	doneObj["type"] = typ
	if wire.Summary != nil {
		summaryObj := make([]any, 0, len(wire.Summary))
		for _, s := range wire.Summary {
			summaryObj = append(summaryObj, map[string]any{"type": s.Type, "text": s.Text})
		}
		doneObj["summary"] = summaryObj
	}
	if wire.Content != nil {
		contentObj := make([]any, 0, len(*wire.Content))
		for _, c := range *wire.Content {
			contentObj = append(contentObj, map[string]any{"type": c.Type, "text": c.Text})
		}
		doneObj["content"] = contentObj
	}
	if wire.EncryptedContent != nil {
		if string(wire.EncryptedContent) == "null" {
			doneObj["encrypted_content"] = nil
		} else {
			var enc string
			if err := jsoncodec.Unmarshal(wire.EncryptedContent, &enc); err != nil {
				return "", nil, nil, nil, invalid
			}
			doneObj["encrypted_content"] = enc
		}
	}
	if wire.Status != nil && rawIsJSONNull(wire.Status) {
		return "", nil, nil, nil, invalid
	}
	if wire.Status != nil {
		var status string
		if err := jsoncodec.Unmarshal(wire.Status, &status); err != nil {
			return "", nil, nil, nil, invalid
		}
		doneObj["status"] = status
	}
	return id, summaries, addedItem, doneObj, nil
}

var exactReasoningKnownKeys = [...][]byte{
	[]byte("id"),
	[]byte("type"),
	[]byte("summary"),
	[]byte("content"),
	[]byte("encrypted_content"),
	[]byte("status"),
}

// hasUnknownExactReasoningTopLevelField reports whether the canonical
// object carries a top-level key outside the typed wire. It scans the
// deterministic MarshalEnvelope bytes tracking string and nesting state
// only, so the typed hot path stays allocation-free; a key with escape
// sequences never matches a known key and routes to the generic path.
func hasUnknownExactReasoningTopLevelField(canon []byte) bool {
	depth := 0
	inString := false
	escaped := false
	expectingKey := false
	keyStart := -1
	for i := 0; i < len(canon); i++ {
		c := canon[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
				if keyStart >= 0 {
					known := false
					for _, key := range exactReasoningKnownKeys {
						if bytes.Equal(canon[keyStart:i], key) {
							known = true
							break
						}
					}
					if !known {
						return true
					}
					keyStart = -1
				}
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			if depth == 1 && expectingKey {
				keyStart = i + 1
			}
		case '{':
			depth++
			if depth == 1 {
				expectingKey = true
			}
		case '}':
			depth--
		case ',':
			if depth == 1 {
				expectingKey = true
			}
		case ':':
			if depth == 1 {
				expectingKey = false
			}
		}
	}
	return false
}

func rawIsJSONNull(raw jsoncodec.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// parseExactReasoningCanonGeneric is the fallback for canonical bytes the
// typed wire cannot represent (an unknown envelope or element field).
// It derives the same results from the generic object so such fields
// survive in the completed item, while keeping the typed path's rejects
// for non-string id/type/status/encrypted_content and malformed
// summary/content arrays.
func parseExactReasoningCanonGeneric(canon jsoncodec.RawMessage, invalid error) (string, []string, jsoncodec.RawMessage, map[string]any, error) {
	var obj map[string]any
	if err := jsoncodec.Unmarshal(canon, &obj); err != nil || obj == nil {
		return "", nil, nil, nil, invalid
	}
	idRaw, ok := obj["id"].(string)
	if !ok || strings.TrimSpace(idRaw) == "" {
		return "", nil, nil, nil, invalid
	}
	if typRaw, ok := obj["type"].(string); !ok || typRaw == "" {
		return "", nil, nil, nil, invalid
	}
	if statusRaw, present := obj["status"]; present {
		if _, ok := statusRaw.(string); !ok {
			return "", nil, nil, nil, invalid
		}
	}
	if encRaw, present := obj["encrypted_content"]; present && encRaw != nil {
		if _, ok := encRaw.(string); !ok {
			return "", nil, nil, nil, invalid
		}
	}
	summaries := make([]string, 0)
	for _, key := range []string{"summary", "content"} {
		raw, present := obj[key]
		if !present {
			continue
		}
		arr, ok := raw.([]any)
		if !ok {
			return "", nil, nil, nil, invalid
		}
		for _, el := range arr {
			m, ok := el.(map[string]any)
			if !ok {
				return "", nil, nil, nil, invalid
			}
			text, ok := m["text"].(string)
			if !ok {
				return "", nil, nil, nil, invalid
			}
			if typeRaw, present := m["type"]; present {
				if _, ok := typeRaw.(string); !ok {
					return "", nil, nil, nil, invalid
				}
			}
			if key == "summary" {
				summaries = append(summaries, text)
			}
		}
	}
	addedItem, err := exactReasoningAddedShell(canon)
	if err != nil {
		return "", nil, nil, nil, err
	}
	return strings.TrimSpace(idRaw), summaries, addedItem, obj, nil
}
