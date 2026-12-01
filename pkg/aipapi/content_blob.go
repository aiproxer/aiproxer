package aipapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
)

// BlobSource supplies stable length and SHA-256 metadata for immutable bytes.
// Open must return a new independent reader positioned at byte zero on each
// successful call. The caller closes each reader. The source owner, not the
// blob or its clones, controls the storage lifetime.
type BlobSource interface {
	Len() int64
	SHA256() [32]byte
	Open() (io.ReadCloser, error)
}

// ContentBlob is a read-only handle to one canonical payload. Copies of a
// canonical call share these handles. The zero value is not a valid handle.
type ContentBlob struct {
	src    BlobSource
	length int64
	digest [32]byte
}

var (
	// ErrInvalidContentBlob means a handle has no valid source or is used in an invalid slot.
	ErrInvalidContentBlob = errors.New("aipapi: invalid content blob")
	// ErrContentBlobRead means the source could not supply its declared bytes.
	// Source errors are not exposed because they may carry paths or payloads.
	ErrContentBlobRead = errors.New("aipapi: content blob read failed")
	// ErrUnmaterializedContentBlob means JSON encoding requires inline payloads.
	ErrUnmaterializedContentBlob = errors.New("aipapi: materialize content blobs before JSON encoding")
)

// NewContentBlob records the source's metadata without opening or copying its payload.
func NewContentBlob(src BlobSource) (*ContentBlob, error) {
	if isNilBlobValue(src) {
		return nil, ErrInvalidContentBlob
	}
	n := src.Len()
	if n < 0 {
		return nil, ErrInvalidContentBlob
	}
	return &ContentBlob{src: src, length: n, digest: src.SHA256()}, nil
}

