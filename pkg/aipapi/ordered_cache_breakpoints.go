package aipapi

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// OrderedCacheScope names the three Anthropic positions this bounded carrier
// can preserve: tool definitions, top-level system text blocks, and direct
// message text blocks.
type OrderedCacheScope string

const (
	OrderedCacheScopeTool    OrderedCacheScope = "tool"
	OrderedCacheScopeSystem  OrderedCacheScope = "system"
	OrderedCacheScopeMessage OrderedCacheScope = "message"
)

// OrderedCacheAnchor is one client-authored breakpoint. Index and PartIndex are
// structural coordinates in the canonical call; Digest is bounded identity
// evidence for the target content, never the content itself.
type OrderedCacheAnchor struct {
	Scope     OrderedCacheScope `json:"scope"`
	Index     int               `json:"index"`
	PartIndex int               `json:"part"`
	TTL       AutomaticCacheTTL `json:"ttl"`
	Digest    string            `json:"digest"`
}

// OrderedCacheSlot is one provider-eligible breakpoint position in prefix order.
type OrderedCacheSlot struct {
	Scope     OrderedCacheScope
	Index     int
	PartIndex int
}

type orderedCacheData struct {
	Version int                  `json:"version"`
	Anchors []OrderedCacheAnchor `json:"anchors"`
}

const (
	orderedCacheNamespace      = "aip"
	orderedCacheType           = "ordered_cache_breakpoints"
	orderedCacheImplementor    = "anthropic"
	orderedCacheVersion        = 1
	maxOrderedCacheAnchors     = 4
	orderedCacheDigestHexChars = 16
	maxOrderedCacheDataBytes   = 4096
)

func isOrderedCacheBreakpointsExtension(ext SemanticExtension) bool {
	return ext.Namespace == orderedCacheNamespace &&
		ext.Type == orderedCacheType &&
		ext.Implementor == orderedCacheImplementor
}

func orderedCacheDigest(sum [32]byte) string {
	return hex.EncodeToString(sum[:orderedCacheDigestHexChars/2])
}

// NewOrderedCacheAnchor binds a breakpoint to the content that was present at
// decode time. Tool anchors use PartIndex 0; text anchors use the part index
// inside the addressed instruction or message.
func NewOrderedCacheAnchor(scope string, index, part int, ttl AutomaticCacheTTL, content string) (OrderedCacheAnchor, error) {
	s := OrderedCacheScope(scope)
	switch s {
	case OrderedCacheScopeTool:
		part = 0
	case OrderedCacheScopeSystem, OrderedCacheScopeMessage:
		if part < 0 {
			return OrderedCacheAnchor{}, &ValidationError{Field: "OrderedCacheBreakpoints.PartIndex", Message: "negative text part index"}
		}
	default:
		return OrderedCacheAnchor{}, &ValidationError{Field: "OrderedCacheBreakpoints.Scope", Message: "unsupported breakpoint scope"}
	}
	if index < 0 {
		return OrderedCacheAnchor{}, &ValidationError{Field: "OrderedCacheBreakpoints.Index", Message: "negative breakpoint index"}
	}
	if !validAutomaticCacheTTL(ttl) {
		return OrderedCacheAnchor{}, &ValidationError{Field: "OrderedCacheBreakpoints.TTL", Message: "unsupported breakpoint TTL"}
	}
	return OrderedCacheAnchor{
		Scope: s, Index: index, PartIndex: part, TTL: ttl, Digest: orderedCacheDigest(sha256.Sum256([]byte(content))),
	}, nil
}

// MatchesContent reports whether an anchor still identifies the same target
// content after request hooks and projection.
func (a OrderedCacheAnchor) MatchesContent(content string) bool {
	return orderedCacheDigest(sha256.Sum256([]byte(content))) == a.Digest
}

