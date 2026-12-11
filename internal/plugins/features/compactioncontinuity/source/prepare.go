package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Prepare walks a canonical call without mutating it or making external
// calls. User decision text has highest priority, followed by relevant
// assistant planning and recognized structured carriers. Ordinary tools,
// media, reasoning, logs and dumps are omitted.
func Prepare(ctx context.Context, in Input) (Prepared, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	cfg := in.Config.normalized()
	items := aipapi.NormalizedItems(aipapi.Call{Instructions: in.Call.Instructions, Items: in.Call.Items})
	previous := in.Previous
	if isZeroWatermark(previous) {
		previous = in.Existing.HighWatermark
	}

	start := 0
	var existing []Entry
	var digest string
	prefixHash := sha256.New()
	var verifiedPrefix []aipapi.Item
	var pendingCollect []DerivedWatermarkItem
	resumed := false
	prefixLen := previous.ItemCount
	canVerifyPrefix := prefixLen == len(items) || (prefixLen > 0 && prefixLen < len(items))
	if len(in.Existing.Entries) > 0 && canVerifyPrefix && previous.Digest != "" {
		if in.WatermarkMemo != nil {
			if h, collected, ok := resumeWatermarkMemo(in.WatermarkMemo, items[:prefixLen], previous.Digest); ok {
				prefixHash = h
				pendingCollect = collected
				resumed = true
			}
		}
		if !resumed {
			if in.WatermarkMemo != nil && in.WatermarkMemo.collect {
				in.WatermarkMemo.resetItems()
				if err := appendItemsDigestCollect(prefixHash, items[:prefixLen], 0, in.WatermarkMemo); err != nil {
					return Prepared{}, err
				}
			} else if err := appendItemsDigest(prefixHash, items[:prefixLen]); err != nil {
				return Prepared{}, err
			}
		}
		prefix := hex.EncodeToString(prefixHash.Sum(nil))
		if prefix != previous.Digest {
			restored, restoredHash, err := restoredWatermarkPrefix(in.Call, previous)
			if err != nil {
				return Prepared{}, err
			}
			if restored != nil {
				items, prefixHash, prefix = restored, restoredHash, previous.Digest
			}
		}
		if prefix == previous.Digest {
			start = prefixLen
			existing = cloneEntries(in.Existing.Entries)
			if start == len(items) {
				digest = prefix
				if resumed && in.WatermarkMemo != nil && in.WatermarkMemo.collect {
					in.WatermarkMemo.resetItems()
					for i, item := range pendingCollect {
						in.WatermarkMemo.recordItem(i, item)
					}
				}
			} else {
				verifiedPrefix = aipapi.CloneCall(aipapi.Call{Items: items[:start]}).Items
			}
		}
	}

	newEntries := make([]Entry, 0)
	for i := start; i < len(items); i++ {
		item := items[i]
		if err := checkItemSpillLimits(item); err != nil {
			return Prepared{}, err
		}
		entry, ok, err := prepareItem(ctx, item, i, in, cfg)
		if err != nil {
			return Prepared{}, err
		}
		if ok {
			entry.Text = strings.Clone(entry.Text)
			if entry.Carrier != nil {
				entry.Carrier.Type = strings.Clone(entry.Carrier.Type)
				entry.Carrier.Payload = strings.Clone(entry.Carrier.Payload)
			}
			entry.New = true
			newEntries = append(newEntries, entry)
		}
	}
	all := append(existing, newEntries...)
	all = boundEntries(all, cfg)

	if digest == "" {
		// Sum leaves the verified SHA-256 state intact. Suffix callbacks can
		// also mutate shared prefix backing data, so continue only if it is
		// still identical to the snapshot.
		if start > 0 && blobread.EqualItems(verifiedPrefix, items[:start]) {
			if resumed && in.WatermarkMemo != nil && in.WatermarkMemo.collect {
				in.WatermarkMemo.resetItems()
				for i, item := range pendingCollect {
					in.WatermarkMemo.recordItem(i, item)
				}
			}
			if err := appendItemsDigestCollect(prefixHash, items[start:], start, in.WatermarkMemo); err != nil {
				return Prepared{}, err
			}
			digest = hex.EncodeToString(prefixHash.Sum(nil))
		} else if in.WatermarkMemo != nil && in.WatermarkMemo.collect {
			in.WatermarkMemo.resetItems()
			h := sha256.New()
			if err := appendItemsDigestCollect(h, items, 0, in.WatermarkMemo); err != nil {
				return Prepared{}, err
			}
			digest = hex.EncodeToString(h.Sum(nil))
		} else {
			var err error
			digest, err = digestItems(items)
			if err != nil {
				return Prepared{}, err
			}
		}
	}
	w := HighWatermark{ItemCount: len(items), Digest: digest}
	for i := range all {
		all[i].New = all[i].New && all[i].ItemIndex >= start
	}
	envelope := Envelope{Version: EnvelopeVersion, HighWatermark: w, Entries: all}
	envelope.Bytes = entriesPayloadBytes(all)

	// Keep NewEntries aligned with the bounded envelope. Entries removed by
	// count/byte limits must never trigger a semantic call.
	kept := make(map[string]struct{}, len(all))
	for _, e := range all {
		kept[entryKey(e)] = struct{}{}
	}
	filteredNew := newEntries[:0]
	for _, e := range newEntries {
		if _, ok := kept[entryKey(e)]; ok {
			filteredNew = append(filteredNew, e)
		}
	}
	newEntries = filteredNew
	decision := EvaluateEligibility(EligibilityInput{Entries: newEntries, OnlyNew: true})
	return Prepared{Envelope: envelope, NewEntries: cloneEntries(newEntries), HighWatermark: w, Candidate: decision.Eligible}, nil
}

