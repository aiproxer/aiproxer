package canonicaljson

import (
	"encoding"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var (
	writeCallIdentity    = identityEncoderFor(reflect.TypeFor[aipapi.Call]())
	writeMessageIdentity = identityEncoderFor(reflect.TypeFor[aipapi.Message]())
	writeItemIdentity    = identityEncoderFor(reflect.TypeFor[aipapi.Item]())
)

type identityEncoder func(*identityJSON, reflect.Value) bool

type identityField struct {
	prefix              string
	index               int
	omitEmpty, omitZero bool
	write               identityEncoder
	blob                int
	blobKind            identityBlobKind
	allowsBlob          func(reflect.Value) bool
}

// Only the Call schema is compiled here. Field order, omission and names are
// taken from its declaration, not from a second wire struct that could drift.
func identityEncoderFor(t reflect.Type) identityEncoder {
	if t == reflect.TypeFor[json.RawMessage]() {
		return func(w *identityJSON, v reflect.Value) bool { return w.raw(v.Bytes()) }
	}
	checkIdentityMarshaler(t)
	switch t.Kind() {
	case reflect.Struct:
		return identityStruct(t)
	case reflect.Slice:
		if t.Elem().Kind() != reflect.Uint8 {
			return identitySlice(identityEncoderFor(t.Elem()))
		}
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			return identityMap(identityEncoderFor(t.Elem()))
		}
	case reflect.Pointer:
		write := identityEncoderFor(t.Elem())
		return func(w *identityJSON, v reflect.Value) bool {
			if v.IsNil() {
				w.literal("null")
				return true
			}
			return write(w, v.Elem())
		}
	case reflect.String:
		return func(w *identityJSON, v reflect.Value) bool {
			w.quoted(v.String())
			return true
		}
	case reflect.Bool:
		return func(w *identityJSON, v reflect.Value) bool {
			w.literal(strconv.FormatBool(v.Bool()))
			return true
		}
	case reflect.Int, reflect.Int64:
		return func(w *identityJSON, v reflect.Value) bool {
			var buf [24]byte
			writeJSONSpan(w, strconv.AppendInt(buf[:0], v.Int(), 10))
			return true
		}
	case reflect.Float64:
		return identityFloat
	}
	panic("unsupported canonical identity type: " + t.String())
}

func identityFloat(w *identityJSON, v reflect.Value) bool {
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	// Match encoding/json's fixed/scientific cutoffs and unpadded exponent.
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	var buf [32]byte
	b := strconv.AppendFloat(buf[:0], f, format, -1, 64)
	if n := len(b); format == 'e' && n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
		b[n-2] = b[n-1]
		b = b[:n-1]
	}
	writeJSONSpan(w, b)
	return true
}

func checkIdentityMarshaler(t reflect.Type) {
	if t.Kind() != reflect.Pointer {
		p := reflect.PointerTo(t)
		if p.Implements(reflect.TypeFor[json.Marshaler]()) || p.Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
			panic("unsupported canonical identity marshaler: " + t.String())
		}
	}
}

func identityStruct(t reflect.Type) identityEncoder {
	fields := make([]identityField, 0, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "-" || f.Type == reflect.TypeFor[*aipapi.ContentBlob]() {
			continue
		}
		if f.Anonymous {
			panic("unsupported embedded canonical identity field: " + f.Name)
		}
		if name == "" {
			name = f.Name
		}
		prefix, err := json.Marshal(name)
		if err != nil {
			panic(err)
		}
		write := identityEncoderFor(f.Type)
		if t == reflect.TypeFor[aipapi.Call]() && f.Name == "ID" {
			write = func(w *identityJSON, _ reflect.Value) bool { w.literal(`""`); return true }
		}
		blobIndex, allowsBlob := identityBlobSlot(t, f.Name)
		field := identityField{prefix: string(prefix) + ":", index: i, write: write, blob: blobIndex, allowsBlob: allowsBlob}
		switch {
		case t == reflect.TypeFor[aipapi.ToolResultItem]() && f.Name == "CustomOutput":
			field.blobKind = identityCustomOutput
		case allowsBlob != nil && f.Type.Kind() == reflect.Slice:
			field.blobKind = identityRaw
		}
		for opt := range strings.SplitSeq(options, ",") {
			switch opt {
			case "omitempty":
				field.omitEmpty = true
			case "omitzero":
				field.omitZero = true
			case "":
			default:
				panic("unsupported canonical identity tag option: " + opt)
			}
		}
		fields = append(fields, field)
	}
	return func(w *identityJSON, v reflect.Value) bool {
		w.byte('{')
		first := true
		for _, f := range fields {
			if !f.encode(w, v, &first) {
				return false
			}
		}
		w.byte('}')
		return true
	}
}