// NewOrderedCacheBreakpoints constructs the one canonical carrier for client
// block breakpoints. It refuses malformed anchors locally, before routing.
func NewOrderedCacheBreakpoints(anchors []OrderedCacheAnchor) (SemanticExtension, error) {
	if len(anchors) == 0 || len(anchors) > maxOrderedCacheAnchors {
		return SemanticExtension{}, &ValidationError{Field: "OrderedCacheBreakpoints.Anchors", Message: "breakpoint count is out of range"}
	}
	for i, a := range anchors {
		if err := validateOrderedAnchor(a); err != nil {
			return SemanticExtension{}, &ValidationError{Field: fmt.Sprintf("OrderedCacheBreakpoints.Anchors[%d]", i), Message: err.Error()}
		}
	}
	data, err := jsoncodec.Marshal(orderedCacheData{Version: orderedCacheVersion, Anchors: anchors})
	if err != nil {
		return SemanticExtension{}, &ValidationError{Field: "OrderedCacheBreakpoints.Data", Message: "cannot encode breakpoints"}
	}
	return SemanticExtension{
		Namespace:   orderedCacheNamespace,
		Type:        orderedCacheType,
		Implementor: orderedCacheImplementor,
		Direction:   SemanticExtensionDirectionRequest,
		Presence:    SemanticExtensionValue,
		Data:        data,
	}, nil
}

func validateOrderedAnchor(a OrderedCacheAnchor) error {
	switch a.Scope {
	case OrderedCacheScopeTool:
		if a.PartIndex != 0 {
			return fmt.Errorf("tool breakpoint must use part index 0")
		}
	case OrderedCacheScopeSystem, OrderedCacheScopeMessage:
	default:
		return fmt.Errorf("unsupported breakpoint scope")
	}
	if a.Index < 0 || a.PartIndex < 0 {
		return fmt.Errorf("negative breakpoint index")
	}
	if !validAutomaticCacheTTL(a.TTL) {
		return fmt.Errorf("unsupported breakpoint TTL")
	}
	if len(a.Digest) != orderedCacheDigestHexChars || strings.Trim(a.Digest, "0123456789abcdef") != "" {
		return fmt.Errorf("breakpoint digest must be bounded lowercase hex")
	}
	return nil
}

// OrderedCacheBreakpoints returns the ordered anchors carried by the call.
// Absent means no matching carrier; a matching but malformed or duplicated
// carrier is reported as a validation error.
func (c Call) OrderedCacheBreakpoints() ([]OrderedCacheAnchor, bool, error) {
	var found *SemanticExtension
	for i := range c.SemanticExtensions {
		ext := &c.SemanticExtensions[i]
		if !isOrderedCacheBreakpointsExtension(*ext) {
			continue
		}
		if found != nil {
			return nil, false, &ValidationError{Field: fmt.Sprintf("SemanticExtensions[%d]", i), Message: "duplicate ordered cache breakpoints carrier"}
		}
		found = ext
	}
	if found == nil {
		return nil, false, nil
	}
	if found.Direction != SemanticExtensionDirectionRequest {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Direction", Message: "ordered cache breakpoints are request-only"}
	}
	if found.Presence != SemanticExtensionValue || len(found.Data) == 0 || len(found.Data) > maxOrderedCacheDataBytes {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Data", Message: "ordered cache breakpoints must carry bounded JSON"}
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(found.Data))
	dec.DisallowUnknownFields()
	var data orderedCacheData
	if err := dec.Decode(&data); err != nil {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Data", Message: "ordered cache breakpoints must carry a bounded JSON object"}
	}
	if dec.Decode(&struct{}{}) == nil {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Data", Message: "ordered cache breakpoints must carry one JSON object"}
	}
	if data.Version != orderedCacheVersion {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Data", Message: "unsupported ordered cache breakpoints version"}
	}
	if len(data.Anchors) == 0 || len(data.Anchors) > maxOrderedCacheAnchors {
		return nil, false, &ValidationError{Field: "SemanticExtensions.Data", Message: "ordered cache breakpoint count is out of range"}
	}
	for i, a := range data.Anchors {
		if err := validateOrderedAnchor(a); err != nil {
			return nil, false, &ValidationError{Field: fmt.Sprintf("SemanticExtensions.Data.anchors[%d]", i), Message: err.Error()}
		}
	}
	return append([]OrderedCacheAnchor(nil), data.Anchors...), true, nil
}

