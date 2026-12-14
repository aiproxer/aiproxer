package conversationprojection

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"math"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// IdentityVersion1 is the pinned prefix for version 1 message identities.
const IdentityVersion1 = "v1"

// MessageIdentity is the versioned replay-stable semantic digest of a complete message.
// Format: "v1:<64-char lowercase hex sha256>".
type MessageIdentity string

func (id MessageIdentity) String() string {
	return string(id)
}

// Version returns the version prefix of this identity (e.g. "v1").
func (id MessageIdentity) Version() string {
	version, _, found := strings.Cut(string(id), ":")
	if !found {
		return ""
	}
	return version
}

// Digest returns the lowercase hex hash portion of this identity.
func (id MessageIdentity) Digest() string {
	_, digest, found := strings.Cut(string(id), ":")
	if !found {
		return ""
	}
	return digest
}

// Validate checks that id conforms to "v1:<64-char lowercase hex sha256>".
func (id MessageIdentity) Validate() error {
	s := string(id)
	if s == "" {
		return fmt.Errorf("%w: empty identity string", ErrInvalidMessageIdentity)
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return fmt.Errorf("%w: expected <version>:<digest>", ErrInvalidMessageIdentity)
	}
	if parts[0] != IdentityVersion1 {
		return fmt.Errorf("%w: unsupported version %q", ErrInvalidMessageIdentity, parts[0])
	}
	digest := parts[1]
	if len(digest) != 64 {
		return fmt.Errorf("%w: digest length %d (want 64)", ErrInvalidMessageIdentity, len(digest))
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return fmt.Errorf("%w: invalid lowercase hex character in digest", ErrInvalidMessageIdentity)
		}
	}
	return nil
}

// IsValid reports whether id is a valid v1 message identity.
func (id MessageIdentity) IsValid() bool {
	return id.Validate() == nil
}

