package backendplugin

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Typed major-2 negotiation errors. They live here rather than in errors.go
// because this slice's file envelope covers protocol.go.
var (
	// ErrMajor2OrderedItemsRequired is returned when a major-2 negotiation,
	// its validation, or the Configure gate lacks declared/enabled ordered
	// items support (or the ordered-items minor floor).
	ErrMajor2OrderedItemsRequired = errors.New("backendplugin: protocol major 2 requires ordered items")
	// ErrRawOutputCarrierUnsupported is returned when a tool-result item
	// carries RawOutput but the negotiated minor/feature cannot transport
	// the raw_output carrier. Raw output is never silently downgraded.
	ErrRawOutputCarrierUnsupported = errors.New("backendplugin: raw output requires negotiated raw_tool_result_v1 carrier")
)

// SupportedProtocolMajor reports whether m is a negotiated major this
// package accepts. Only major 2 is supported after the wire clean break.
func SupportedProtocolMajor(m uint32) bool {
	return m == ProtocolMajorV2
}

// Feature is a negotiable protocol feature advertisement.
type Feature struct {
	// Name is the feature identifier.
	Name string
	// Required means the peer must understand the feature or negotiation fails.
	Required bool
}

// Major returns the effective negotiated logical major: NegotiatedMajor
// when set, otherwise PluginMajor, otherwise 0 (unsupported, fails
// closed at every gate).
func (n Negotiation) Major() uint32 {
	if n.NegotiatedMajor != 0 {
		return n.NegotiatedMajor
	}
	if n.PluginMajor != 0 {
		return n.PluginMajor
	}
	return 0
}

// ProtocolOffer is one side's protocol advertisement.
type ProtocolOffer struct {
	// Major is the protocol major version.
	Major uint32
	// Minor is the protocol minor version.
	Minor uint32
	// Features is the advertised feature set.
	Features []Feature
	// DisableTransportRetries must be true on both sides.
	DisableTransportRetries bool
}

// Negotiation is the deterministic outcome of Negotiate.
type Negotiation struct {
	// Compatible is true when majors match and required features are mutual.
	Compatible bool
	// NegotiatedMinor is min(host.Minor, plugin.Minor).
	NegotiatedMinor uint32
	// NegotiatedMajor is the agreed logical major (host and plugin majors
	// are equal on a compatible outcome). It is local negotiation state;
	// the wire carries it as PluginMajor/HostMajor. Zero is unsupported
	// and fails closed.
	NegotiatedMajor uint32
	// EnabledFeatures is the sorted intersection of host-requested features present on the plugin.
	EnabledFeatures []string
	// RejectReason explains incompatibility when Compatible is false.
	RejectReason string
	// TransportPolicy is the accepted transport policy.
	TransportPolicy TransportPolicy
	// PluginMajor is the plugin-advertised major carried on NegotiateResponse.
	PluginMajor uint32
	// PluginMinor is the plugin-advertised minor carried on NegotiateResponse.
	PluginMinor uint32
	// PluginFeatures is the plugin-advertised feature set carried on NegotiateResponse.
	PluginFeatures []Feature
	// NegotiationToken binds a compatible outcome to a later ConfigureRequest (wire field).
	NegotiationToken string
}

