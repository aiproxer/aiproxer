package reasoningpreservation

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func ComputeAnchor(msg aipapi.Message) ([32]byte, error) {
	if msg.Role != aipapi.RoleAssistant {
		return [32]byte{}, fmt.Errorf("%s: anchor requires assistant message", ID)
	}
	h := sha256.New()
	writeLenString(h, "role")
	writeLenString(h, string(msg.Role))
	seq := 0
	for _, p := range msg.Parts {
		if p.Kind == aipapi.PartReasoning {
			continue
		}
		if err := writeNonReasoningPart(h, seq, p); err != nil {
			return [32]byte{}, err
		}
		seq++
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, nil
}

// DerivePlacements places every reasoning block at index 0 when only a flat
// reasoning slice is available (equal indexes preserve block order). Prefer
// DerivePlacementsFromParts when the interleaved assistant parts are known.
func DerivePlacements(nonReasoningCount int, reasoning []aipapi.Part) ([]PlacedReasoning, error) {
	if nonReasoningCount < 0 {
		return nil, fmt.Errorf("%s: nonReasoningCount must be >= 0", ID)
	}
	out := make([]PlacedReasoning, 0, len(reasoning))
	for i, p := range reasoning {
		if p.Kind != aipapi.PartReasoning || p.Reasoning == nil {
			return nil, fmt.Errorf("%s: DerivePlacements requires PartReasoning at index %d", ID, i)
		}
		out = append(out, PlacedReasoning{
			BeforeNonReasoningPart: 0,
			Part:                   clonePart(p),
		})
	}
	return out, nil
}

func DerivePlacementsFromParts(parts []aipapi.Part) ([]PlacedReasoning, int, error) {
	nonReasoning := 0
	var reasoning []PlacedReasoning
	for _, p := range parts {
		if p.Kind == aipapi.PartReasoning {
			if p.Reasoning == nil {
				return nil, 0, fmt.Errorf("%s: nil reasoning payload", ID)
			}
			reasoning = append(reasoning, PlacedReasoning{
				BeforeNonReasoningPart: nonReasoning,
				Part:                   clonePart(p),
			})
			continue
		}
		nonReasoning++
	}
	return reasoning, nonReasoning, nil
}

func writeNonReasoningPart(w io.Writer, index int, p aipapi.Part) error {
	writeLenString(w, "part")
	_ = binary.Write(w, binary.BigEndian, int32(index))
	writeLenString(w, string(p.Kind))
	switch p.Kind {
	case aipapi.PartText:
		return writePartText(w, p)
	case aipapi.PartJSON:
		canon, err := canonicalizeJSON(p.Content)
		if err != nil {
			return err
		}
		writeLenBytes(w, canon)
		writeLenString(w, p.ToolCallID)
		writeLenString(w, p.ToolName)
	case aipapi.PartToolResult:
		writeLenString(w, p.ToolCallID)
		writeLenString(w, p.ToolName)
		if p.ContentBlob != nil {
			return blobread.WithText(p.ContentBlob, aipapi.MaxPartJSONBytes, func(_ string, raw []byte) error {
				writeToolResultContent(w, raw)
				return nil
			})
		}
		writeToolResultContent(w, p.Content)
	case aipapi.PartImageRef:
		writeLenString(w, p.ImageRef)
		writeLenString(w, p.ImageMIME)
	case aipapi.PartFileRef:
		writeLenString(w, p.FileRef)
		writeLenString(w, p.FileMIME)
		writeLenString(w, p.FileName)
	default:
		if err := writePartText(w, p); err != nil {
			return err
		}
		writeLenBytes(w, p.Content)
		writeLenString(w, p.ToolCallID)
		writeLenString(w, p.ToolName)
		writeLenString(w, p.ImageRef)
		writeLenString(w, p.FileRef)
	}
	return nil
}

func writePartText(w io.Writer, p aipapi.Part) error {
	if p.TextBlob == nil {
		writeLenString(w, p.Text)
		return nil
	}
	r, err := p.OpenText()
	if err != nil {
		return err
	}
	size := p.TextLen()
	_ = binary.Write(w, binary.BigEndian, uint32(size))
	n, err := io.Copy(w, io.LimitReader(r, size+1))
	if err == nil && n != size {
		err = aipapi.ErrContentBlobRead
	}
	return errors.Join(err, r.Close())
}

func writeToolResultContent(w io.Writer, raw jsoncodec.RawMessage) {
	if canon, err := canonicalizeJSON(raw); err == nil {
		raw = canon
	}
	writeLenBytes(w, raw)
}

func canonicalizeJSON(raw jsoncodec.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s: empty json", ID)
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	norm, err := normalizeJSONValue(v)
	if err != nil {
		return nil, err
	}
	return jsoncodec.Marshal(norm)
}

func normalizeJSONValue(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for _, k := range keys {
			nv, err := normalizeJSONValue(t[k])
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i := range t {
			nv, err := normalizeJSONValue(t[i])
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case jsoncodec.Number:
		return t, nil
	default:
		return t, nil
	}
}

func writeLenString(w io.Writer, s string) {
	writeLenBytes(w, []byte(s))
}

func writeLenBytes(w io.Writer, b []byte) {
	_ = binary.Write(w, binary.BigEndian, uint32(len(b)))
	_, _ = w.Write(b)
}

func clonePart(p aipapi.Part) aipapi.Part {
	out := p
	if len(p.Content) > 0 {
		out.Content = append(jsoncodec.RawMessage(nil), p.Content...)
	}
	if p.Reasoning != nil {
		rp := *p.Reasoning
		if p.Reasoning.Opaque != nil {
			rp.Opaque = append(jsoncodec.RawMessage(nil), p.Reasoning.Opaque...)
		}
		out.Reasoning = &rp
	}
	return out
}