// cacheCoordinateView is the legacy-shaped coordinate space ordered-cache
// anchors name: projected instructions and messages plus tools. It is a
// checked projection result, never a reconstructed Call.
type cacheCoordinateView struct {
	Instructions []Message
	Messages     []Message
	Tools        []ToolDef
}

// orderedCacheSlots returns automatic-cache targets in provider prefix order.
// Explicit anchors are independently restricted to tools and text.
func orderedCacheSlots(c cacheCoordinateView) ([]OrderedCacheSlot, error) {
	var slots []OrderedCacheSlot
	for i := range c.Tools {
		slots = append(slots, OrderedCacheSlot{Scope: OrderedCacheScopeTool, Index: i})
	}
	for _, group := range []struct {
		scope    OrderedCacheScope
		messages []Message
	}{{OrderedCacheScopeSystem, c.Instructions}, {OrderedCacheScopeMessage, c.Messages}} {
		for i, msg := range group.messages {
			for j, part := range msg.Parts {
				eligible := false
				if part.Kind == PartText {
					var err error
					eligible, err = nonblankCacheText(part)
					if err != nil {
						return nil, err
					}
				} else if group.scope == OrderedCacheScopeMessage {
					eligible = part.Kind == PartImageRef || part.Kind == PartFileRef || part.Kind == PartToolResult || part.Kind == PartJSON && msg.Role == RoleAssistant
				}
				if eligible {
					slots = append(slots, OrderedCacheSlot{Scope: group.scope, Index: i, PartIndex: j})
				}
			}
		}
	}
	return slots, nil
}

func nonblankCacheText(part Part) (nonblank bool, err error) {
	if part.TextBlob == nil {
		return strings.TrimSpace(part.Text) != "", nil
	}
	r, err := part.OpenText()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	reader := bufio.NewReader(r)
	var consumed int64
	for {
		ch, size, err := reader.ReadRune()
		consumed += int64(size)
		if consumed > part.TextLen() {
			return false, ErrContentBlobRead
		}
		if err == io.EOF {
			if consumed != part.TextLen() {
				return false, ErrContentBlobRead
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !unicode.IsSpace(ch) {
			return true, nil
		}
	}
}

func sameOrderedSlot(a OrderedCacheAnchor, s OrderedCacheSlot) bool {
	return a.Scope == s.Scope && a.Index == s.Index && a.PartIndex == s.PartIndex
}

func effectiveOrderedTTL(ttl AutomaticCacheTTL) AutomaticCacheTTL {
	if ttl == AutomaticCacheTTL1h {
		return AutomaticCacheTTL1h
	}
	return AutomaticCacheTTL5m
}

// ValidateOrderedCacheBreakpoints checks the carrier's structural references,
// element order, slot cap, TTL order, and final-block interaction with the
// client's top-level directive. It never inspects anchor content digests, which
// are attempt-local identity evidence evaluated separately.
func ValidateOrderedCacheBreakpoints(c Call) error {
	anchors, present, err := c.OrderedCacheBreakpoints()
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	view, err := orderedCacheCoordinateView(c, anchors)
	if err != nil {
		return err
	}
	autoTTL, autoPresent, err := c.AutomaticCacheControl()
	if err != nil {
		return err
	}
	if autoPresent && len(anchors) > maxOrderedCacheAnchors-1 {
		return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "automatic and explicit breakpoints exceed the slot cap"}
	}
	slots, err := orderedCacheSlots(view)
	if err != nil {
		return err
	}
	seen := make(map[OrderedCacheSlot]struct{}, len(anchors))
	ttls := make([]AutomaticCacheTTL, 0, len(anchors)+1)
	lastSlot := -1
	for _, a := range anchors {
		slot := OrderedCacheSlot{Scope: a.Scope, Index: a.Index, PartIndex: a.PartIndex}
		if _, ok := seen[slot]; ok {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "duplicate breakpoint position"}
		}
		if err := validateOrderedAnchorTarget(view, a); err != nil {
			return err
		}
		position := -1
		for i, s := range slots {
			if s == slot {
				position = i
				break
			}
		}
		if position <= lastSlot {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "breakpoints are not in provider order"}
		}
		lastSlot = position
		seen[slot] = struct{}{}
		ttls = append(ttls, effectiveOrderedTTL(a.TTL))
	}
	// A client top-level directive occupies the last cacheable block, so it
	// also participates in provider TTL order. An omitted TTL is a closed
	// default value here, never an absent marker.
	if autoPresent {
		ttls = append(ttls, effectiveOrderedTTL(autoTTL))
	}
	shortSeen := false
	for _, ttl := range ttls {
		if ttl == AutomaticCacheTTL5m {
			shortSeen = true
		} else if shortSeen {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "longer TTL follows a shorter TTL"}
		}
	}
	if autoPresent && len(slots) > 0 {
		last := slots[len(slots)-1]
		for _, a := range anchors {
			if !sameOrderedSlot(a, last) {
				continue
			}
			if effectiveOrderedTTL(a.TTL) != effectiveOrderedTTL(autoTTL) {
				return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "final-block TTL conflicts with automatic cache control"}
			}
		}
	}
	return nil
}