func isNilBlobValue(v any) bool {
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// Len returns the exact number of stored bytes, without opening the source.
func (b *ContentBlob) Len() int64 { return b.length }

// SHA256 returns the digest of the exact stored bytes, without opening the source.
func (b *ContentBlob) SHA256() [32]byte { return b.digest }

// String does not expose the source, path, digest, or payload.
func (b ContentBlob) String() string { return "ContentBlob" }

// GoString formats the handle without exposing its source or metadata.
func (b ContentBlob) GoString() string { return b.String() }

// MarshalJSON stops ordinary JSON encoding from silently losing spilled payloads.
// Use MarshalCallJSON to encode a spill-backed call.
func (b ContentBlob) MarshalJSON() ([]byte, error) {
	return nil, ErrUnmaterializedContentBlob
}

// Open returns a new offset-zero reader. The caller must close it.
func (b *ContentBlob) Open() (io.ReadCloser, error) {
	if b == nil || b.src == nil {
		return nil, ErrInvalidContentBlob
	}
	r, err := b.src.Open()
	if err != nil || isNilBlobValue(r) {
		return nil, ErrContentBlobRead
	}
	return contentBlobReader{r}, nil
}

type contentBlobReader struct{ source io.ReadCloser }

func (r contentBlobReader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	if err != nil && err != io.EOF {
		err = ErrContentBlobRead
	}
	return n, err
}

func (r contentBlobReader) Close() error {
	if r.source.Close() != nil {
		return ErrContentBlobRead
	}
	return nil
}

func checkBlob(b *ContentBlob, hasInline, allowed bool) error {
	switch {
	case b == nil:
		return nil
	case !allowed:
		return fmt.Errorf("%w: not supported for this kind", ErrInvalidContentBlob)
	case hasInline:
		return fmt.Errorf("%w: conflicts with inline value", ErrInvalidContentBlob)
	case b.src == nil:
		return ErrInvalidContentBlob
	default:
		return nil
	}
}

func addPayloadBytes(total int, payload int64) int {
	return int(min(int64(math.MaxInt), addSaturatingInt64(int64(total), payload)))
}

func blobLen[T ~string | ~[]byte](inline T, b *ContentBlob) int64 {
	if b != nil {
		return b.Len()
	}
	return int64(len(inline))
}

func blobSHA256[T ~string | ~[]byte](inline T, b *ContentBlob) [32]byte {
	if b != nil {
		return b.SHA256()
	}
	return sha256.Sum256([]byte(inline))
}

func openTextBlob(inline string, b *ContentBlob) (io.ReadCloser, error) {
	if b != nil {
		return b.Open()
	}
	return io.NopCloser(strings.NewReader(inline)), nil
}

func openRawBlob(inline json.RawMessage, b *ContentBlob) (io.ReadCloser, error) {
	if b != nil {
		return b.Open()
	}
	return io.NopCloser(bytes.NewReader(inline)), nil
}

func (b *ContentBlob) readAll() ([]byte, error) {
	r, err := b.Open()
	if err != nil {
		return nil, err
	}
	var input io.Reader = r
	if b.Len() < math.MaxInt64 {
		input = io.LimitReader(r, b.Len()+1)
	}
	data, err := io.ReadAll(input)
	closeErr := r.Close()
	if err != nil || closeErr != nil || int64(len(data)) != b.Len() {
		return nil, ErrContentBlobRead
	}
	return data, nil
}

func loadBlob[T ~string | ~[]byte](inline *T, slot **ContentBlob, field string) error {
	if *slot == nil {
		return nil
	}
	data, err := (*slot).readAll()
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if len(data) == 0 {
		data = nil
	}
	*inline = T(data)
	*slot = nil
	return nil
}

// MaterializeBlobs returns an owned inline copy of c. It does not mutate c or
// take ownership of any source. On failure it returns no partial call. Use it
// before passing a spill-backed call to a consumer that only reads inline fields.
func MaterializeBlobs(c Call) (Call, error) {
	out := CloneCall(c)
	if err := out.materializeBlobs(); err != nil {
		return Call{}, err
	}
	return out, nil
}

func (out *Call) materializeBlobs() error {
	for _, messages := range [][]Message{out.Instructions, out.Messages} {
		for i := range messages {
			for j := range messages[i].Parts {
				if err := messages[i].Parts[j].materializeBlobs(); err != nil {
					return err
				}
			}
		}
	}
	for i := range out.Items {
		item := &out.Items[i]
		for j := range item.Content {
			if err := item.Content[j].materializeBlobs(); err != nil {
				return err
			}
		}
		if item.ToolResult != nil {
			if err := item.ToolResult.materializeBlobs(); err != nil {
				return err
			}
			for j := range item.ToolResult.Parts {
				if err := item.ToolResult.Parts[j].materializeBlobs(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// TextLen returns the number of bytes in the logical Text field.
func (p Part) TextLen() int64 { return blobLen(p.Text, p.TextBlob) }

// TextSHA256 returns the SHA-256 digest of the logical Text field.
func (p Part) TextSHA256() [32]byte { return blobSHA256(p.Text, p.TextBlob) }

// OpenText opens the logical Text field at byte zero. The caller must close it.
func (p Part) OpenText() (io.ReadCloser, error) {
	return openTextBlob(p.Text, p.TextBlob)
}

// ContentLen returns the number of bytes in the logical Content field.
func (p Part) ContentLen() int64 { return blobLen(p.Content, p.ContentBlob) }

// ContentSHA256 returns the SHA-256 digest of the logical Content field.
func (p Part) ContentSHA256() [32]byte { return blobSHA256(p.Content, p.ContentBlob) }

// OpenContent opens the logical Content field at byte zero. The caller must close it.
func (p Part) OpenContent() (io.ReadCloser, error) {
	return openRawBlob(p.Content, p.ContentBlob)
}

func (p Part) checkBlobs() (string, error) {
	if p.TextBlob == nil && p.ContentBlob == nil {
		return "", nil
	}
	if err := checkBlob(p.TextBlob, p.Text != "", p.Kind == PartText || p.Kind == PartRefusal || p.Kind == PartToolResult); err != nil {
		return ".Text", err
	}
	if err := checkBlob(p.ContentBlob, p.Content != nil, p.Kind == PartToolResult); err != nil {
		return ".Content", err
	}
	return "", nil
}

func (p *Part) materializeBlobs() error {
	if field, err := p.checkBlobs(); err != nil {
		return fmt.Errorf("read Part%s: %w", field, err)
	}
	if err := loadBlob(&p.Text, &p.TextBlob, "Part.Text"); err != nil {
		return err
	}
	return loadBlob(&p.Content, &p.ContentBlob, "Part.Content")
}

// TextLen returns the number of bytes in the logical Text field.
func (cp ContentPart) TextLen() int64 { return blobLen(cp.Text, cp.TextBlob) }

// TextSHA256 returns the SHA-256 digest of the logical Text field.
func (cp ContentPart) TextSHA256() [32]byte { return blobSHA256(cp.Text, cp.TextBlob) }

// OpenText opens the logical Text field at byte zero. The caller must close it.
func (cp ContentPart) OpenText() (io.ReadCloser, error) {
	return openTextBlob(cp.Text, cp.TextBlob)
}

// RefusalLen returns the number of bytes in the logical Refusal field.
func (cp ContentPart) RefusalLen() int64 { return blobLen(cp.Refusal, cp.RefusalBlob) }

// RefusalSHA256 returns the SHA-256 digest of the logical Refusal field.
func (cp ContentPart) RefusalSHA256() [32]byte { return blobSHA256(cp.Refusal, cp.RefusalBlob) }

// OpenRefusal opens the logical Refusal field at byte zero. The caller must close it.
func (cp ContentPart) OpenRefusal() (io.ReadCloser, error) {
	return openTextBlob(cp.Refusal, cp.RefusalBlob)
}

// FileDataLen returns the number of bytes in the logical FileData field.
func (cp ContentPart) FileDataLen() int64 { return blobLen(cp.FileData, cp.FileDataBlob) }

// FileDataSHA256 returns the SHA-256 digest of the logical FileData field.
func (cp ContentPart) FileDataSHA256() [32]byte { return blobSHA256(cp.FileData, cp.FileDataBlob) }

// OpenFileData opens the logical FileData field at byte zero. The caller must close it.
func (cp ContentPart) OpenFileData() (io.ReadCloser, error) {
	return openTextBlob(cp.FileData, cp.FileDataBlob)
}

func (cp ContentPart) checkBlobs() (string, error) {
	if cp.TextBlob == nil && cp.RefusalBlob == nil && cp.FileDataBlob == nil {
		return "", nil
	}
	if err := checkBlob(cp.TextBlob, cp.Text != "", cp.Kind == ContentPartText || cp.Kind == ContentPartToolResult || cp.Kind == ContentPartJSON); err != nil {
		return ".Text", err
	}
	if err := checkBlob(cp.RefusalBlob, cp.Refusal != "", cp.Kind == ContentPartRefusal); err != nil {
		return ".Refusal", err
	}
	if err := checkBlob(cp.FileDataBlob, cp.FileData != "", cp.Kind == ContentPartFileRef); err != nil {
		return ".FileData", err
	}
	return "", nil
}

func (cp *ContentPart) materializeBlobs() error {
	if field, err := cp.checkBlobs(); err != nil {
		return fmt.Errorf("read ContentPart%s: %w", field, err)
	}
	if err := loadBlob(&cp.Text, &cp.TextBlob, "ContentPart.Text"); err != nil {
		return err
	}
	if err := loadBlob(&cp.Refusal, &cp.RefusalBlob, "ContentPart.Refusal"); err != nil {
		return err
	}
	return loadBlob(&cp.FileData, &cp.FileDataBlob, "ContentPart.FileData")
}

// OutputLen returns the number of bytes in the logical Output field.
func (tr ToolResultItem) OutputLen() int64 { return blobLen(tr.Output, tr.OutputBlob) }

// OutputSHA256 returns the SHA-256 digest of the logical Output field.
func (tr ToolResultItem) OutputSHA256() [32]byte { return blobSHA256(tr.Output, tr.OutputBlob) }

// OpenOutput opens the logical Output field at byte zero. The caller must close it.
func (tr ToolResultItem) OpenOutput() (io.ReadCloser, error) {
	return openTextBlob(tr.Output, tr.OutputBlob)
}

// CustomOutputLen returns the number of bytes in the logical CustomOutput field.
func (tr ToolResultItem) CustomOutputLen() int64 {
	return blobLen(tr.CustomOutput, tr.CustomOutputBlob)
}

// CustomOutputSHA256 returns the SHA-256 digest of the logical CustomOutput field.
func (tr ToolResultItem) CustomOutputSHA256() [32]byte {
	return blobSHA256(tr.CustomOutput, tr.CustomOutputBlob)
}

// OpenCustomOutput opens the logical CustomOutput field at byte zero. The caller must close it.
func (tr ToolResultItem) OpenCustomOutput() (io.ReadCloser, error) {
	return openRawBlob(tr.CustomOutput, tr.CustomOutputBlob)
}

func (tr ToolResultItem) checkBlobs() (string, error) {
	if tr.OutputBlob == nil && tr.CustomOutputBlob == nil {
		return "", nil
	}
	if err := checkBlob(tr.OutputBlob, tr.Output != "", true); err != nil {
		return ".Output", err
	}
	if err := checkBlob(tr.CustomOutputBlob, tr.CustomOutput != nil, true); err != nil {
		return ".CustomOutput", err
	}
	return "", nil
}

func (tr *ToolResultItem) materializeBlobs() error {
	if field, err := tr.checkBlobs(); err != nil {
		return fmt.Errorf("read ToolResultItem%s: %w", field, err)
	}
	if err := loadBlob(&tr.Output, &tr.OutputBlob, "ToolResultItem.Output"); err != nil {
		return err
	}
	return loadBlob(&tr.CustomOutput, &tr.CustomOutputBlob, "ToolResultItem.CustomOutput")
}
