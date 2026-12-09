package compactionfacts

import (
	"crypto/sha256"
	"hash"
	"io"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// WriteField writes a length-prefixed key-value field to w:
// name + "=" + strconv.Itoa(len(val)) + ":" + val + "|"
func WriteField(w io.Writer, name, val string) {
	_, _ = io.WriteString(w, name)
	_, _ = w.Write([]byte{'='})
	_, _ = io.WriteString(w, strconv.Itoa(len(val)))
	_, _ = w.Write([]byte{':'})
	_, _ = io.WriteString(w, val)
	_, _ = w.Write([]byte{'|'})
}

// WriteFieldHeader writes the length-prefixed header for a field:
// name + "=" + strconv.Itoa(valLen) + ":"
func WriteFieldHeader(w io.Writer, name string, valLen int) {
	_, _ = io.WriteString(w, name)
	_, _ = w.Write([]byte{'='})
	_, _ = io.WriteString(w, strconv.Itoa(valLen))
	_, _ = w.Write([]byte{':'})
}

// WriteFieldTrailer writes the field delimiter "|".
func WriteFieldTrailer(w io.Writer) {
	_, _ = w.Write([]byte{'|'})
}

// WriteItemCanonical streams the deterministic canonical representation of an Item
// directly into w, matching the exact format required for semantic hashing without
// allocating intermediate strings.Builder payload copies.
func WriteItemCanonical(w io.Writer, it aipapi.Item) error {
	return writeItemCanonical(w, it, nil)
}

func writeItemCanonical(w io.Writer, it aipapi.Item, b *Builder) error {
	if w != nil {
		WriteField(w, "kind", string(it.Kind))
		WriteField(w, "role", string(it.Role))
	}
	for _, cp := range it.Content {
		if w != nil {
			WriteField(w, "content.kind", string(cp.Kind))
		}
		if err := writeContentFacts(w, b, cp); err != nil {
			return err
		}
	}
	if w != nil && it.ToolCall != nil {
		WriteField(w, "tool_call", "present")
		WriteField(w, "tool_call.name", it.ToolCall.Name)
	}
	if it.ToolResult != nil {
		if w != nil {
			WriteField(w, "tool_result", "present")
		}
		if err := writeTextFact(w, b, "tool_result.output", it.ToolResult.Output, it.ToolResult.OutputBlob); err != nil {
			return err
		}
		if b != nil {
			for _, cp := range it.ToolResult.Parts {
				if err := writeContentFacts(nil, b, cp); err != nil {
					return err
				}
			}
		}
	}
	if b != nil && it.Reasoning != nil && it.Reasoning.Reasoning != nil {
		b.FeedField(it.Reasoning.Reasoning.Text)
	}
	return nil
}

func writeContentFacts(w io.Writer, b *Builder, cp aipapi.ContentPart) error {
	if err := writeTextFact(w, b, "content.text", cp.Text, cp.TextBlob); err != nil {
		return err
	}
	if err := writeTextFact(w, b, "content.refusal", cp.Refusal, cp.RefusalBlob); err != nil {
		return err
	}
	if w != nil {
		WriteField(w, "content.summary", cp.Summary)
	}
	if b != nil {
		b.FeedField(cp.Summary)
		if cp.Reasoning != nil {
			b.FeedField(cp.Reasoning.Text)
		}
	}
	return nil
}

func writeTextFact(w io.Writer, b *Builder, name, text string, blob *aipapi.ContentBlob) error {
	if blob == nil {
		if w != nil {
			WriteField(w, name, text)
		}
		if b != nil {
			b.FeedField(text)
		}
		return nil
	}
	r, err := blob.Open()
	if err != nil {
		return err
	}
	// The semantic hash commits to the length-prefixed raw bytes, not a nested
	// content hash. Substituting blob.SHA256() would change inline fingerprints.
	if w != nil {
		_, _ = io.WriteString(w, name+"="+strconv.FormatInt(blob.Len(), 10)+":")
	}
	var buf [32 * 1024]byte
	remaining := blob.Len()
	for remaining > 0 {
		n, err := blobread.ReadFull(r, buf[:min(int64(len(buf)), remaining)])
		if err != nil {
			_ = r.Close()
			return aipapi.ErrContentBlobRead
		}
		if w != nil {
			_, _ = w.Write(buf[:n])
		}
		if b != nil {
			b.FeedTextChunkBytes(buf[:n])
		}
		remaining -= int64(n)
	}
	n, end := blobread.ReadFull(r, buf[:1])
	if closeErr := r.Close(); n != 0 || end != io.EOF || closeErr != nil {
		return aipapi.ErrContentBlobRead
	}
	if w != nil {
		WriteFieldTrailer(w)
	}
	if b != nil && blob.Len() > 0 {
		b.EndField()
	}
	return nil
}

// HashItem computes the SHA-256 semantic hash, or zero if its source fails.
func HashItem(it aipapi.Item) [32]byte {
	h := sha256.New()
	if err := WriteItemCanonical(h, it); err != nil {
		return [32]byte{}
	}
	return [32]byte(h.Sum(nil))
}

// ItemHasher computes an item hash incrementally by streaming fields and chunks.
type ItemHasher struct {
	h hash.Hash
}

// NewItemHasher starts hashing an item with the given kind and role.
func NewItemHasher(kind aipapi.ItemKind, role aipapi.Role) *ItemHasher {
	ih := &ItemHasher{h: sha256.New()}
	WriteField(ih.h, "kind", string(kind))
	WriteField(ih.h, "role", string(role))
	return ih
}

// AddContentPart records a content part on the item.
func (ih *ItemHasher) AddContentPart(kind aipapi.ContentPartKind, text, refusal, summary string) {
	WriteField(ih.h, "content.kind", string(kind))
	WriteField(ih.h, "content.text", text)
	WriteField(ih.h, "content.refusal", refusal)
	WriteField(ih.h, "content.summary", summary)
}

// AddToolCall records a tool call on the item.
func (ih *ItemHasher) AddToolCall(name string) {
	WriteField(ih.h, "tool_call", "present")
	WriteField(ih.h, "tool_call.name", name)
}

// AddToolResult records a tool result on the item.
func (ih *ItemHasher) AddToolResult(output string) {
	WriteField(ih.h, "tool_result", "present")
	WriteField(ih.h, "tool_result.output", output)
}

// BeginContentText begins streaming a ContentPartText with a known byte length.
// It writes "content.kind=4:text|" and the header "content.text=<valLen>:".
// The returned io.Writer streams into the hash.
// Call EndContentText() after writing exactly valLen bytes to complete the part.
func (ih *ItemHasher) BeginContentText(valLen int) io.Writer {
	WriteField(ih.h, "content.kind", string(aipapi.ContentPartText))
	WriteFieldHeader(ih.h, "content.text", valLen)
	return ih.h
}

// EndContentText closes the content.text field and emits trailing empty refusal and summary fields.
func (ih *ItemHasher) EndContentText() {
	WriteFieldTrailer(ih.h)
	WriteField(ih.h, "content.refusal", "")
	WriteField(ih.h, "content.summary", "")
}

// Writer returns an io.Writer to stream payload chunks directly into the item hash.
func (ih *ItemHasher) Writer() io.Writer {
	return ih.h
}

// Sum returns the final 32-byte SHA-256 hash.
func (ih *ItemHasher) Sum() [32]byte {
	var out [32]byte
	copy(out[:], ih.h.Sum(nil))
	return out
}

// Digest computes a deterministic 32-byte SHA-256 digest over ALL behavior-relevant
// compaction fact fields and the completion status.
func Digest(f RequestFacts, complete bool) [32]byte {
	h := sha256.New()
	if complete {
		WriteField(h, "complete", "true")
	} else {
		WriteField(h, "complete", "false")
	}
	WriteField(h, "operation", string(f.Operation))
	WriteField(h, "tool_count", strconv.Itoa(f.ToolCount))
	WriteField(h, "estimated_tokens", strconv.Itoa(f.EstimatedTokens))
	WriteField(h, "item_count", strconv.Itoa(f.ItemCount))
	WriteField(h, "item_hashes.len", strconv.Itoa(len(f.ItemHashes)))
	for i, ih := range f.ItemHashes {
		WriteField(h, "item_hash."+strconv.Itoa(i), string(ih[:]))
	}
	WriteField(h, "tail_len", strconv.Itoa(f.TailLen))
	for i := 0; i < f.TailLen && i < len(f.TailHashes); i++ {
		WriteField(h, "tail_hash."+strconv.Itoa(i), string(f.TailHashes[i][:]))
	}
	WriteField(h, "prefix_items", strconv.Itoa(f.PrefixItems))
	WriteField(h, "prefix_hash", string(f.PrefixHash[:]))
	if f.StartRuleMatched {
		WriteField(h, "start_rule_matched", "true")
	} else {
		WriteField(h, "start_rule_matched", "false")
	}
	WriteField(h, "start_rule_id", f.StartRuleID)
	WriteField(h, "start_rule_mode", strconv.Itoa(int(f.StartRuleMode)))
	WriteField(h, "start_rule_evidence", string(f.StartRuleEvidence))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