func validateOrderedAnchorTarget(c cacheCoordinateView, a OrderedCacheAnchor) error {
	switch a.Scope {
	case OrderedCacheScopeTool:
		if a.Index >= len(c.Tools) {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "breakpoint tool index is out of range"}
		}
	case OrderedCacheScopeSystem:
		if a.Index >= len(c.Instructions) || a.PartIndex >= len(c.Instructions[a.Index].Parts) || c.Instructions[a.Index].Parts[a.PartIndex].Kind != PartText {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "breakpoint system text position is out of range"}
		}
	case OrderedCacheScopeMessage:
		if a.Index >= len(c.Messages) || a.PartIndex >= len(c.Messages[a.Index].Parts) || c.Messages[a.Index].Parts[a.PartIndex].Kind != PartText {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "breakpoint message text position is out of range"}
		}
	}
	return nil
}

// ResolveOrderedCacheBreakpoints verifies each admitted anchor still names the
// same canonical content. A mismatch is an attempt-local condition: callers
// apply the explicit downgrade or strict-exclusion policy rather than moving
// the marker. Client layout rules are checked at ingress and admission, so a
// post-mutation reindex is never misclassified as a client error here.
func ResolveOrderedCacheBreakpoints(c Call) error {
	anchors, present, err := c.OrderedCacheBreakpoints()
	if err != nil || !present {
		return err
	}
	view, err := orderedCacheCoordinateView(c, anchors)
	if err != nil {
		return err
	}
	for i, a := range anchors {
		digest, err := orderedAnchorTargetDigest(view, a)
		if err != nil || digest != a.Digest {
			return &ValidationError{Field: fmt.Sprintf("SemanticExtensions.Data.anchors[%d]", i), Message: "breakpoint anchor does not match canonical content"}
		}
	}
	return nil
}

func orderedCacheCoordinateView(c Call, anchors []OrderedCacheAnchor) (cacheCoordinateView, error) {
	if !c.HasItemAuthority() {
		return cacheCoordinateView{Instructions: c.Instructions, Tools: c.Tools}, nil
	}
	needsView := false
	for _, a := range anchors {
		needsView = needsView || a.Scope == OrderedCacheScopeMessage ||
			a.Scope == OrderedCacheScopeSystem && a.Index >= len(c.Instructions)
	}
	if needsView {
		for _, item := range c.Items {
			if item.MessageEnvelope == nil {
				return cacheCoordinateView{}, &ValidationError{Field: "Items", Message: "cache coordinates require original message correspondence"}
			}
		}
	} else if _, automatic, err := c.AutomaticCacheControl(); err != nil {
		return cacheCoordinateView{}, err
	} else if !automatic {
		return cacheCoordinateView{Instructions: c.Instructions, Tools: c.Tools}, nil
	}
	requirements := DeriveProtocolRequirements(c)
	target := DefaultLegacyProjectionTarget(nil, ReasoningReplaySupport{})
	// This view resolves source coordinates, not candidate replay permission.
	for _, requirement := range requirements.ReasoningDialects {
		target.ReplaySupport.Dialects = append(target.ReplaySupport.Dialects, ReasoningDialect(requirement.Dialect))
	}
	target.SupportedExtensions = requirements.ExtensionTypes
	view, err := projectItemsToLegacyView(c, target, true, nil)
	if err != nil {
		return cacheCoordinateView{}, err
	}
	return cacheCoordinateView{Instructions: view.Instructions, Messages: view.Messages, Tools: c.Tools}, nil
}