// ParseMessageIdentity parses and validates a raw identity string.
func ParseMessageIdentity(raw string) (MessageIdentity, error) {
	id := MessageIdentity(strings.TrimSpace(raw))
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// ContentKind classifies normalized content parts for semantic identity calculation.
type ContentKind string

const (
	ContentKindText         ContentKind = "text"
	ContentKindImageRef     ContentKind = "image_ref"
	ContentKindFileRef      ContentKind = "file_ref"
	ContentKindVideoRef     ContentKind = "video_ref"
	ContentKindRefusal      ContentKind = "refusal"
	ContentKindReasoning    ContentKind = "reasoning"
	ContentKindSummary      ContentKind = "summary"
	ContentKindAnnotation   ContentKind = "annotation"
	ContentKindAssistantRef ContentKind = "assistant_ref"
	ContentKindJSON         ContentKind = "json"
	ContentKindToolResult   ContentKind = "tool_result"
	ContentKindExtension    ContentKind = "extension"
)

// NormalizedAnnotation holds deterministic annotation data.
type NormalizedAnnotation struct {
	Type string               `json:"type,omitempty"`
	Data jsoncodec.RawMessage `json:"data,omitempty"`
}

// NormalizedExtension carries vendor-prefixed custom content parts.
type NormalizedExtension struct {
	Namespace   string               `json:"namespace,omitempty"`
	Type        string               `json:"type"`
	Implementor string               `json:"implementor,omitempty"`
	Data        jsoncodec.RawMessage `json:"data,omitempty"`
}

// NormalizedReasoning holds normalized reasoning metadata and payload.
type NormalizedReasoning struct {
	Dialect                 string               `json:"dialect,omitempty"`
	Text                    string               `json:"text,omitempty"`
	Signature               string               `json:"signature,omitempty"`
	Opaque                  jsoncodec.RawMessage `json:"opaque,omitempty"`
	Summary                 jsoncodec.RawMessage `json:"summary,omitempty"`
	Content                 jsoncodec.RawMessage `json:"content,omitempty"`
	EncryptedContent        jsoncodec.RawMessage `json:"encrypted_content,omitempty"`
	EncryptedContentPresent bool                 `json:"encrypted_content_present,omitempty"`
}

// NormalizedContent is one ordered semantic content fragment in a message atom.
type NormalizedContent struct {
	Kind ContentKind `json:"kind"`

	Text string `json:"text,omitempty"`

	ImageRef  string `json:"image_ref,omitempty"`
	ImageMIME string `json:"image_mime,omitempty"`

	FileRef  string `json:"file_ref,omitempty"`
	FileData string `json:"file_data,omitempty"`
	FileMIME string `json:"file_mime,omitempty"`
	FileName string `json:"file_name,omitempty"`

	VideoRef  string `json:"video_ref,omitempty"`
	VideoMIME string `json:"video_mime,omitempty"`

	Refusal            string                    `json:"refusal,omitempty"`
	ChatRefusalContent aipapi.ChatRefusalContent `json:"chat_refusal_content,omitempty"`

	Reasoning *NormalizedReasoning `json:"reasoning,omitempty"`

	Summary string `json:"summary,omitempty"`

	Annotation *NormalizedAnnotation `json:"annotation,omitempty"`

	AssistantRef string `json:"assistant_ref,omitempty"`

	JSON jsoncodec.RawMessage `json:"json,omitempty"`

	Extension *NormalizedExtension `json:"extension,omitempty"`

	blob *aipapi.ContentBlob
}

// MessageAtomV1 is the internal representation-neutral projection of a complete message.
type MessageAtomV1 struct {
	Role    aipapi.Role         `json:"role"`
	Content []NormalizedContent `json:"content"`
}

// MessageIdentityOf computes the versioned semantic identity for a legacy message.
func MessageIdentityOf(msg aipapi.Message) (MessageIdentity, error) {
	atom, err := AtomOfMessage(msg)
	if err != nil {
		return "", err
	}
	return HashAtom(atom)
}

// ItemIdentityOf computes the versioned semantic identity for an item.
func ItemIdentityOf(item aipapi.Item) (MessageIdentity, error) {
	atom, err := AtomOfItem(item)
	if err != nil {
		return "", err
	}
	return HashAtom(atom)
}

// trimmedValidatedRole is the single role authority shared by AtomOfItem,
// AtomOfMessage, and the direct empty-view validation, so the hashed and
// unhashed trajectories cannot drift on role acceptance or error identity.
func trimmedValidatedRole(role aipapi.Role) (aipapi.Role, error) {
	trimmed := aipapi.Role(strings.TrimSpace(string(role)))
	if trimmed == "" {
		return "", ErrInvalidRole
	}
	switch trimmed {
	case aipapi.RoleSystem, aipapi.RoleDeveloper, aipapi.RoleUser, aipapi.RoleAssistant, aipapi.RoleTool:
		return trimmed, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidRole, trimmed)
	}
}

// AtomOfMessage projects a legacy message to its normalized MessageAtomV1.
// Streamable blob fields remain backed by their source until serialization.
func AtomOfMessage(msg aipapi.Message) (MessageAtomV1, error) {
	role, err := trimmedValidatedRole(msg.Role)
	if err != nil {
		return MessageAtomV1{}, err
	}

	if len(msg.Parts) == 0 {
		return MessageAtomV1{}, ErrEmptyMessage
	}

	contents := make([]NormalizedContent, 0, len(msg.Parts))
	for _, p := range msg.Parts {
		norm, err := partToNormalized(p)
		if err != nil {
			return MessageAtomV1{}, err
		}
		contents = append(contents, norm)
	}

	return MessageAtomV1{
		Role:    role,
		Content: contents,
	}, nil
}

