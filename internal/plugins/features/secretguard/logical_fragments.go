package secretguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// FragmentKind identifies the canonical representation supplied to a detector.
type FragmentKind uint8

const (
	FragmentText FragmentKind = iota
	FragmentJSON
)

// FragmentKind aliases keep the representation names explicit at call sites.
const (
	FragmentKindText = FragmentText
	FragmentKindJSON = FragmentJSON
)

// LogicalFragment is one bounded canonical content unit. Raw is transient
// request content and must stay inside the feature boundary. Raw may borrow
// canonical bytes: detectors must treat it as immutable until the scan returns.
type LogicalFragment struct {
	Location string
	Kind     FragmentKind
	// Text retains an admitted text fragment in its immutable canonical form.
	// Raw is used for JSON fragments and remains available for feature-private
	// test/source construction. Exactly one representation is populated by the
	// canonical walker.
	Text string
	Raw  []byte

	// privateID distinguishes canonical fields that intentionally share a
	// public location (for example tool-result text and raw JSON content).
	// It never crosses the feature-private merger boundary.
	privateID   string
	blob        *aipapi.ContentBlob
	mirror      []byte
	replace     func([]byte)
	replaceText func(string)
}

func (f LogicalFragment) setRaw(raw []byte) {
	if f.replaceText != nil {
		f.replaceText(string(raw))
		return
	}
	if f.replace != nil {
		f.replace(raw)
	}
}

func (f LogicalFragment) setText(text string) {
	if f.replaceText != nil {
		f.replaceText(text)
		return
	}
	if f.replace != nil {
		f.replace([]byte(text))
	}
}

// textValue returns the immutable text representation without materializing a
// byte slice. Raw-backed fragments are retained for private test/source
// callers, so the fallback is intentionally lazy.
func (f LogicalFragment) textValue() string {
	if f.Text != "" || f.Raw == nil {
		return f.Text
	}
	return string(f.Raw)
}

// rawBytes materializes text only for byte-oriented occurrence mapping or
// mutation. JSON fragments already retain their admitted byte representation.
func (f LogicalFragment) rawBytes() []byte {
	if f.Raw != nil {
		return f.Raw
	}
	return []byte(f.Text)
}

type scanBudget struct {
	maxBytes int
	used     int
	limitHit bool
}

func (b *scanBudget) admitBlob(blob *aipapi.ContentBlob) bool {
	if blob.Len() > int64(b.maxBytes-b.used) {
		b.limitHit = true
		return false
	}
	return b.admit(int(blob.Len()))
}

func (f LogicalFragment) load() (LogicalFragment, error) {
	if f.blob == nil {
		return f, nil
	}
	if f.Kind == FragmentText {
		text, err := blobread.ReadText(f.blob, MaxScanMaxBytes)
		if err != nil {
			return LogicalFragment{}, err
		}
		f.Text = text
	} else {
		raw, err := blobread.Read(f.blob, MaxScanMaxBytes)
		if err != nil {
			return LogicalFragment{}, err
		}
		if f.mirror != nil {
			if err := validateJSONMirror(raw, f.mirror); err != nil {
				return LogicalFragment{}, err
			}
		}
		f.Raw = raw
	}
	f.blob = nil
	return f, nil
}

type secretProbeFactory interface {
	NewSecretProbe() func([]byte) bool
}

type probeWriter struct {
	probe   func([]byte) bool
	matched bool
}

func (w *probeWriter) Write(p []byte) (int, error) {
	w.matched = w.matched || w.probe(p)
	return len(p), nil
}

func (f LogicalFragment) mayContainExact(ctx context.Context, factory secretProbeFactory) (bool, error) {
	w := probeWriter{probe: factory.NewSecretProbe()}
	if err := blobread.Walk(f.blob, func(p []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _ = w.Write(p)
		return nil
	}); err != nil {
		return false, err
	}
	if w.matched || f.Kind != FragmentJSON {
		return w.matched, nil
	}
	err := blobread.ScanJSON(ctx, f.blob, func(e blobread.JSONEvent) error {
		if e.Type == blobread.JSONKey && !w.matched {
			w.matched = factory.NewSecretProbe()([]byte(e.Key))
		}
		return nil
	}, func() io.Writer {
		if w.matched {
			return nil
		}
		w.probe = factory.NewSecretProbe()
		return &w
	})
	if err != nil {
		if errors.Is(err, aipapi.ErrContentBlobRead) || ctx.Err() != nil {
			return false, err
		}
		// The byte-oriented matcher owns nonstandard JSON and malformed fallbacks.
		return true, nil
	}
	return w.matched, nil
}

func newScanBudget(maxBytes int) *scanBudget {
	if maxBytes <= 0 {
		maxBytes = DefaultScanMaxBytes
	}
	return &scanBudget{maxBytes: min(maxBytes, MaxScanMaxBytes)}
}

// admit reserves one original logical fragment before either detector sees it.
// Derived JSON scalar values never pass through this method.
func (b *scanBudget) admit(n int) bool {
	if b == nil || n <= 0 || b.limitHit {
		return false
	}
	if n > b.maxBytes-b.used {
		b.limitHit = true
		return false
	}
	b.used += n
	return true
}