// ResolveOrderedCacheBreakpointsAfterMutation additionally checks ambiguous
// duplicate targets against the original region. Changed duplicate regions
// have no occurrence proof and must follow the caller's downgrade/refusal policy.
func ResolveOrderedCacheBreakpointsAfterMutation(original, current Call) error {
	anchors, present, err := current.OrderedCacheBreakpoints()
	if err != nil || !present {
		return err
	}
	originalView, err := orderedCacheCoordinateView(original, anchors)
	if err != nil {
		return err
	}
	currentView, err := orderedCacheCoordinateView(current, anchors)
	if err != nil {
		return err
	}
	if err := ResolveOrderedCacheBreakpoints(current); err != nil {
		return err
	}
	for _, a := range anchors {
		if a.Scope == OrderedCacheScopeTool {
			if !cacheToolOccurrenceUnchanged(originalView.Tools, currentView.Tools, a) {
				return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "duplicate cache tool occurrence is unproven after mutation"}
			}
			continue
		}
		before, after := originalView.Messages, currentView.Messages
		origin := MessageOriginMessages
		if a.Scope == OrderedCacheScopeSystem {
			before, after, origin = originalView.Instructions, currentView.Instructions, MessageOriginInstructions
		}
		if cacheTargetOccurrences(before, a) < 2 && cacheTargetOccurrences(after, a) < 2 {
			continue
		}
		if !sameCacheRegion(before, after, origin) {
			return &ValidationError{Field: "SemanticExtensions.Data.anchors", Message: "duplicate cache target occurrence is unproven after mutation"}
		}
	}
	return nil
}

func cacheToolOccurrenceUnchanged(before, after []ToolDef, anchor OrderedCacheAnchor) bool {
	duplicates := false
	for _, tools := range [][]ToolDef{before, after} {
		count := 0
		for _, tool := range tools {
			if anchor.MatchesContent(tool.Name) {
				count++
			}
		}
		duplicates = duplicates || count > 1
	}
	return !duplicates || slices.EqualFunc(before, after, sameCacheTool)
}

func sameCacheTool(a, b ToolDef) bool {
	if a.Name != b.Name || a.Description != b.Description || !bytes.Equal(a.Parameters, b.Parameters) {
		return false
	}
	if a.Custom == nil || b.Custom == nil {
		return a.Custom == b.Custom
	}
	return *a.Custom == *b.Custom
}

func cacheTargetOccurrences(messages []Message, anchor OrderedCacheAnchor) int {
	count := 0
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Kind == PartText && orderedCacheDigest(part.TextSHA256()) == anchor.Digest {
				count++
			}
		}
	}
	return count
}

func sameCacheRegion(before, after []Message, origin MessageOrigin) bool {
	if len(before) != len(after) {
		return false
	}
	for i := range before {
		if messageEnvelopeGroupID(before[i], origin) != messageEnvelopeGroupID(after[i], origin) {
			return false
		}
	}
	return true
}

func orderedAnchorTargetDigest(c cacheCoordinateView, a OrderedCacheAnchor) (string, error) {
	if err := validateOrderedAnchorTarget(c, a); err != nil {
		return "", err
	}
	var sum [32]byte
	switch a.Scope {
	case OrderedCacheScopeTool:
		sum = sha256.Sum256([]byte(c.Tools[a.Index].Name))
	case OrderedCacheScopeSystem:
		sum = c.Instructions[a.Index].Parts[a.PartIndex].TextSHA256()
	case OrderedCacheScopeMessage:
		sum = c.Messages[a.Index].Parts[a.PartIndex].TextSHA256()
	}
	return orderedCacheDigest(sum), nil
}

