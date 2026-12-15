package conversationprojection

import (
	"fmt"
	"io"
	"math"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Direct zero-copy validation for the unhashed (empty-view) trajectory. Each
// function returns exactly the error AtomOfItem/AtomOfMessage followed by
// validateAtom would report for the same element, in the same order:
// variant-field and role checks, empty-content check, then every part's
// normalization (JSON canonicalization) errors, then blob read errors.
// Plain inline parts need no normalized copy: line-ending normalization
// cannot fail and its result is never read on this path.

func validateItemDirect(item aipapi.Item) error {
	if item.Reference != nil || item.ToolCall != nil || item.ToolResult != nil ||
		item.Reasoning != nil || item.Compaction != nil || item.Extension != nil {
		return fmt.Errorf("%w: message item contains non-message variant fields", ErrNonMessageItem)
	}
	if err := validateRoleDirect(item.Role); err != nil {
		return err
	}
	if len(item.Content) == 0 {
		return ErrEmptyMessage
	}
	for _, cp := range item.Content {
		if err := validateContentPartJSON(cp); err != nil {
			return err
		}
	}
	for _, cp := range item.Content {
		if err := validateContentPartBlob(cp); err != nil {
			return err
		}
	}
	return nil
}

func validateMessageDirect(msg aipapi.Message) error {
	if err := validateRoleDirect(msg.Role); err != nil {
		return err
	}
	if len(msg.Parts) == 0 {
		return ErrEmptyMessage
	}
	for _, p := range msg.Parts {
		if err := validatePartJSON(p); err != nil {
			return err
		}
	}
	for _, p := range msg.Parts {
		var blob *aipapi.ContentBlob
		switch p.Kind {
		case aipapi.PartText, aipapi.PartRefusal, aipapi.PartToolResult:
			blob = p.TextBlob
		}
		if err := validateBlobPart(blob, false, false); err != nil {
			return err
		}
	}
	return nil
}

func validateRoleDirect(role aipapi.Role) error {
	_, err := trimmedValidatedRole(role)
	return err
}

func validateContentPartJSON(cp aipapi.ContentPart) error {
	switch cp.Kind {
	case aipapi.ContentPartText, aipapi.ContentPartFileRef, aipapi.ContentPartVideoRef,
		aipapi.ContentPartRefusal, aipapi.ContentPartSummary, aipapi.ContentPartAssistantRef,
		aipapi.ContentPartToolResult:
		return nil
	case aipapi.ContentPartImageRef, aipapi.ContentPartAnnotation:
		return validateAnnotationJSON(cp.Annotation)
	case aipapi.ContentPartReasoning:
		return validateReasoningJSON(cp.Reasoning)
	case aipapi.ContentPartJSON:
		text := cp.Text
		if cp.TextBlob != nil {
			text = ""
		}
		if _, err := CanonicalJSON([]byte(text)); err != nil {
			return err
		}
		return validateAnnotationJSON(cp.Annotation)
	case aipapi.ContentPartExtension:
		if cp.Extension == nil {
			return nil
		}
		if len(cp.Extension.Data) > 0 {
			_, err := CanonicalJSON(cp.Extension.Data)
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported content part kind: %q", cp.Kind)
	}
}

func validatePartJSON(p aipapi.Part) error {
	switch p.Kind {
	case aipapi.PartText, aipapi.PartRefusal, aipapi.PartFileRef, aipapi.PartToolResult:
		return nil
	case aipapi.PartImageRef:
		if len(p.Content) > 0 {
			_, err := CanonicalJSON(p.Content)
			return err
		}
		return nil
	case aipapi.PartJSON:
		_, err := CanonicalJSON(p.Content)
		return err
	case aipapi.PartReasoning:
		return validateReasoningJSON(p.Reasoning)
	default:
		return fmt.Errorf("unsupported part kind: %q", p.Kind)
	}
}

func validateAnnotationJSON(ap *aipapi.AnnotationPart) error {
	if ap == nil || len(ap.Data) == 0 {
		return nil
	}
	_, err := CanonicalJSON(ap.Data)
	return err
}

func validateReasoningJSON(rp *aipapi.ReasoningPart) error {
	if rp == nil {
		return nil
	}
	for _, raw := range [4][]byte{rp.Opaque, rp.Summary, rp.Content, rp.EncryptedContent} {
		if len(raw) == 0 {
			continue
		}
		if _, err := CanonicalJSON(raw); err != nil {
			return err
		}
	}
	return nil
}

func validateContentPartBlob(cp aipapi.ContentPart) error {
	var blob *aipapi.ContentBlob
	isJSON := false
	isFileRef := false
	switch cp.Kind {
	case aipapi.ContentPartText, aipapi.ContentPartToolResult:
		blob = cp.TextBlob
	case aipapi.ContentPartJSON:
		blob, isJSON = cp.TextBlob, true
	case aipapi.ContentPartRefusal:
		blob = cp.RefusalBlob
	case aipapi.ContentPartFileRef:
		blob, isFileRef = cp.FileDataBlob, true
	}
	return validateBlobPart(blob, isJSON, isFileRef)
}

func validateBlobPart(blob *aipapi.ContentBlob, isJSON, isFileRef bool) error {
	if blob == nil {
		return nil
	}
	if blob.Len() == 0 {
		return canonicaljson.WriteNormalizedBlobString(io.Discard, blob)
	}
	if blob.Len() > int64(math.MaxInt) {
		return blobread.ErrLimit
	}
	switch {
	case isJSON:
		return canonicaljson.WithSortedJSONBlob(blob, func(write func(io.Writer, bool) error) error {
			if err := write(io.Discard, true); err != nil {
				return err
			}
			return write(io.Discard, false)
		})
	case isFileRef:
		return canonicaljson.WriteBlobString(io.Discard, blob)
	default:
		return canonicaljson.WriteNormalizedBlobString(io.Discard, blob)
	}
}