// walkLogicalFragments emits whole text and raw JSON units from eligible user
// prompts and tool output in stable canonical order. Instructions, model
// tool-call arguments, and tool definitions are never admitted or emitted.
func walkLogicalFragments(call *aipapi.Call, budget *scanBudget) []LogicalFragment {
	if call == nil {
		return nil
	}
	if budget == nil {
		budget = newScanBudget(0)
	}

	fragments := make([]LogicalFragment, 0)
	appendText := func(location string, value *string, slot **aipapi.ContentBlob) bool {
		text, blob := *value, *slot
		if blob != nil {
			if !budget.admitBlob(blob) {
				return budget.limitHit
			}
		} else if !budget.admit(len(text)) {
			return budget.limitHit
		}
		fragments = append(fragments, LogicalFragment{
			Location:    location,
			Kind:        FragmentText,
			Text:        text,
			blob:        blob,
			privateID:   fmt.Sprintf("fragment[%d]", len(fragments)),
			replaceText: func(text string) { *value, *slot = text, nil },
		})
		return false
	}
	appendJSON := func(location string, raw, mirror []byte, slot **aipapi.ContentBlob, assign func([]byte)) {
		fragments = append(fragments, LogicalFragment{
			Location:  location,
			Kind:      FragmentJSON,
			Raw:       raw,
			blob:      *slot,
			mirror:    mirror,
			privateID: fmt.Sprintf("fragment[%d]", len(fragments)),
			replace: func(raw []byte) {
				assign(raw)
				*slot = nil
			},
		})
	}
	appendRawJSON := func(location string, value *jsoncodec.RawMessage, slot **aipapi.ContentBlob) bool {
		raw := []byte(*value)
		if *slot != nil {
			if !budget.admitBlob(*slot) {
				return budget.limitHit
			}
		} else if !budget.admit(len(raw)) {
			return budget.limitHit
		}
		appendJSON(location, raw, nil, slot, func(raw []byte) { *value = bytes.Clone(raw) })
		return false
	}
	appendContentPart := func(location string, part *aipapi.ContentPart) bool {
		if part == nil {
			return false
		}
		switch part.Kind {
		case aipapi.ContentPartText, aipapi.ContentPartToolResult:
			return appendText(location, &part.Text, &part.TextBlob)
		case aipapi.ContentPartJSON:
			var raw, mirror []byte
			mirrored := part.Annotation != nil && part.Annotation.Type == "json_content"
			if part.TextBlob != nil {
				if !budget.admitBlob(part.TextBlob) {
					return budget.limitHit
				}
				if mirrored {
					mirror = part.Annotation.Data
				}
			} else {
				if !budget.admit(len(part.Text)) {
					return budget.limitHit
				}
				raw = []byte(part.Text)
			}
			appendJSON(location, raw, mirror, &part.TextBlob, func(raw []byte) {
				part.Text = string(raw)
				if mirrored {
					part.Annotation.Data = bytes.Clone(raw)
				}
			})
			return false
		default:
			return false
		}
	}
	appendMessage := func(messages []aipapi.Message, prefix string) bool {
		for i := range messages {
			if messages[i].Role != aipapi.RoleUser && messages[i].Role != aipapi.RoleTool {
				continue
			}
			for j := range messages[i].Parts {
				loc := fmt.Sprintf("%s[%d].parts[%d]", prefix, i, j)
				part := &messages[i].Parts[j]
				switch part.Kind {
				case aipapi.PartText:
					if appendText(loc, &part.Text, &part.TextBlob) {
						return true
					}
				case aipapi.PartJSON:
					if appendRawJSON(loc, &part.Content, &part.ContentBlob) {
						return true
					}
				case aipapi.PartToolResult:
					if appendText(loc, &part.Text, &part.TextBlob) {
						return true
					}
					if appendRawJSON(loc, &part.Content, &part.ContentBlob) {
						return true
					}
				}
			}
		}
		return false
	}

	appendItems := func(items []aipapi.Item) bool {
		for i := range items {
			item := &items[i]
			switch item.Kind {
			case aipapi.ItemKindMessage:
				if item.Role != aipapi.RoleUser && item.Role != aipapi.RoleTool {
					continue
				}
				for j := range item.Content {
					if appendContentPart(fmt.Sprintf("items[%d].content[%d]", i, j), &item.Content[j]) {
						return true
					}
				}
			case aipapi.ItemKindToolResult:
				if item.ToolResult == nil {
					continue
				}
				result := item.ToolResult
				location := fmt.Sprintf("items[%d].tool_result.output", i)
				if result.RawOutput {
					var admitted bool
					if result.OutputBlob != nil {
						admitted = budget.admitBlob(result.OutputBlob)
					} else {
						admitted = budget.admit(len(result.Output))
					}
					if budget.limitHit {
						return true
					}
					if admitted {
						appendJSON(location, []byte(result.Output), nil, &result.OutputBlob, func(raw []byte) { result.Output = string(raw) })
					}
				} else if appendText(location, &result.Output, &result.OutputBlob) {
					return true
				}
				for j := range item.ToolResult.Parts {
					if appendContentPart(fmt.Sprintf("items[%d].tool_result.parts[%d]", i, j), &item.ToolResult.Parts[j]) {
						return true
					}
				}
			}
		}
		return false
	}

	if call.HasItemAuthority() {
		if appendItems(call.Items) {
			return fragments
		}
	} else if appendMessage(call.Messages, "messages") {
		return fragments
	}
	return fragments
}