// RestoreOrderedCacheBreakpointDigests is for ingress decoders restoring original
// client content from validated temporary placeholders. The coordinates and TTLs
// must be unchanged. Post-decode transformations must use Resolve instead.
func RestoreOrderedCacheBreakpointDigests(c *Call) error {
	anchors, present, err := c.OrderedCacheBreakpoints()
	if err != nil || !present {
		return err
	}
	if err := ValidateOrderedCacheBreakpoints(*c); err != nil {
		return err
	}
	view, err := orderedCacheCoordinateView(*c, anchors)
	if err != nil {
		return err
	}
	for i, a := range anchors {
		digest, err := orderedAnchorTargetDigest(view, a)
		if err != nil {
			return err
		}
		anchors[i].Digest = digest
	}
	restored, err := NewOrderedCacheBreakpoints(anchors)
	if err != nil {
		return err
	}
	for i, ext := range c.SemanticExtensions {
		if isOrderedCacheBreakpointsExtension(ext) {
			c.SemanticExtensions[i] = restored
			break
		}
	}
	return nil
}

// StripOrderedCacheBreakpoints removes only this carrier from a per-attempt
// call. It returns whether anything was removed; the caller owns the clone.
func StripOrderedCacheBreakpoints(c *Call) bool {
	if c == nil || len(c.SemanticExtensions) == 0 {
		return false
	}
	kept := c.SemanticExtensions[:0]
	for _, ext := range c.SemanticExtensions {
		if isOrderedCacheBreakpointsExtension(ext) {
			continue
		}
		kept = append(kept, ext)
	}
	if len(kept) == len(c.SemanticExtensions) {
		return false
	}
	for i := len(kept); i < len(c.SemanticExtensions); i++ {
		c.SemanticExtensions[i] = SemanticExtension{}
	}
	c.SemanticExtensions = kept
	return true
}

// OrderedCacheBreakpointRequirement is the exact extension obligation for the
// canonical ordered cache breakpoint carrier.
func OrderedCacheBreakpointRequirement() ExtensionRequirement {
	return ExtensionRequirement{
		Namespace:   orderedCacheNamespace,
		Type:        orderedCacheType,
		Implementor: orderedCacheImplementor,
	}
}

// WithoutOrderedCacheBreakpoints copies a frozen requirement set and removes
// only this semantic's capability and exact extension obligation.
func WithoutOrderedCacheBreakpoints(req ProtocolRequirements) ProtocolRequirements {
	out := ProtocolRequirements{
		Capabilities:       make([]Capability, 0, len(req.Capabilities)),
		ItemDialects:       append([]DialectRequirement(nil), req.ItemDialects...),
		ReasoningDialects:  append([]DialectRequirement(nil), req.ReasoningDialects...),
		CompactionDialects: append([]DialectRequirement(nil), req.CompactionDialects...),
		ExtensionTypes:     make([]ExtensionRequirement, 0, len(req.ExtensionTypes)),
	}
	for _, c := range req.Capabilities {
		if c != CapabilityOrderedCacheBreakpoints {
			out.Capabilities = append(out.Capabilities, c)
		}
	}
	want := extensionKey(OrderedCacheBreakpointRequirement())
	for _, ext := range req.ExtensionTypes {
		if extensionKey(ext) != want {
			out.ExtensionTypes = append(out.ExtensionTypes, ext)
		}
	}
	if len(out.Capabilities) == 0 {
		out.Capabilities = nil
	}
	if len(out.ExtensionTypes) == 0 {
		out.ExtensionTypes = nil
	}
	return out
}

// SupportsOrderedCacheBreakpoints reports whether a candidate declares both
// the dedicated capability and the exact extension obligation. Neither a
// general opaque extension nor automatic cache support is sufficient.
func SupportsOrderedCacheBreakpoints(caps BackendCaps, support DialectSupport) bool {
	if len(caps) == 0 {
		return false
	}
	if _, ok := caps[CapabilityOrderedCacheBreakpoints]; !ok {
		return false
	}
	want := extensionKey(OrderedCacheBreakpointRequirement())
	for _, ext := range NormalizeDialectSupport(support).ExtensionTypes {
		if extensionKey(ext) == want {
			return true
		}
	}
	return false
}