// AtomOfItem projects a message item to its normalized MessageAtomV1.
func AtomOfItem(item aipapi.Item) (MessageAtomV1, error) {
	if item.Kind != aipapi.ItemKindMessage {
		return MessageAtomV1{}, fmt.Errorf("%w: item kind is %q", ErrNonMessageItem, item.Kind)
	}

	if item.Reference != nil || item.ToolCall != nil || item.ToolResult != nil ||
		item.Reasoning != nil || item.Compaction != nil || item.Extension != nil {
		return MessageAtomV1{}, fmt.Errorf("%w: message item contains non-message variant fields", ErrNonMessageItem)
	}

	role, err := trimmedValidatedRole(item.Role)
	if err != nil {
		return MessageAtomV1{}, err
	}

	if len(item.Content) == 0 {
		return MessageAtomV1{}, ErrEmptyMessage
	}

	contents := make([]NormalizedContent, 0, len(item.Content))
	for _, cp := range item.Content {
		norm, err := contentPartToNormalized(cp)
		if err != nil {
			return MessageAtomV1{}, err
		}
		contents = append(contents, norm)
	}

	return MessageAtomV1{
		Role:    role,
		Content: contents,
	}, nil
}

var atomHasherPool = sync.Pool{New: func() any { return sha256.New() }}

// HashAtom returns the versioned MessageIdentity for atom.
func HashAtom(atom MessageAtomV1) (MessageIdentity, error) {
	h, ok := atomHasherPool.Get().(hash.Hash)
	if !ok || h == nil {
		h = sha256.New()
	}
	h.Reset()
	defer atomHasherPool.Put(h)
	if err := writeAtom(h, atom); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var hexBuf [2 * sha256.Size]byte
	hex.Encode(hexBuf[:], sum[:])
	var b strings.Builder
	b.Grow(len(IdentityVersion1) + 1 + len(hexBuf))
	b.WriteString(IdentityVersion1)
	b.WriteByte(':')
	b.Write(hexBuf[:])
	return MessageIdentity(b.String()), nil
}

type atomPartEncoder struct {
	buf bytes.Buffer
	enc *jsoncodec.Encoder
}

var atomPartEncoderPool = sync.Pool{New: func() any { return newAtomPartEncoder() }}

func newAtomPartEncoder() *atomPartEncoder {
	e := &atomPartEncoder{}
	e.enc = jsoncodec.NewEncoder(&e.buf)
	return e
}

func acquireAtomPartEncoder() *atomPartEncoder {
	e, ok := atomPartEncoderPool.Get().(*atomPartEncoder)
	if !ok || e == nil {
		return newAtomPartEncoder()
	}
	e.buf.Reset()
	return e
}

// maxPooledAtomBufCap bounds the backing arrays retained by the pool, in
// the spirit of encoding/json's internal buffer pool: a single part with
// megabyte inline text must not pin its buffer per pooled encoder.
const maxPooledAtomBufCap = 64 << 10

func releaseAtomPartEncoder(e *atomPartEncoder) {
	if e.buf.Cap() > maxPooledAtomBufCap {
		return
	}
	e.buf.Reset()
	atomPartEncoderPool.Put(e)
}

func (e *atomPartEncoder) encode(v any) ([]byte, error) {
	e.buf.Reset()
	if err := e.enc.Encode(v); err != nil {
		return nil, err
	}
	b := e.buf.Bytes()
	return b[:len(b)-1], nil
}

// CanonicalAtomBytes returns the deterministic JSON bytes for atom.
func CanonicalAtomBytes(atom MessageAtomV1) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeAtom(&buf, atom); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (atom MessageAtomV1) MarshalJSON() ([]byte, error) {
	return CanonicalAtomBytes(atom)
}

var (
	atomRolePrefixBytes    = []byte(`{"role":`)
	atomContentNullBytes   = []byte(`,"content":null}`)
	atomContentOpenBytes   = []byte(`,"content":[`)
	atomContentCloseBytes  = []byte(`]}`)
	atomCommaBytes         = []byte(",")
	atomRoleSystemBytes    = []byte(`"system"`)
	atomRoleDeveloperBytes = []byte(`"developer"`)
	atomRoleUserBytes      = []byte(`"user"`)
	atomRoleAssistantBytes = []byte(`"assistant"`)
	atomRoleToolBytes      = []byte(`"tool"`)
)