func (f identityField) encode(w *identityJSON, parent reflect.Value, first *bool) bool {
	v := parent.Field(f.index)
	if f.allowsBlob != nil {
		if b, _ := reflect.TypeAssert[*aipapi.ContentBlob](parent.Field(f.blob)); b != nil {
			if !v.IsZero() || !f.allowsBlob(parent) {
				w.err = aipapi.ErrInvalidContentBlob
				return false
			}
			if f.omitEmpty && b.Len() == 0 {
				// Task 1.1 reads even an empty blob before applying omitempty.
				return w.blob(b, f.blobKind, false)
			}
			w.member(f.prefix, first)
			return w.blob(b, f.blobKind, true)
		}
	}
	if (f.omitEmpty && isEmptyIdentityValue(v)) || (f.omitZero && v.IsZero()) {
		return true
	}
	w.member(f.prefix, first)
	if w.metering && f.allowsBlob != nil && f.blobKind == identityText {
		if w.validate {
			return true
		}
		text := v.String()
		w.meteringTextLeaf(int64(len(text)), blobread.DigestText(text))
		return true
	}
	if w.metering && f.blobKind == identityCustomOutput {
		var raw rawIdentity
		return raw.writeCustomOutput(w, v.Bytes()) && raw.finish()
	}
	return f.write(w, v)
}

func (w *identityJSON) member(prefix string, first *bool) {
	if !*first {
		w.byte(',')
	}
	*first = false
	w.literal(prefix)
}

func isEmptyIdentityValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Struct:
		return false
	default:
		return v.IsZero()
	}
}

func identityBlobSlot(t reflect.Type, field string) (int, func(reflect.Value) bool) {
	var allowed func(string) bool
	switch t {
	case reflect.TypeFor[aipapi.Part]():
		switch field {
		case "Text":
			allowed = func(k string) bool { return aipapi.PartTextBlobAllowed(aipapi.PartKind(k)) }
		case "Content":
			allowed = func(k string) bool { return aipapi.PartContentBlobAllowed(aipapi.PartKind(k)) }
		}
	case reflect.TypeFor[aipapi.ContentPart]():
		switch field {
		case "Text":
			allowed = func(k string) bool { return aipapi.ContentPartTextBlobAllowed(aipapi.ContentPartKind(k)) }
		case "Refusal":
			allowed = func(k string) bool { return aipapi.ContentPartKind(k) == aipapi.ContentPartRefusal }
		case "FileData":
			allowed = func(k string) bool { return aipapi.ContentPartKind(k) == aipapi.ContentPartFileRef }
		}
	}
	if allowed == nil {
		if t == reflect.TypeFor[aipapi.ToolResultItem]() && (field == "Output" || field == "CustomOutput") {
			return blobSlotIndex(t, field), func(reflect.Value) bool { return true }
		}
		return 0, nil
	}
	kind, ok := t.FieldByName("Kind")
	if !ok || kind.Type.Kind() != reflect.String {
		panic("invalid identity blob kind field: " + t.String())
	}
	return blobSlotIndex(t, field), func(parent reflect.Value) bool { return allowed(parent.Field(kind.Index[0]).String()) }
}

func blobSlotIndex(t reflect.Type, field string) int {
	f, ok := t.FieldByName(field + "Blob")
	if !ok || f.Type != reflect.TypeFor[*aipapi.ContentBlob]() {
		panic("invalid identity blob slot: " + field)
	}
	return f.Index[0]
}

func identitySlice(write identityEncoder) identityEncoder {
	return func(w *identityJSON, v reflect.Value) bool {
		if v.IsNil() {
			w.literal("null")
			return true
		}
		w.byte('[')
		for i := range v.Len() {
			if i != 0 {
				w.byte(',')
			}
			if !write(w, v.Index(i)) {
				return false
			}
		}
		w.byte(']')
		return true
	}
}

func identityMap(write identityEncoder) identityEncoder {
	return func(w *identityJSON, v reflect.Value) bool {
		if v.IsNil() {
			w.literal("null")
			return true
		}
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		w.byte('{')
		for i, key := range keys {
			if i != 0 {
				w.byte(',')
			}
			w.quoted(key.String())
			w.byte(':')
			if !write(w, v.MapIndex(key)) {
				return false
			}
		}
		w.byte('}')
		return true
	}
}
