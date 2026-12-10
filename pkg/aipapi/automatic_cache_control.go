package aipapi

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// AutomaticCacheTTL is the closed set of client-owned automatic cache TTLs.
// Default means the client sent the directive with no TTL; it is distinct from
// an absent directive.
type AutomaticCacheTTL string

const (
	AutomaticCacheTTLDefault AutomaticCacheTTL = "default"
	AutomaticCacheTTL5m      AutomaticCacheTTL = "5m"
	AutomaticCacheTTL1h      AutomaticCacheTTL = "1h"
)

const (
	automaticCacheControlNamespace   = "aip"
	automaticCacheControlType        = "automatic_cache_control"
	automaticCacheControlImplementor = "anthropic"
	maxAutomaticCacheControlData     = 16
)

func validAutomaticCacheTTL(ttl AutomaticCacheTTL) bool {
	return ttl == AutomaticCacheTTLDefault || ttl == AutomaticCacheTTL5m || ttl == AutomaticCacheTTL1h
}

func isAutomaticCacheControlExtension(ext SemanticExtension) bool {
	return ext.Namespace == automaticCacheControlNamespace &&
		ext.Type == automaticCacheControlType &&
		ext.Implementor == automaticCacheControlImplementor
}

// NewAutomaticCacheControl constructs the one canonical carrier for a
// client-authored automatic cache directive. It validates the closed TTL set
// before constructing a request-direction semantic extension.
func NewAutomaticCacheControl(ttl AutomaticCacheTTL) (SemanticExtension, error) {
	if !validAutomaticCacheTTL(ttl) {
		return SemanticExtension{}, &ValidationError{
			Field:   "AutomaticCacheControl.TTL",
			Message: "unsupported automatic cache TTL",
		}
	}
	return SemanticExtension{
		Namespace:   automaticCacheControlNamespace,
		Type:        automaticCacheControlType,
		Implementor: automaticCacheControlImplementor,
		Direction:   SemanticExtensionDirectionRequest,
		Presence:    SemanticExtensionValue,
		Data:        fmt.Appendf(nil, "%q", ttl),
	}, nil
}

// AutomaticCacheControl returns the client-authored automatic cache directive.
// Absent means no matching carrier; a matching but malformed or duplicated
// carrier is reported as a validation error.
func (c Call) AutomaticCacheControl() (AutomaticCacheTTL, bool, error) {
	var found *SemanticExtension
	for i := range c.SemanticExtensions {
		ext := &c.SemanticExtensions[i]
		if !isAutomaticCacheControlExtension(*ext) {
			continue
		}
		if found != nil {
			return "", false, &ValidationError{
				Field:   fmt.Sprintf("SemanticExtensions[%d]", i),
				Message: "duplicate automatic cache control carrier",
			}
		}
		found = ext
	}
	if found == nil {
		return "", false, nil
	}
	if found.Direction != SemanticExtensionDirectionRequest {
		return "", false, &ValidationError{Field: "SemanticExtensions.Direction", Message: "automatic cache control is request-only"}
	}
	if found.Presence != SemanticExtensionValue || len(found.Data) == 0 || len(found.Data) > maxAutomaticCacheControlData {
		return "", false, &ValidationError{
			Field:   "SemanticExtensions.Data",
			Message: "automatic cache control must carry a bounded JSON string",
		}
	}
	var value string
	if err := jsoncodec.Unmarshal(found.Data, &value); err != nil {
		return "", false, &ValidationError{
			Field:   "SemanticExtensions.Data",
			Message: "automatic cache control must carry a bounded JSON string",
		}
	}
	ttl := AutomaticCacheTTL(value)
	if !validAutomaticCacheTTL(ttl) {
		return "", false, &ValidationError{
			Field:   "SemanticExtensions.Data",
			Message: "unsupported automatic cache TTL",
		}
	}
	return ttl, true, nil
}

func validateAutomaticCacheControl(c Call) error {
	_, _, err := c.AutomaticCacheControl()
	return err
}

// StripAutomaticCacheControl removes only the exact client-authored carrier from
// a per-attempt call. It returns whether anything was removed; the original
// request is never mutated by this helper.
func StripAutomaticCacheControl(c *Call) bool {
	if c == nil || len(c.SemanticExtensions) == 0 {
		return false
	}
	kept := c.SemanticExtensions[:0]
	for _, ext := range c.SemanticExtensions {
		if isAutomaticCacheControlExtension(ext) {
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

// AutomaticCacheControlRequirement is the exact extension obligation for the
// canonical automatic cache carrier.
func AutomaticCacheControlRequirement() ExtensionRequirement {
	return ExtensionRequirement{
		Namespace:   automaticCacheControlNamespace,
		Type:        automaticCacheControlType,
		Implementor: automaticCacheControlImplementor,
	}
}

// WithoutAutomaticCacheControl copies a frozen requirement set and removes only
// the dedicated capability and exact extension obligation for this semantic.
// All unrelated obligations stay byte-for-byte equal, and the input is never
// mutated or aliased by the result.
func WithoutAutomaticCacheControl(req ProtocolRequirements) ProtocolRequirements {
	out := ProtocolRequirements{
		Capabilities:       make([]Capability, 0, len(req.Capabilities)),
		ItemDialects:       append([]DialectRequirement(nil), req.ItemDialects...),
		ReasoningDialects:  append([]DialectRequirement(nil), req.ReasoningDialects...),
		CompactionDialects: append([]DialectRequirement(nil), req.CompactionDialects...),
		ExtensionTypes:     make([]ExtensionRequirement, 0, len(req.ExtensionTypes)),
	}
	for _, c := range req.Capabilities {
		if c != CapabilityAutomaticCacheControl {
			out.Capabilities = append(out.Capabilities, c)
		}
	}
	want := extensionKey(AutomaticCacheControlRequirement())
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

// SupportsAutomaticCacheControl reports whether a candidate declares both the
// dedicated capability and the exact extension identity. A general opaque
// extension capability is never evidence of this implementation.
func SupportsAutomaticCacheControl(caps BackendCaps, support DialectSupport) bool {
	if len(caps) == 0 {
		return false
	}
	if _, ok := caps[CapabilityAutomaticCacheControl]; !ok {
		return false
	}
	want := extensionKey(AutomaticCacheControlRequirement())
	for _, ext := range NormalizeDialectSupport(support).ExtensionTypes {
		if extensionKey(ext) == want {
			return true
		}
	}
	return false
}