func prepareItem(ctx context.Context, item aipapi.Item, index int, in Input, cfg Config) (Entry, bool, error) {
	if in.Recognizer != nil {
		if carrier, ok := in.Recognizer.Recognize(item); ok {
			carrier.Type = strings.TrimSpace(carrier.Type)
			carrier.Payload = strings.TrimSpace(carrier.Payload)
			if carrier.Type != "" && carrier.Version > 0 && carrier.Payload != "" && len(carrier.Payload) <= cfg.MaxCarrierBytes && jsoncodec.Valid([]byte(carrier.Payload)) {
				payload, ok := redact(ctx, in.Redactor, carrier.Payload)
				if !ok || !jsoncodec.Valid([]byte(payload)) {
					return Entry{}, false, nil
				}
				return Entry{Kind: EntryStructuredCarrier, ItemID: item.ID, ItemIndex: index, Role: item.Role, Carrier: &StructuredCarrier{Type: carrier.Type, Version: carrier.Version, Payload: payload}, priority: 2}, true, nil
			}
		}
	}

	if item.Kind == aipapi.ItemKindToolResult {
		if item.ToolResult == nil || item.ToolResult.OutputLen() > int64(cfg.MaxUntrustedToolBytes) {
			return Entry{}, false, nil
		}
		output, err := sourceText(item.ToolResult.Output, item.ToolResult.OutputBlob, cfg.MaxUntrustedToolBytes)
		if err != nil {
			return Entry{}, false, err
		}
		if !toolOutputRelevant(output) {
			return Entry{}, false, nil
		}
		text, ok := redact(ctx, in.Redactor, strings.TrimSpace(output))
		if !ok {
			return Entry{}, false, nil
		}
		text = boundUntrusted(text, cfg.MaxUntrustedToolBytes)
		if text == "" {
			return Entry{}, false, nil
		}
		return Entry{Kind: EntryUntrustedTool, ItemID: item.ID, ItemIndex: index, Role: aipapi.RoleTool, Text: UntrustedOpen + text + UntrustedClose, Untrusted: true, priority: 3}, true, nil
	}
	if item.Kind != aipapi.ItemKindMessage || (item.Role != aipapi.RoleUser && item.Role != aipapi.RoleAssistant) {
		return Entry{}, false, nil
	}

	if prefix, decision, large, err := prepareSpilledMessage(ctx, item, in.Redactor, cfg.MaxEntryBytes); large || err != nil {
		if err != nil || prefix == "" {
			return Entry{}, false, err
		}
		return messageEntry(item, index, prefix, decision), true, nil
	}

	var texts []string
	for _, cp := range item.Content {
		text, blob, selected := messageSourcePart(item.Role, cp)
		if !selected {
			continue
		}
		text, err := sourceText(text, blob, aipapi.MaxPartTextBytes)
		if err != nil {
			return Entry{}, false, err
		}
		texts = append(texts, text)
	}
	text := normalizeText(strings.Join(texts, "\n"))
	if text == "" || likelyDump(text) {
		return Entry{}, false, nil
	}
	switch item.Role {
	case aipapi.RoleUser:
		text, ok := redact(ctx, in.Redactor, text)
		if !ok {
			return Entry{}, false, nil
		}
		decision := explicitDecision(text)
		text = truncateUTF8(normalizeText(text), cfg.MaxEntryBytes)
		if text == "" {
			return Entry{}, false, nil
		}
		return messageEntry(item, index, text, decision), true, nil
	case aipapi.RoleAssistant:
		planning := planningSignal(text)
		if !planning || len([]byte(text)) < 12 {
			return Entry{}, false, nil
		}
		text, ok := redact(ctx, in.Redactor, text)
		if !ok {
			return Entry{}, false, nil
		}
		text = truncateUTF8(normalizeText(text), cfg.MaxEntryBytes)
		return messageEntry(item, index, text, false), text != "", nil
	default:
		return Entry{}, false, nil
	}
}

