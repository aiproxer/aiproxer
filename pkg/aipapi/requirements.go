package aipapi

import (
	"bytes"
	"slices"
	"strings"
)

// DialectRequirement identifies an exact item, reasoning, or compaction dialect a call requires.
type DialectRequirement struct {
	Kind        string // "item", "reasoning", "compaction"
	Dialect     string
	Implementor string
}

// ExtensionRequirement identifies a namespaced extension type a call requires.
type ExtensionRequirement struct {
	Namespace   string
	Type        string
	Implementor string
}

// ProtocolRequirements carries semantic capability and exact dialect/extension requirements
// derived from a canonical call trajectory.
type ProtocolRequirements struct {
	Capabilities       []Capability
	ItemDialects       []DialectRequirement
	ReasoningDialects  []DialectRequirement
	CompactionDialects []DialectRequirement
	ExtensionTypes     []ExtensionRequirement
}

// DialectSupport declares exact dialects a backend candidate can satisfy.
type DialectSupport struct {
	ItemDialects       []DialectRequirement
	ReasoningDialects  []DialectRequirement
	CompactionDialects []DialectRequirement
	ExtensionTypes     []ExtensionRequirement
}

// NormalizeDialectSupport normalizes dialect support slices deterministically.
func NormalizeDialectSupport(s DialectSupport) DialectSupport {
	return DialectSupport{
		ItemDialects:       normalizeDialectRequirements(s.ItemDialects),
		ReasoningDialects:  normalizeDialectRequirements(s.ReasoningDialects),
		CompactionDialects: normalizeDialectRequirements(s.CompactionDialects),
		ExtensionTypes:     normalizeExtensionRequirements(s.ExtensionTypes),
	}
}

// UnionProtocolRequirements returns the deterministic union of two requirement sets.
// Obligations present in either set are retained; baseline entries from a are never
// weakened by b, and b may add capabilities, dialects, or extensions.
func UnionProtocolRequirements(a, b ProtocolRequirements) ProtocolRequirements {
	return NormalizeProtocolRequirements(ProtocolRequirements{
		Capabilities:       append(append([]Capability(nil), a.Capabilities...), b.Capabilities...),
		ItemDialects:       append(append([]DialectRequirement(nil), a.ItemDialects...), b.ItemDialects...),
		ReasoningDialects:  append(append([]DialectRequirement(nil), a.ReasoningDialects...), b.ReasoningDialects...),
		CompactionDialects: append(append([]DialectRequirement(nil), a.CompactionDialects...), b.CompactionDialects...),
		ExtensionTypes:     append(append([]ExtensionRequirement(nil), a.ExtensionTypes...), b.ExtensionTypes...),
	})
}

// NormalizeProtocolRequirements deduplicates and sorts requirement slices deterministically.
func NormalizeProtocolRequirements(r ProtocolRequirements) ProtocolRequirements {
	out := ProtocolRequirements{
		Capabilities: normalizeCapabilities(r.Capabilities),
	}
	out.ItemDialects = normalizeDialectRequirements(r.ItemDialects)
	out.ReasoningDialects = normalizeDialectRequirements(r.ReasoningDialects)
	out.CompactionDialects = normalizeDialectRequirements(r.CompactionDialects)
	out.ExtensionTypes = normalizeExtensionRequirements(r.ExtensionTypes)
	return out
}