// Negotiate performs fail-closed domain protocol negotiation.
func Negotiate(host, plugin ProtocolOffer) (Negotiation, error) {
	policy := DefaultTransportPolicy()
	base := Negotiation{
		TransportPolicy: policy,
		PluginMajor:     plugin.Major,
		PluginMinor:     plugin.Minor,
		PluginFeatures:  append([]Feature(nil), plugin.Features...),
	}
	if !host.DisableTransportRetries || !plugin.DisableTransportRetries {
		base.Compatible = false
		base.RejectReason = ErrTransportRetriesRequiredDisabled.Error()
		return base, ErrTransportRetriesRequiredDisabled
	}
	if err := policy.Validate(); err != nil {
		base.Compatible = false
		base.RejectReason = err.Error()
		return base, err
	}
	if host.Major != plugin.Major || !SupportedProtocolMajor(host.Major) {
		reason := fmt.Sprintf("%v: host=%d plugin=%d", ErrIncompatibleMajor, host.Major, plugin.Major)
		base.Compatible = false
		base.RejectReason = reason
		return base, ErrIncompatibleMajor
	}
	base.NegotiatedMajor = host.Major
	hostByName, err := indexFeatures(host.Features)
	if err != nil {
		base.Compatible = false
		base.RejectReason = err.Error()
		return base, err
	}
	pluginByName, err := indexFeatures(plugin.Features)
	if err != nil {
		base.Compatible = false
		base.RejectReason = err.Error()
		return base, err
	}
	if host.Major == ProtocolMajorV2 {
		_, hostOrdered := hostByName[FeatureOrderedItems]
		_, pluginOrdered := pluginByName[FeatureOrderedItems]
		if !hostOrdered || !pluginOrdered {
			reason := fmt.Sprintf("%v: host ordered_items=%v plugin ordered_items=%v", ErrMajor2OrderedItemsRequired, hostOrdered, pluginOrdered)
			base.Compatible = false
			base.RejectReason = reason
			return base, ErrMajor2OrderedItemsRequired
		}
	}

	for name, pf := range pluginByName {
		if !pf.Required {
			continue
		}
		if _, ok := hostByName[name]; !ok {
			reason := fmt.Sprintf("%v: plugin requires %s", ErrUnknownRequiredFeature, name)
			base.Compatible = false
			base.RejectReason = reason
			return base, ErrUnknownRequiredFeature
		}
	}

	minor := min(host.Minor, plugin.Minor)
	if host.Major == ProtocolMajorV2 && minor < ProtocolMinorOrderedItems {
		reason := fmt.Sprintf("%v: negotiated minor %d below ordered-items minor %d", ErrMajor2OrderedItemsRequired, minor, ProtocolMinorOrderedItems)
		base.Compatible = false
		base.RejectReason = reason
		return base, ErrMajor2OrderedItemsRequired
	}
	enabled := make([]string, 0)
	for name, hf := range hostByName {
		pf, ok := pluginByName[name]
		if !ok {
			if hf.Required {
				reason := fmt.Sprintf("%v: %s", ErrUnknownRequiredFeature, name)
				base.Compatible = false
				base.RejectReason = reason
				return base, ErrUnknownRequiredFeature
			}
			continue
		}
		if minimum, ok := featureMinimumMinor(name); ok && minor < minimum {
			if hf.Required || pf.Required {
				reason := fmt.Sprintf("%v: feature %s requires minor %d", ErrIncompatibleMinor, name, minimum)
				base.Compatible = false
				base.RejectReason = reason
				return base, ErrIncompatibleMinor
			}
			continue
		}
		enabled = append(enabled, pf.Name)
	}
	slices.Sort(enabled)

	base.Compatible = true
	base.NegotiatedMinor = minor
	if err := validateFeatureMinorRequirements(hostByName, pluginByName, minor); err != nil {
		base.Compatible = false
		base.RejectReason = err.Error()
		return base, err
	}
	base.EnabledFeatures = enabled
	return base, nil
}

// featureMinorRequirements lists negotiated features from newest to oldest;
// validation walks this order so error precedence stays deterministic.
var featureMinorRequirements = []struct {
	name  string
	minor uint32
}{
	{FeatureRawToolResult, ProtocolMinorRawToolResult},
	{FeatureStreamingBlobs, ProtocolMinorStreamingBlobs},
	{FeatureReasoningEffortValues, ProtocolMinorReasoningEffortValues},
	{FeatureHostBoundEconomicEvidenceV2, ProtocolMinorHostBoundEconomicEvidenceV2},
	{FeatureAccountingEvidenceV2, ProtocolMinorAccountingEvidenceV2},
	{FeatureCancellationHandshake, ProtocolMinorCancellationHandshake},
	{FeaturePromptCacheResidency, ProtocolMinorPromptCacheResidency},
	{FeatureSemanticExtensions, ProtocolMinorSemanticExtensions},
}

func featureMinimumMinor(name string) (uint32, bool) {
	for _, req := range featureMinorRequirements {
		if req.name == name {
			return req.minor, true
		}
	}
	return 0, false
}

func validateFeatureMinorRequirements(host, plugin map[string]Feature, minor uint32) error {
	for _, req := range featureMinorRequirements {
		if minor >= req.minor {
			return nil
		}
		if f, ok := host[req.name]; ok && f.Required {
			return fmt.Errorf("%w: %s requires minor %d", ErrIncompatibleMinor, req.name, req.minor)
		}
		if f, ok := plugin[req.name]; ok && f.Required {
			return fmt.Errorf("%w: %s requires minor %d", ErrIncompatibleMinor, req.name, req.minor)
		}
	}
	return nil
}

