package canonicaljson

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// Typed streaming writers for the common Message/Item shapes. These mirror
// the reflect-driven identity encoders field-for-field (same member names,
// order, omitempty rules, blob intercepts and error behaviour on the
// metering=false path used by WriteMessageJSON/WriteItemJSON); anything
// outside the proven shapes falls back to the reflect writer, which remains
// authoritative for every other caller (SumCall and friends). The typed path
// is retained over a pooled scratch reflect.Value because it measured ~35%
// less CPU at equal (zero) allocations; TestTypedWriterStructShapes trips
// whenever any mirrored struct gains, loses, or renames a field.

func messageTypedEligible(msg aipapi.Message) bool {
	for _, part := range msg.Parts {
		if !partTypedEligible(part) {
			return false
		}
	}
	return true
}

func partTypedEligible(p aipapi.Part) bool {
	if p.Reasoning != nil || p.ContentBlob != nil {
		return false
	}
	if p.TextBlob != nil && (p.Text != "" || !aipapi.PartTextBlobAllowed(p.Kind)) {
		return false
	}
	return true
}

func itemTypedEligible(item aipapi.Item) bool {
	if item.Reference != nil || item.ToolCall != nil || item.ToolResult != nil ||
		item.Reasoning != nil || item.Compaction != nil || item.Extension != nil ||
		item.MessageEnvelope != nil {
		return false
	}
	for _, part := range item.Content {
		if !contentPartTypedEligible(part) {
			return false
		}
	}
	return true
}

func contentPartTypedEligible(cp aipapi.ContentPart) bool {
	if cp.Reasoning != nil || cp.Annotation != nil || cp.Extension != nil {
		return false
	}
	if cp.TextBlob != nil && (cp.Text != "" || !aipapi.ContentPartTextBlobAllowed(cp.Kind)) {
		return false
	}
	if cp.RefusalBlob != nil && (cp.Refusal != "" || cp.Kind != aipapi.ContentPartRefusal) {
		return false
	}
	if cp.FileDataBlob != nil && (cp.FileData != "" || cp.Kind != aipapi.ContentPartFileRef) {
		return false
	}
	return true
}

func writeMessageTyped(w *identityJSON, msg aipapi.Message) bool {
	w.byte('{')
	first := true
	w.member(`"Role":`, &first)
	w.quoted(string(msg.Role))
	w.member(`"Parts":`, &first)
	if msg.Parts == nil {
		w.literal("null")
	} else {
		w.byte('[')
		for i := range msg.Parts {
			if i != 0 {
				w.byte(',')
			}
			if !writePartTyped(w, msg.Parts[i]) {
				return false
			}
		}
		w.byte(']')
	}
	if msg.Name != nil {
		w.member(`"Name":`, &first)
		w.quoted(*msg.Name)
	}
	w.byte('}')
	return true
}

func writePartTyped(w *identityJSON, p aipapi.Part) bool {
	w.byte('{')
	first := true
	w.member(`"Kind":`, &first)
	w.quoted(string(p.Kind))
	if p.TextBlob != nil {
		w.member(`"Text":`, &first)
		if !w.blob(p.TextBlob, identityText, true) {
			return false
		}
	} else {
		w.member(`"Text":`, &first)
		w.quoted(p.Text)
	}
	if p.ChatRefusalContent != "" {
		w.member(`"ChatRefusalContent":`, &first)
		w.quoted(string(p.ChatRefusalContent))
	}
	textField(w, &first, `"ImageRef":`, p.ImageRef)
	textField(w, &first, `"ImageMIME":`, p.ImageMIME)
	textField(w, &first, `"FileRef":`, p.FileRef)
	textField(w, &first, `"FileMIME":`, p.FileMIME)
	textField(w, &first, `"FileName":`, p.FileName)
	textField(w, &first, `"ToolCallID":`, p.ToolCallID)
	textField(w, &first, `"ToolName":`, p.ToolName)
	w.member(`"Content":`, &first)
	if !w.raw([]byte(p.Content)) {
		return false
	}
	w.member(`"Reasoning":`, &first)
	w.literal("null")
	if p.CustomTool {
		w.member(`"CustomTool":`, &first)
		w.literal("true")
	}
	if p.ProviderToolItemID != "" {
		w.member(`"ProviderToolItemID":`, &first)
		w.quoted(p.ProviderToolItemID)
	}
	w.byte('}')
	return true
}