func normalizeCapabilities(in []Capability) []Capability {
	if len(in) == 0 {
		return nil
	}
	out := make([]Capability, 0, len(in))
	for _, c := range in {
		if c != "" {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func normalizedDialectRequirement(d DialectRequirement) (DialectRequirement, bool) {
	d.Kind = strings.ToLower(strings.TrimSpace(d.Kind))
	d.Dialect = strings.ToLower(strings.TrimSpace(d.Dialect))
	d.Implementor = strings.ToLower(strings.TrimSpace(d.Implementor))
	return d, d.Kind != "" && d.Dialect != ""
}

func normalizeDialectRequirements(in []DialectRequirement) []DialectRequirement {
	if len(in) == 0 {
		return nil
	}
	if dialectRequirementsCanonical(in) {
		return slices.Clone(in)
	}
	out := make([]DialectRequirement, 0, len(in))
	for _, d := range in {
		if nd, ok := normalizedDialectRequirement(d); ok {
			out = append(out, nd)
		}
	}
	slices.SortFunc(out, compareDialectRequirement)
	return slices.Compact(out)
}

func compareDialectRequirement(a, b DialectRequirement) int {
	if c := strings.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	if c := strings.Compare(a.Dialect, b.Dialect); c != 0 {
		return c
	}
	return strings.Compare(a.Implementor, b.Implementor)
}

func dialectRequirementsCanonical(in []DialectRequirement) bool {
	for i, d := range in {
		if d.Kind == "" || d.Dialect == "" {
			return false
		}
		if strings.TrimSpace(d.Kind) != d.Kind || strings.ToLower(d.Kind) != d.Kind ||
			strings.TrimSpace(d.Dialect) != d.Dialect || strings.ToLower(d.Dialect) != d.Dialect ||
			strings.TrimSpace(d.Implementor) != d.Implementor || strings.ToLower(d.Implementor) != d.Implementor {
			return false
		}
		if i > 0 && compareDialectRequirement(in[i-1], d) >= 0 {
			return false
		}
	}
	return true
}

func normalizedExtensionRequirement(e ExtensionRequirement) (ExtensionRequirement, bool) {
	e.Namespace = strings.TrimSpace(e.Namespace)
	e.Type = strings.ToLower(strings.TrimSpace(e.Type))
	e.Implementor = strings.ToLower(strings.TrimSpace(e.Implementor))
	return e, e.Namespace != "" && e.Type != ""
}

func compareExtensionRequirement(a, b ExtensionRequirement) int {
	if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	if c := strings.Compare(a.Type, b.Type); c != 0 {
		return c
	}
	return strings.Compare(a.Implementor, b.Implementor)
}

func normalizeExtensionRequirements(in []ExtensionRequirement) []ExtensionRequirement {
	if len(in) == 0 {
		return nil
	}
	out := make([]ExtensionRequirement, 0, len(in))
	for _, e := range in {
		if ne, ok := normalizedExtensionRequirement(e); ok {
			out = append(out, ne)
		}
	}
	slices.SortFunc(out, compareExtensionRequirement)
	return slices.Compact(out)
}

func dialectKey(d DialectRequirement) string {
	d, ok := normalizedDialectRequirement(d)
	if !ok {
		return ""
	}
	return d.Kind + "\x00" + d.Dialect + "\x00" + d.Implementor
}

func extensionKey(e ExtensionRequirement) string {
	e, ok := normalizedExtensionRequirement(e)
	if !ok {
		return ""
	}
	return e.Namespace + "\x00" + e.Type + "\x00" + e.Implementor
}

// DeriveExtensionNamespace deterministically derives the namespace of a
// prefixed wire extension discriminator from its leading segment before the
// first ':' or '/'. This mirrors the operator dialect declarations used by
// exact extension admission (namespace "acme" for wire type "acme:widget").
// Types without a separator return the whole trimmed type unchanged.
func DeriveExtensionNamespace(wireType string) string {
	typ := strings.TrimSpace(wireType)
	for i := 0; i < len(typ); i++ {
		if typ[i] == ':' || typ[i] == '/' {
			return typ[:i]
		}
	}
	return typ
}

// extensionRequirementFromContentPart derives the exact ExtensionRequirement of
// a canonical opaque content-part extension. Namespace falls back to the
// deterministic derivation from the prefixed Type when not carried explicitly.
func extensionRequirementFromContentPart(e *ExtensionContentPart) ExtensionRequirement {
	if e == nil {
		return ExtensionRequirement{}
	}
	ns := strings.TrimSpace(e.Namespace)
	if ns == "" {
		ns = DeriveExtensionNamespace(e.Type)
	}
	return ExtensionRequirement{
		Namespace:   ns,
		Type:        e.Type,
		Implementor: e.Implementor,
	}
}

const requirementLinearDedupeLimit = 8

type uniqueRequirement[T comparable] struct {
	seen    map[T]struct{}
	ordered bool
}

func (u *uniqueRequirement[T]) add(dst *[]T, item T, compare func(T, T) int) {
	if u.seen == nil {
		if len(*dst) < requirementLinearDedupeLimit {
			if slices.Contains(*dst, item) {
				return
			}
			*dst = append(*dst, item)
			return
		}
		// Sorted inputs stay set-free while appends remain strictly ordered.
		if !u.ordered && slices.IsSortedFunc(*dst, compare) {
			u.ordered = true
		}
		if u.ordered {
			order := compare((*dst)[len(*dst)-1], item)
			if order < 0 {
				*dst = append(*dst, item)
				return
			}
			if order == 0 {
				return
			}
		}
		u.seen = make(map[T]struct{}, len(*dst))
		for _, existing := range *dst {
			u.seen[existing] = struct{}{}
		}
	}
	if _, ok := u.seen[item]; ok {
		return
	}
	u.seen[item] = struct{}{}
	*dst = append(*dst, item)
}

type requirementBuilder struct {
	req                   ProtocolRequirements
	extensionSeen         uniqueRequirement[ExtensionRequirement]
	itemDialectSeen       uniqueRequirement[DialectRequirement]
	reasoningDialectSeen  uniqueRequirement[DialectRequirement]
	compactionDialectSeen uniqueRequirement[DialectRequirement]
	sawExtensionCandidate bool
	sawReasoningCandidate bool
}

func (b *requirementBuilder) addCapability(c Capability) {
	b.req.Capabilities = appendUniqueCapability(b.req.Capabilities, c)
}

func (b *requirementBuilder) addExtension(e ExtensionRequirement) {
	// Preserve the previous non-nil empty slice when every supplied extension
	// identity is skipped during normalization.
	b.sawExtensionCandidate = true
	ne, ok := normalizedExtensionRequirement(e)
	if !ok {
		return
	}
	b.extensionSeen.add(&b.req.ExtensionTypes, ne, compareExtensionRequirement)
}

func (b *requirementBuilder) addDialect(dst *[]DialectRequirement, seen *uniqueRequirement[DialectRequirement], kind, dialect, implementor string) {
	candidate, ok := normalizedDialectRequirement(DialectRequirement{
		Kind:        kind,
		Dialect:     dialect,
		Implementor: implementor,
	})
	if !ok {
		return
	}
	seen.add(dst, candidate, compareDialectRequirement)
}

// addItemDialect records item-level wire kinds. Content-part extensions
// intentionally contribute only ExtensionTypes, not ItemDialects.
func (b *requirementBuilder) addItemDialect(dialect, implementor string) {
	b.addDialect(&b.req.ItemDialects, &b.itemDialectSeen, "item", dialect, implementor)
}

func (b *requirementBuilder) addCompactionDialect(dialect, implementor string) {
	b.addDialect(&b.req.CompactionDialects, &b.compactionDialectSeen, "compaction", dialect, implementor)
}

func (b *requirementBuilder) addReasoningDialect(d ReasoningDialect) {
	if d == "" {
		return
	}
	// Preserve the previous non-nil empty slice when a non-empty raw dialect
	// normalizes to empty and no valid reasoning dialect is derived.
	b.sawReasoningCandidate = true
	candidate, ok := normalizedDialectRequirement(DialectRequirement{
		Kind:    "reasoning",
		Dialect: string(NormalizeReasoningDialect(d)),
	})
	if !ok {
		return
	}
	b.reasoningDialectSeen.add(&b.req.ReasoningDialects, candidate, compareDialectRequirement)
}

// DeriveProtocolRequirements derives complete protocol requirements from call shape.
func DeriveProtocolRequirements(c Call) ProtocolRequirements {
	items := NormalizedItems(c)
	b := requirementBuilder{req: ProtocolRequirements{
		Capabilities: requiredCapabilities(c, items),
	}}

	for _, item := range items {
		switch item.Kind {
		case ItemKindItemReference:
			b.addCapability(CapabilityItemReferences)
			b.addItemDialect("item_reference", "")
		case ItemKindCompaction:
			b.addCapability(CapabilityCompaction)
			if item.Compaction != nil {
				b.addCompactionDialect(item.Compaction.Dialect, item.Compaction.Implementor)
				b.addItemDialect(item.Compaction.Dialect, item.Compaction.Implementor)
			}
		case ItemKindExtension:
			if item.Extension != nil {
				b.addCapability(CapabilityOpaqueExtensions)
				b.addExtension(ExtensionRequirement{
					Namespace:   item.Extension.Namespace,
					Type:        item.Extension.Type,
					Implementor: item.Extension.Implementor,
				})
				b.addItemDialect(item.Extension.Type, item.Extension.Implementor)
			}
		case ItemKindReasoning:
			if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
				b.addReasoningDialect(item.Reasoning.Reasoning.Dialect)
				b.addItemDialect(string(NormalizeReasoningDialect(item.Reasoning.Reasoning.Dialect)), "")
			}
		}
		if item.Phase != "" {
			b.addCapability(CapabilityAssistantPhase)
		}
		for _, cp := range item.Content {
			switch cp.Kind {
			case ContentPartVideoRef:
				b.addCapability(CapabilityVideoInput)
			case ContentPartReasoning:
				if cp.Reasoning != nil {
					b.addReasoningDialect(cp.Reasoning.Dialect)
				}
			case ContentPartAnnotation:
				b.addCapability(CapabilityAnnotations)
			case ContentPartAssistantRef:
				b.addCapability(CapabilityAssistantMediaRefs)
			case ContentPartExtension:
				b.addCapability(CapabilityOpaqueExtensions)
				b.addExtension(extensionRequirementFromContentPart(cp.Extension))
			}
		}
		if item.ToolResult != nil {
			for _, cp := range item.ToolResult.Parts {
				if cp.Kind == ContentPartReasoning && cp.Reasoning != nil {
					b.addReasoningDialect(cp.Reasoning.Dialect)
				}
				if cp.Kind == ContentPartExtension {
					b.addCapability(CapabilityOpaqueExtensions)
					b.addExtension(extensionRequirementFromContentPart(cp.Extension))
				}
			}
		}
	}

	return b.finish(c)
}

// finish applies the tail requirements that depend only on call-level fields
// and orders the builder's already-normalized, unique requirement slices.
func (b *requirementBuilder) finish(c Call) ProtocolRequirements {
	if c.HasItemAuthority() {
		b.addCapability(CapabilityOrderedItems)
	}
	keys := nonInternalExtensionKeys(c.Extensions)
	slices.Sort(keys)
	for _, key := range keys {
		raw := c.Extensions[key]
		if len(raw) == 0 {
			continue
		}
		// An explicit Responses API storage opt-out has exact candidate support.
		if c.Invocation.Operation != OperationOpenAIResponses || key != "openairesponses.store" ||
			!bytes.Equal(bytes.Trim(raw, " \t\r\n"), []byte("false")) {
			b.addCapability(CapabilityOpaqueExtensions)
		}
		b.addExtension(ExtensionRequirement{
			Namespace: "call",
			Type:      key,
		})
	}
	for _, ext := range c.SemanticExtensions {
		if isAutomaticCacheControlExtension(ext) {
			b.addCapability(CapabilityAutomaticCacheControl)
			b.addExtension(AutomaticCacheControlRequirement())
			continue
		}
		if isOrderedCacheBreakpointsExtension(ext) {
			b.addCapability(CapabilityOrderedCacheBreakpoints)
			b.addExtension(OrderedCacheBreakpointRequirement())
			continue
		}
		b.addCapability(CapabilityOpaqueExtensions)
		b.addExtension(ExtensionRequirement{
			Namespace: ext.Namespace, Type: ext.Type, Implementor: ext.Implementor,
		})
	}
	out := b.req
	if len(out.Capabilities) == 0 {
		out.Capabilities = nil
	} else {
		slices.Sort(out.Capabilities)
	}
	if len(out.ItemDialects) > 0 {
		slices.SortFunc(out.ItemDialects, compareDialectRequirement)
	}
	if len(out.ReasoningDialects) > 0 {
		slices.SortFunc(out.ReasoningDialects, compareDialectRequirement)
	} else if b.sawReasoningCandidate {
		out.ReasoningDialects = []DialectRequirement{}
	}
	if len(out.CompactionDialects) > 0 {
		slices.SortFunc(out.CompactionDialects, compareDialectRequirement)
	}
	if len(out.ExtensionTypes) > 0 {
		slices.SortFunc(out.ExtensionTypes, compareExtensionRequirement)
	} else if b.sawExtensionCandidate {
		out.ExtensionTypes = []ExtensionRequirement{}
	}
	return out
}

// DeriveCandidateRequirements derives admission requirements against the candidate target view.
// When projection applies, semantic obligations are computed from the adapted call shape.
func DeriveCandidateRequirements(call Call, caps BackendCaps, target LegacyProjectionTarget) (ProtocolRequirements, error) {
	// A trajectory-less call has no parts to project, so its requirements
	// come from call-level facts alone, which DeriveProtocolRequirements
	// reads without a trajectory; native planning probes use exactly this
	// shape. Semantic extension validation still applies.
	if RequiresProjectionAdaptation(call, caps) &&
		len(call.Items) == 0 && len(call.Instructions) == 0 {
		if err := validateProjectionSemanticExtensions(call, target.SupportedExtensions, true); err != nil {
			return ProtocolRequirements{}, err
		}
		return candidateRequirements(call, caps, DeriveProtocolRequirements(call)), nil
	}
	adapted, err := projectCandidateView(call, caps, target, nil)
	if err != nil {
		return ProtocolRequirements{}, err
	}
	return candidateRequirements(call, caps, DeriveProtocolRequirements(adapted)), nil
}

// candidateRequirements re-expresses item-authority obligations for a
// candidate without ordered-item support: the ordered-items capability and
// reasoning item dialects that alias a reasoning dialect are waived, exactly
// as the legacy-projected call shape derived them.
func candidateRequirements(call Call, caps BackendCaps, req ProtocolRequirements) ProtocolRequirements {
	if !candidateRequiresLegacyProjection(call, caps) {
		return req
	}
	req.Capabilities = stripOrderedItemsAuthorityCap(req.Capabilities)
	req.ItemDialects = slices.DeleteFunc(req.ItemDialects, func(item DialectRequirement) bool {
		return slices.ContainsFunc(req.ReasoningDialects, func(reasoning DialectRequirement) bool {
			return reasoning.Kind == "reasoning" && reasoning.Dialect == item.Dialect && reasoning.Implementor == item.Implementor
		})
	})
	return req
}

func candidateRequiresLegacyProjection(call Call, caps BackendCaps) bool {
	return RequiresProjectionAdaptation(call, caps) && call.HasItemAuthority() && !capsHas(caps, CapabilityOrderedItems)
}

func stripOrderedItemsAuthorityCap(caps []Capability) []Capability {
	if len(caps) == 0 {
		return nil
	}
	out := make([]Capability, 0, len(caps))
	for _, c := range caps {
		if c == CapabilityOrderedItems {
			continue
		}
		out = append(out, c)
	}
	return normalizeCapabilities(out)
}

func admissionCapabilityRequirements(call Call, caps BackendCaps, target LegacyProjectionTarget, req ProtocolRequirements) []Capability {
	capsReq := append([]Capability(nil), req.Capabilities...)
	if candidateRequiresLegacyProjection(call, caps) {
		capsReq = stripOrderedItemsAuthorityCap(capsReq)
	}
	return capsReq
}

// MatchRequirements compares required protocol requirements against candidate support.
// Every required capability, dialect, and extension must be satisfied; otherwise Kind is reject.
func MatchRequirements(required, supported ProtocolRequirements, replay ReasoningReplaySupport) RequirementsMatchResult {
	required = NormalizeProtocolRequirements(required)
	supportedCaps := NewBackendCaps(supported.Capabilities...)
	missingCaps := []Capability{}
	for _, capability := range required.Capabilities {
		if _, ok := supportedCaps[capability]; !ok {
			missingCaps = append(missingCaps, capability)
		}
	}
	missingReasoning := findMissingDialects(required.ReasoningDialects, supported.ReasoningDialects, replay)
	missingItems := findMissingDialects(required.ItemDialects, supported.ItemDialects, ReasoningReplaySupport{})
	missingCompaction := findMissingDialects(required.CompactionDialects, supported.CompactionDialects, ReasoningReplaySupport{})
	missingAllDialects := append(append([]DialectRequirement{}, missingReasoning...), missingItems...)
	missingAllDialects = append(missingAllDialects, missingCompaction...)
	missingExtensions := missingExtensions(required.ExtensionTypes, supported.ExtensionTypes)

	if len(missingCaps) > 0 || len(missingAllDialects) > 0 || len(missingExtensions) > 0 {
		return RequirementsMatchResult{
			Kind:              NegotiationReject,
			MissingCaps:       missingCaps,
			MissingDialects:   missingAllDialects,
			MissingExtensions: missingExtensions,
		}
	}
	return RequirementsMatchResult{Kind: NegotiationLossless}
}

// RequirementsMatchResult is the outcome of exact protocol requirement matching.
type RequirementsMatchResult struct {
	Kind              NegotiationKind
	MissingCaps       []Capability
	MissingDialects   []DialectRequirement
	MissingExtensions []ExtensionRequirement
}

// Err returns a typed reject error for Kind==NegotiationReject.
func (r RequirementsMatchResult) Err() error {
	if r.Kind != NegotiationReject {
		return nil
	}
	return &RequirementsRejectError{
		MissingCaps:       append([]Capability{}, r.MissingCaps...),
		MissingDialects:   append([]DialectRequirement{}, r.MissingDialects...),
		MissingExtensions: append([]ExtensionRequirement{}, r.MissingExtensions...),
	}
}

func findMissingDialects(required, supported []DialectRequirement, replay ReasoningReplaySupport) []DialectRequirement {
	if len(required) == 0 {
		return nil
	}
	supportedSet := make(map[string]struct{}, len(supported))
	for _, d := range supported {
		supportedSet[dialectKey(d)] = struct{}{}
	}
	replaySet := make(map[ReasoningDialect]struct{}, len(replay.Dialects))
	for _, d := range NormalizeReasoningDialects(replay.Dialects) {
		replaySet[d] = struct{}{}
	}
	var missing []DialectRequirement
	for _, req := range required {
		if _, ok := supportedSet[dialectKey(req)]; ok {
			continue
		}
		if req.Kind == "reasoning" {
			if _, ok := replaySet[ReasoningDialect(req.Dialect)]; ok {
				continue
			}
		}
		missing = append(missing, req)
	}
	return missing
}

func missingExtensions(required, supported []ExtensionRequirement) []ExtensionRequirement {
	if len(required) == 0 {
		return nil
	}
	supportedSet := make(map[string]struct{}, len(supported))
	for _, e := range supported {
		supportedSet[extensionKey(e)] = struct{}{}
	}
	var missing []ExtensionRequirement
	for _, req := range required {
		if _, ok := supportedSet[extensionKey(req)]; ok {
			continue
		}
		missing = append(missing, req)
	}
	return missing
}
