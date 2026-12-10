package blobread

import (
	"fmt"
	"log/slog"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// HasLegacyBlobs reports whether messages or instructions contain spilled data.
func HasLegacyBlobs(call aipapi.Call) bool {
	return aipapi.HasContentBlobs(aipapi.Call{Instructions: call.Instructions, Messages: call.Messages})
}

// MaterializeDiag identifies the stage that forced materialization when a
// consumer cannot accept spill-backed content. Log may be nil; Stage is the
// stable pipeline stage id used for the content-free debug diagnostic.
type MaterializeDiag struct {
	Log   *slog.Logger
	Stage string
}

// ForConsumer returns the call in the representation the consumer supports.
// A provider that can outlive the request always gets owned inline bytes.
func ForConsumer(call aipapi.Call, consumer any, mayOutliveCall bool, diag MaterializeDiag) (aipapi.Call, error) {
	if !mayOutliveCall && sdkhooks.AcceptsContentBlobs(consumer) {
		return call, nil
	}
	if !hasBlobs(call) {
		return call, nil
	}
	inline, err := aipapi.MaterializeBlobs(call)
	if err != nil {
		return aipapi.Call{}, fmt.Errorf("materialize canonical input for extension: %w", err)
	}
	reportMaterialization(diag, consumer, call)
	return inline, nil
}

// PrepareConsumer adapts a mutable callback's private view. The returned
// function restores original backing for unchanged logical fields. Invoke it
// only after the callback has finished, before publishing the result.
func PrepareConsumer(call *aipapi.Call, consumer any, mayOutliveCall bool, diag MaterializeDiag) (func(), error) {
	if !mayOutliveCall && sdkhooks.AcceptsContentBlobs(consumer) {
		return func() {}, nil
	}
	if !hasBlobs(*call) {
		return func() {}, nil
	}
	var slots []payloadBacking
	if err := aipapi.WalkBlobSlots(call, func(value aipapi.BlobSlotValue) error {
		slot := payloadBacking{blob: *value.Blob}
		if value.Raw != nil {
			slot.raw = *value.Raw
		} else {
			slot.value = *value.Text
		}
		slots = append(slots, slot)
		return nil
	}); err != nil {
		return nil, err
	}
	ready, err := aipapi.MaterializeBlobs(*call)
	if err != nil {
		return nil, fmt.Errorf("materialize canonical input for extension: %w", err)
	}
	reportMaterialization(diag, consumer, *call)
	// Prefer the original slot, including inline fields. Keep a content index
	// as a fallback for fragments moved by the callback.
	original := make(map[string]*aipapi.ContentBlob)
	i := 0
	record := func(value string) {
		if b := slots[i].blob; b != nil {
			slots[i].value = value
			if value != "" {
				original[value] = b
			}
		}
		i++
	}
	if err := aipapi.WalkBlobSlots(&ready, func(value aipapi.BlobSlotValue) error {
		if value.Raw == nil {
			record(*value.Text)
			return nil
		}
		if slots[i].blob == nil {
			i++
			return nil
		}
		record(string(*value.Raw))
		return nil
	}); err != nil {
		return nil, err
	}
	*call = ready
	return func() {
		i := 0
		next := func() payloadBacking {
			var slot payloadBacking
			if i < len(slots) {
				slot = slots[i]
			}
			i++
			return slot
		}
		_ = aipapi.WalkBlobSlots(call, func(value aipapi.BlobSlotValue) error {
			prior := next()
			if value.Allowed {
				if value.Raw != nil {
					restoreSlot(value.Raw, value.Blob, prior, original)
				} else {
					restoreSlot(value.Text, value.Blob, prior, original)
				}
			}
			return nil
		})
	}, nil
}

// reportMaterialization emits one content-free debug line for an observable
// degradation. The log carries only the stage, consumer id, and exact spilled
// byte count; it never opens a blob or includes payload text.
func reportMaterialization(diag MaterializeDiag, consumer any, call aipapi.Call) {
	if diag.Log == nil {
		return
	}
	attrs := []any{slog.String("stage", diag.Stage), slog.Int64("bytes", spilledBytes(call))}
	if identified, ok := consumer.(interface{ ID() string }); ok {
		if id := identified.ID(); id != "" {
			attrs = append(attrs, slog.String("consumer", id))
		}
	}
	diag.Log.Debug("canonical content materialized for extension", attrs...)
}

// spilledBytes sums the declared lengths of every blob handle without opening
// a source. Saturating addition keeps hostile metadata from wrapping.
func spilledBytes(call aipapi.Call) int64 {
	var total int64
	_ = aipapi.WalkBlobSlots(&call, func(value aipapi.BlobSlotValue) error {
		if blob := *value.Blob; blob != nil {
			total = aipapi.SaturatingAddInt64(total, blob.Len())
		}
		return nil
	})
	return total
}

type payloadBacking struct {
	value string
	raw   jsoncodec.RawMessage
	blob  *aipapi.ContentBlob
}

func restoreSlot[T ~string | ~[]byte](p *T, b **aipapi.ContentBlob, slot payloadBacking, original map[string]*aipapi.ContentBlob) {
	if *b != nil {
		return
	}
	prior := slot.blob
	matches := string(*p) == slot.value
	if slot.raw != nil {
		matches = string(*p) == string(slot.raw)
	}
	if !matches {
		prior = original[string(*p)]
	}
	if prior != nil {
		var empty T
		*p, *b = empty, prior
	}
}

func hasBlobs(call aipapi.Call) bool {
	return aipapi.HasContentBlobs(call)
}

// MaterializeLegacyCall gives an inline-only consumer materialized legacy
// messages and instructions without touching ordered items.
func MaterializeLegacyCall(call aipapi.Call) (aipapi.Call, error) {
	if HasLegacyBlobs(call) {
		inline, err := aipapi.MaterializeBlobs(aipapi.Call{Instructions: call.Instructions, Messages: call.Messages})
		if err != nil {
			return aipapi.Call{}, err
		}
		call.Instructions, call.Messages = inline.Instructions, inline.Messages
	}
	return call, nil
}