func writeAtom(w io.Writer, atom MessageAtomV1) error {
	// The only writers are bytes.Buffer and hash.Hash, whose writes cannot fail.
	_, _ = w.Write(atomRolePrefixBytes)
	if err := writeAtomRole(w, atom.Role); err != nil {
		return err
	}
	if atom.Content == nil {
		_, _ = w.Write(atomContentNullBytes)
		return nil
	}
	_, _ = w.Write(atomContentOpenBytes)
	for i, part := range atom.Content {
		if i > 0 {
			_, _ = w.Write(atomCommaBytes)
		}
		if err := writeAtomPart(w, part); err != nil {
			return err
		}
	}
	_, _ = w.Write(atomContentCloseBytes)
	return nil
}

func writeAtomRole(w io.Writer, role aipapi.Role) error {
	switch role {
	case aipapi.RoleSystem:
		_, _ = w.Write(atomRoleSystemBytes)
		return nil
	case aipapi.RoleDeveloper:
		_, _ = w.Write(atomRoleDeveloperBytes)
		return nil
	case aipapi.RoleUser:
		_, _ = w.Write(atomRoleUserBytes)
		return nil
	case aipapi.RoleAssistant:
		_, _ = w.Write(atomRoleAssistantBytes)
		return nil
	case aipapi.RoleTool:
		_, _ = w.Write(atomRoleToolBytes)
		return nil
	}
	b, err := jsoncodec.Marshal(role)
	if err != nil {
		return err
	}
	_, _ = w.Write(b)
	return nil
}

func writeAtomPart(w io.Writer, part NormalizedContent) error {
	blob := part.blob
	if blob == nil || blob.Len() == 0 {
		if blob != nil {
			if err := canonicaljson.WriteNormalizedBlobString(io.Discard, blob); err != nil {
				return err
			}
		}
		enc := acquireAtomPartEncoder()
		defer releaseAtomPartEncoder(enc)
		b, err := enc.encode(part)
		if err != nil {
			return err
		}
		_, _ = w.Write(b)
		return nil
	}
	if blob.Len() > int64(math.MaxInt) {
		return blobread.ErrLimit
	}
	if part.Kind == ContentKindJSON {
		return writeJSONAtomPart(w, part)
	}
	var marker string
	write := canonicaljson.WriteNormalizedBlobString
	switch part.Kind {
	case ContentKindRefusal:
		part.Refusal, marker = "x", `,"refusal":"x"`
	case ContentKindFileRef:
		part.FileData, marker = "x", `,"file_data":"x"`
		write = canonicaljson.WriteBlobString
	default:
		part.Text, marker = "x", `,"text":"x"`
	}
	enc := acquireAtomPartEncoder()
	defer releaseAtomPartEncoder(enc)
	b, err := enc.encode(part)
	if err != nil {
		return err
	}
	prefix, suffix, ok := bytes.Cut(b, []byte(marker))
	if !ok {
		return fmt.Errorf("missing streamed content field in normalized atom")
	}
	_, _ = w.Write(prefix)
	_, _ = io.WriteString(w, marker[:len(marker)-3])
	if err := write(w, blob); err != nil {
		return err
	}
	_, _ = w.Write(suffix)
	return nil
}

func writeJSONAtomPart(w io.Writer, part NormalizedContent) error {
	part.Text, part.JSON = "x", jsoncodec.RawMessage("0")
	enc := acquireAtomPartEncoder()
	defer releaseAtomPartEncoder(enc)
	shape, err := enc.encode(part)
	if err != nil {
		return err
	}
	prefix, rest, ok := bytes.Cut(shape, []byte(`,"text":"x"`))
	last := bytes.LastIndex(rest, []byte(`,"json":0`))
	if !ok || last < 0 {
		return fmt.Errorf("missing streamed JSON fields in normalized atom")
	}
	return canonicaljson.WithSortedJSONBlob(part.blob, func(write func(io.Writer, bool) error) error {
		_, _ = w.Write(prefix)
		_, _ = io.WriteString(w, `,"text":`)
		if err := write(w, true); err != nil {
			return err
		}
		end := last + len(`,"json":`)
		_, _ = w.Write(rest[:end])
		if err := write(w, false); err != nil {
			return err
		}
		_, _ = w.Write(rest[end+1:])
		return nil
	})
}