func messageEntry(item aipapi.Item, index int, text string, decision bool) Entry {
	entry := Entry{ItemID: item.ID, ItemIndex: index, Role: item.Role, Text: text, priority: 1}
	switch {
	case item.Role == aipapi.RoleAssistant:
		entry.Kind, entry.PlanningRelevant = EntryAssistantPlan, true
	case decision:
		entry.Kind, entry.DecisionRelevant, entry.priority = EntryUserDecision, true, 0
	default:
		entry.Kind = EntryUserText
	}
	return entry
}

func messageSourcePart(role aipapi.Role, part aipapi.ContentPart) (string, *aipapi.ContentBlob, bool) {
	switch part.Kind {
	case aipapi.ContentPartText:
		return part.Text, part.TextBlob, true
	case aipapi.ContentPartRefusal:
		if role == aipapi.RoleUser {
			return part.Refusal, part.RefusalBlob, true
		}
	case aipapi.ContentPartSummary:
		if role == aipapi.RoleAssistant {
			return part.Summary, nil, true
		}
	}
	return "", nil, false
}

func sourceText(inline string, blob *aipapi.ContentBlob, limit int) (string, error) {
	if blob == nil {
		return inline, nil
	}
	return blobread.ReadText(blob, limit)
}

func redact(ctx context.Context, r Redactor, text string) (string, bool) {
	if r == nil {
		if matcher, ok := secretguard.RequestMatcherFromContext(ctx); ok {
			r = MatcherRedactor{Matcher: matcher}
		}
	}
	if r == nil {
		return text, true
	}
	out, err := r.Redact(ctx, text)
	if err != nil {
		return "", false
	}
	return normalizeText(out), true
}

var errSpillItemBudget = errors.New("compaction continuity: item exceeds canonical spill field or part limit")

func checkItemSpillLimits(item aipapi.Item) error {
	spilled, overCap := false, false
	check := func(blob *aipapi.ContentBlob, limit int64) {
		if blob != nil {
			spilled = true
			overCap = overCap || blob.Len() > limit
		}
	}
	checkParts := func(parts []aipapi.ContentPart) {
		overCap = overCap || len(parts) > aipapi.MaxContentPartsPerItem
		for _, part := range parts {
			textLimit := int64(aipapi.MaxPartTextBytes)
			if part.Kind == aipapi.ContentPartJSON {
				textLimit = aipapi.MaxPartJSONBytes
			}
			check(part.TextBlob, textLimit)
			check(part.RefusalBlob, aipapi.MaxPartTextBytes)
			check(part.FileDataBlob, aipapi.MaxFileDataBytes)
		}
	}
	checkParts(item.Content)
	if result := item.ToolResult; result != nil {
		check(result.OutputBlob, aipapi.MaxPartTextBytes)
		check(result.CustomOutputBlob, aipapi.MaxPartJSONBytes)
		checkParts(result.Parts)
	}
	if spilled && overCap {
		return errSpillItemBudget
	}
	return nil
}