func writeItemTyped(w *identityJSON, item aipapi.Item) bool {
	w.byte('{')
	first := true
	w.member(`"kind":`, &first)
	w.quoted(string(item.Kind))
	if item.ID != "" {
		w.member(`"id":`, &first)
		w.quoted(item.ID)
	}
	if item.Status != "" {
		w.member(`"status":`, &first)
		w.quoted(string(item.Status))
	}
	if item.Role != "" {
		w.member(`"role":`, &first)
		w.quoted(string(item.Role))
	}
	if item.Phase != "" {
		w.member(`"phase":`, &first)
		w.quoted(string(item.Phase))
	}
	if len(item.Content) > 0 {
		w.member(`"content":`, &first)
		w.byte('[')
		for i := range item.Content {
			if i != 0 {
				w.byte(',')
			}
			if !writeContentPartTyped(w, item.Content[i]) {
				return false
			}
		}
		w.byte(']')
	}
	w.byte('}')
	return true
}

func writeContentPartTyped(w *identityJSON, cp aipapi.ContentPart) bool {
	w.byte('{')
	first := true
	w.member(`"kind":`, &first)
	w.quoted(string(cp.Kind))
	if !blobTextField(w, &first, `"text":`, cp.Text, cp.TextBlob) {
		return false
	}
	if cp.ImageRef != "" {
		textField(w, &first, `"image_ref":`, cp.ImageRef)
	}
	if cp.ImageMIME != "" {
		textField(w, &first, `"image_mime":`, cp.ImageMIME)
	}
	if cp.FileRef != "" {
		textField(w, &first, `"file_ref":`, cp.FileRef)
	}
	if !blobTextField(w, &first, `"file_data":`, cp.FileData, cp.FileDataBlob) {
		return false
	}
	if cp.FileMIME != "" {
		textField(w, &first, `"file_mime":`, cp.FileMIME)
	}
	if cp.FileName != "" {
		textField(w, &first, `"file_name":`, cp.FileName)
	}
	if cp.VideoRef != "" {
		textField(w, &first, `"video_ref":`, cp.VideoRef)
	}
	if cp.VideoMIME != "" {
		textField(w, &first, `"video_mime":`, cp.VideoMIME)
	}
	if !blobTextField(w, &first, `"refusal":`, cp.Refusal, cp.RefusalBlob) {
		return false
	}
	if cp.ChatRefusalContent != "" {
		w.member(`"chat_refusal_content":`, &first)
		w.quoted(string(cp.ChatRefusalContent))
	}
	if cp.Summary != "" {
		textField(w, &first, `"summary":`, cp.Summary)
	}
	if cp.AssistantRef != "" {
		textField(w, &first, `"assistant_ref":`, cp.AssistantRef)
	}
	w.byte('}')
	return true
}

func textField(w *identityJSON, first *bool, prefix, value string) {
	w.member(prefix, first)
	w.quoted(value)
}

// blobTextField mirrors the reflect blob intercept for an omitempty string
// field: a zero-length blob is still read (and can fail) but emits no member.
func blobTextField(w *identityJSON, first *bool, prefix, inline string, blob *aipapi.ContentBlob) bool {
	if blob == nil {
		if inline != "" {
			textField(w, first, prefix, inline)
		}
		return true
	}
	if blob.Len() == 0 {
		return w.blob(blob, identityText, false)
	}
	w.member(prefix, first)
	return w.blob(blob, identityText, true)
}