// CanonicalJSON recursively parses raw JSON and re-encodes it with sorted map keys and no insignificant whitespace.
func CanonicalJSON(raw []byte) ([]byte, error) {
	return canonicaljson.SortedJSON(raw)
}

func normalizeLineEndings(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func normalizeReasoning(rp *aipapi.ReasoningPart) (*NormalizedReasoning, error) {
	if rp == nil {
		return nil, nil
	}
	nr := &NormalizedReasoning{
		Dialect:                 string(aipapi.NormalizeReasoningDialect(rp.Dialect)),
		Text:                    normalizeLineEndings(rp.Text),
		Signature:               rp.Signature,
		EncryptedContentPresent: rp.EncryptedContentPresent,
	}
	if len(rp.Opaque) > 0 {
		canon, err := CanonicalJSON(rp.Opaque)
		if err != nil {
			return nil, err
		}
		nr.Opaque = canon
	}
	if len(rp.Summary) > 0 {
		canon, err := CanonicalJSON(rp.Summary)
		if err != nil {
			return nil, err
		}
		nr.Summary = canon
	}
	if len(rp.Content) > 0 {
		canon, err := CanonicalJSON(rp.Content)
		if err != nil {
			return nil, err
		}
		nr.Content = canon
	}
	if len(rp.EncryptedContent) > 0 {
		canon, err := CanonicalJSON(rp.EncryptedContent)
		if err != nil {
			return nil, err
		}
		nr.EncryptedContent = canon
	}
	return nr, nil
}

func normalizeAnnotation(ap *aipapi.AnnotationPart) (*NormalizedAnnotation, error) {
	if ap == nil {
		return nil, nil
	}
	na := &NormalizedAnnotation{
		Type: ap.Type,
	}
	if len(ap.Data) > 0 {
		canon, err := CanonicalJSON(ap.Data)
		if err != nil {
			return nil, err
		}
		na.Data = canon
	}
	return na, nil
}

func normalizeExtension(ep *aipapi.ExtensionContentPart) (*NormalizedExtension, error) {
	if ep == nil {
		return nil, nil
	}
	ne := &NormalizedExtension{
		Namespace:   ep.Namespace,
		Type:        ep.Type,
		Implementor: ep.Implementor,
	}
	if len(ep.Data) > 0 {
		canon, err := CanonicalJSON(ep.Data)
		if err != nil {
			return nil, err
		}
		ne.Data = canon
	}
	return ne, nil
}

func partToNormalized(p aipapi.Part) (NormalizedContent, error) {
	if p.TextBlob != nil {
		p.Text = ""
	}
	switch p.Kind {
	case aipapi.PartText:
		return NormalizedContent{
			Kind: ContentKindText,
			Text: normalizeLineEndings(p.Text),
			blob: p.TextBlob,
		}, nil
	case aipapi.PartRefusal:
		return NormalizedContent{
			Kind: ContentKindRefusal, Refusal: normalizeLineEndings(p.Text), ChatRefusalContent: p.ChatRefusalContent,
			blob: p.TextBlob,
		}, nil
	case aipapi.PartImageRef:
		var ann *NormalizedAnnotation
		if len(p.Content) > 0 {
			canon, err := CanonicalJSON(p.Content)
			if err != nil {
				return NormalizedContent{}, err
			}
			ann = &NormalizedAnnotation{Type: "image_detail", Data: canon}
		}
		return NormalizedContent{
			Kind:       ContentKindImageRef,
			ImageRef:   p.ImageRef,
			ImageMIME:  p.ImageMIME,
			Annotation: ann,
		}, nil
	case aipapi.PartFileRef:
		return NormalizedContent{
			Kind:     ContentKindFileRef,
			FileRef:  p.FileRef,
			FileMIME: p.FileMIME,
			FileName: p.FileName,
		}, nil
	case aipapi.PartToolResult:
		return NormalizedContent{
			Kind: ContentKindToolResult,
			Text: normalizeLineEndings(p.Text),
			blob: p.TextBlob,
		}, nil
	case aipapi.PartJSON:
		canon, err := CanonicalJSON(p.Content)
		if err != nil {
			return NormalizedContent{}, err
		}
		ann := &NormalizedAnnotation{Type: "json_content", Data: canon}
		return NormalizedContent{
			Kind:       ContentKindJSON,
			Text:       string(canon),
			Annotation: ann,
			JSON:       canon,
		}, nil
	case aipapi.PartReasoning:
		nr, err := normalizeReasoning(p.Reasoning)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:      ContentKindReasoning,
			Reasoning: nr,
		}, nil
	default:
		return NormalizedContent{}, fmt.Errorf("unsupported part kind: %q", p.Kind)
	}
}