func indexFeatures(features []Feature) (map[string]Feature, error) {
	out := make(map[string]Feature, len(features))
	for _, f := range features {
		name := strings.TrimSpace(f.Name)
		if name == "" {
			return nil, ErrEmptyFeatureName
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateFeature, name)
		}
		out[name] = Feature{Name: name, Required: f.Required}
	}
	return out, nil
}

// MustNegotiateBeforeConfigure rejects configure when negotiation was not
// compatible, when its major is unsupported, or when a major-2 negotiation
// did not enable ordered items. ConfigureRequest.Validate runs this before
// any service Configure side effect.
func MustNegotiateBeforeConfigure(neg Negotiation) error {
	if !neg.Compatible {
		if neg.RejectReason != "" {
			return fmt.Errorf("%w: %s", ErrConfigureBeforeNegotiate, neg.RejectReason)
		}
		return ErrConfigureBeforeNegotiate
	}
	if major := neg.Major(); !SupportedProtocolMajor(major) {
		return fmt.Errorf("%w: negotiated major %d", ErrIncompatibleMajor, major)
	}
	if neg.Major() == ProtocolMajorV2 && !slices.Contains(neg.EnabledFeatures, FeatureOrderedItems) {
		return fmt.Errorf("%w: feature %q not enabled", ErrMajor2OrderedItemsRequired, FeatureOrderedItems)
	}
	return nil
}

// ValidateNegotiationResult verifies a peer's compatible response against the
// host offer. It prevents a compromised or buggy peer from enabling features it
// did not advertise, claiming a minor above either side, or bypassing required
// feature gates after the initial Negotiate RPC.
func ValidateNegotiationResult(host ProtocolOffer, neg Negotiation) error {
	if !neg.Compatible {
		return ErrConfigureBeforeNegotiate
	}
	if !SupportedProtocolMajor(host.Major) || neg.PluginMajor != host.Major || !SupportedProtocolMajor(neg.PluginMajor) {
		return ErrIncompatibleMajor
	}
	if neg.NegotiatedMajor != 0 && neg.NegotiatedMajor != host.Major {
		return ErrIncompatibleMajor
	}
	if host.Major == ProtocolMajorV2 && !slices.Contains(neg.EnabledFeatures, FeatureOrderedItems) {
		return fmt.Errorf("%w: feature %q not enabled", ErrMajor2OrderedItemsRequired, FeatureOrderedItems)
	}
	if neg.PluginMinor < neg.NegotiatedMinor || host.Minor < neg.NegotiatedMinor {
		return fmt.Errorf("%w: negotiated minor %d", ErrIncompatibleMinor, neg.NegotiatedMinor)
	}
	if err := neg.TransportPolicy.Validate(); err != nil {
		return err
	}
	hostFeatures, err := indexFeatures(host.Features)
	if err != nil {
		return err
	}
	pluginFeatures, err := indexFeatures(neg.PluginFeatures)
	if err != nil {
		return err
	}
	enabled := make(map[string]struct{}, len(neg.EnabledFeatures))
	for _, raw := range neg.EnabledFeatures {
		name := strings.TrimSpace(raw)
		if name == "" {
			return ErrEmptyFeatureName
		}
		if _, duplicate := enabled[name]; duplicate {
			return fmt.Errorf("%w: %s", ErrDuplicateFeature, name)
		}
		if _, ok := hostFeatures[name]; !ok {
			return fmt.Errorf("%w: response enabled feature %s was not offered by host", ErrUnknownRequiredFeature, name)
		}
		if _, ok := pluginFeatures[name]; !ok {
			return fmt.Errorf("%w: response enabled feature %s was not advertised by plugin", ErrUnknownRequiredFeature, name)
		}
		enabled[name] = struct{}{}
	}
	for name, feature := range hostFeatures {
		if feature.Required {
			if _, ok := enabled[name]; !ok {
				return fmt.Errorf("%w: required host feature %s was not enabled", ErrUnknownRequiredFeature, name)
			}
		}
	}
	for name, feature := range pluginFeatures {
		if feature.Required {
			if _, ok := enabled[name]; !ok {
				return fmt.Errorf("%w: required plugin feature %s was not enabled", ErrUnknownRequiredFeature, name)
			}
		}
	}
	return nil
}