func contentPartToNormalized(cp aipapi.ContentPart) (NormalizedContent, error) {
	if cp.TextBlob != nil {
		cp.Text = ""
	}
	if cp.RefusalBlob != nil {
		cp.Refusal = ""
	}
	if cp.FileDataBlob != nil {
		cp.FileData = ""
	}
	switch cp.Kind {
	case aipapi.ContentPartText:
		return NormalizedContent{
			Kind: ContentKindText,
			Text: normalizeLineEndings(cp.Text),
			blob: cp.TextBlob,
		}, nil
	case aipapi.ContentPartImageRef:
		ann, err := normalizeAnnotation(cp.Annotation)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:       ContentKindImageRef,
			ImageRef:   cp.ImageRef,
			ImageMIME:  cp.ImageMIME,
			Annotation: ann,
		}, nil
	case aipapi.ContentPartFileRef:
		return NormalizedContent{
			Kind:     ContentKindFileRef,
			FileRef:  cp.FileRef,
			FileData: cp.FileData,
			blob:     cp.FileDataBlob,
			FileMIME: cp.FileMIME,
			FileName: cp.FileName,
		}, nil
	case aipapi.ContentPartVideoRef:
		return NormalizedContent{
			Kind:      ContentKindVideoRef,
			VideoRef:  cp.VideoRef,
			VideoMIME: cp.VideoMIME,
		}, nil
	case aipapi.ContentPartRefusal:
		return NormalizedContent{
			Kind: ContentKindRefusal, Refusal: normalizeLineEndings(cp.Refusal),
			ChatRefusalContent: cp.ChatRefusalContent,
			blob:               cp.RefusalBlob,
		}, nil
	case aipapi.ContentPartReasoning:
		nr, err := normalizeReasoning(cp.Reasoning)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:      ContentKindReasoning,
			Reasoning: nr,
		}, nil
	case aipapi.ContentPartSummary:
		return NormalizedContent{
			Kind:    ContentKindSummary,
			Summary: normalizeLineEndings(cp.Summary),
		}, nil
	case aipapi.ContentPartAnnotation:
		ann, err := normalizeAnnotation(cp.Annotation)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:       ContentKindAnnotation,
			Annotation: ann,
		}, nil
	case aipapi.ContentPartAssistantRef:
		return NormalizedContent{
			Kind:         ContentKindAssistantRef,
			AssistantRef: cp.AssistantRef,
		}, nil
	case aipapi.ContentPartJSON:
		canon, err := CanonicalJSON([]byte(cp.Text))
		if err != nil {
			return NormalizedContent{}, err
		}
		ann, err := normalizeAnnotation(cp.Annotation)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:       ContentKindJSON,
			Text:       string(canon),
			Annotation: ann,
			JSON:       canon,
			blob:       cp.TextBlob,
		}, nil
	case aipapi.ContentPartToolResult:
		return NormalizedContent{
			Kind: ContentKindToolResult,
			Text: normalizeLineEndings(cp.Text),
			blob: cp.TextBlob,
		}, nil
	case aipapi.ContentPartExtension:
		ext, err := normalizeExtension(cp.Extension)
		if err != nil {
			return NormalizedContent{}, err
		}
		return NormalizedContent{
			Kind:      ContentKindExtension,
			Extension: ext,
		}, nil
	default:
		return NormalizedContent{}, fmt.Errorf("unsupported content part kind: %q", cp.Kind)
	}
}
