package editprecision

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Operator-facing defaults, bounds, and caps. Every one of them is part of the
// documented configuration contract.
const (
	// DefaultTargetTemperature is the temperature a triggered request is lowered
	// to when the operator sets neither a target nor a per-rule override.
	DefaultTargetTemperature = 0.2
	// MinTemperature and MaxTemperature are the canonical generation-option
	// bounds this feature accepts for any configured temperature.
	MinTemperature = 0.0
	MaxTemperature = 2.0
	// MaxModelRules bounds model_rules. It keeps the configuration and the
	// per-candidate rule scan bounded: every rule is one compiled RE2 expression
	// evaluated once per candidate.
	MaxModelRules = 64
	// MaxModelPatternBytes bounds one model_pattern, so a configuration cannot
	// hand the RE2 compiler an unreasonably long expression.
	MaxModelPatternBytes = 256
	// MaxBackendIDBytes bounds one backend_id.
	MaxBackendIDBytes = 128
)

// blockedBackendPrefixes are the route namespaces whose connectors do not
// forward a temperature. A candidate on any of them is never modified, whatever
// the configuration says, including a future route in the same namespace.
//
//   - openai-codex: the legacy Codex connector rejects temperature in its payload
//     builder before any HTTP request, and its app-server route never reads it.
//   - openai-chatgpt-plan: the Sign in with ChatGPT (SIWC) connector's preview
//     policy lists temperature as unsupported, so the interoperable posture omits
//     it and the strict posture refuses the request.
//
// The feature mirrors these namespaces instead of importing either connector.
//
// A route leaves this list only with evidence that it forwards a temperature.
var blockedBackendPrefixes = []string{"openai-codex", "openai-chatgpt-plan"}

// isBlockedBackend reports whether backendID belongs to a blocked route
// namespace.
func isBlockedBackend(backendID string) bool {
	trimmed := strings.TrimSpace(backendID)
	for _, prefix := range blockedBackendPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// TemperatureSupport is an operator's assertion about one backend/model pair.
// Only [SupportSupported] allows the feature to change a temperature: a feature
// being enabled never proves that a model accepts the option.
type TemperatureSupport string

const (
	// SupportSupported declares that the matching backend/model pair accepts a
	// temperature.
	SupportSupported TemperatureSupport = "supported"
	// SupportUnsupported declares that it does not, so a matching candidate is
	// never modified.
	SupportUnsupported TemperatureSupport = "unsupported"
)

// ModelRule is one operator assertion, matched against the candidate's resolved
// backend ID and its effective model.
type ModelRule struct {
	// BackendID is the exact resolved backend ID of the candidate.
	BackendID string
	// ModelPattern is a RE2 expression matched against the candidate's model,
	// case-insensitively by documented policy. It is a search, not a full match;
	// anchor it with ^ and $ for exactness.
	ModelPattern string
	// Support is the assertion. It has no default: an omitted value is a
	// configuration error.
	Support TemperatureSupport
	// Temperature overrides [Config.TargetTemperature] for a supported match.
	// Nil means "use the global target".
	Temperature *float64

	// pattern is the compiled [ModelRule.ModelPattern]. [Config.resolve]
	// compiles it once per rule, so the request path never touches the RE2
	// compiler.
	pattern *regexp.Regexp
}

// Config is the validated edit-precision configuration.
//
// Rules are matched in configuration order and the first supported match
// supplies the temperature; across all matches of one candidate, an unsupported
// assertion wins over a supported one (see [AttemptTransform.HandleAttempt]).
//
// A hand-built zero Config is valid, but it does not carry the documented
// defaults: its target temperature is 0.0, and only its unset scan budgets take
// their documented defaults. Use [DefaultConfig] or [DecodeConfig] when the
// documented default target of [DefaultTargetTemperature] is wanted; an
// explicitly decoded target of 0 is the legitimate value 0. No rules means
// nothing is supported, so no candidate is overridden until an operator
// declares a supported backend/model pair.
type Config struct {
	// TargetTemperature is the temperature a triggered candidate is lowered to
	// unless a matching rule overrides it.
	TargetTemperature float64
	// Limits bounds one detector scan.
	Limits Limits
	// Rules is the operator's support table, in configuration order.
	Rules []ModelRule
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{TargetTemperature: DefaultTargetTemperature, Limits: DefaultLimits()}
}

// rawConfig mirrors Config through pointers so an absent key stays
// distinguishable from an explicit zero.
type rawConfig struct {
	TargetTemperature     *float64       `yaml:"target_temperature"`
	MaxRecentItems        *int           `yaml:"max_recent_items"`
	MaxScanBytesPerResult *int           `yaml:"max_scan_bytes_per_result"`
	MaxTotalScanBytes     *int           `yaml:"max_total_scan_bytes"`
	ModelRules            []rawModelRule `yaml:"model_rules"`
}

type rawModelRule struct {
	BackendID          string   `yaml:"backend_id"`
	ModelPattern       string   `yaml:"model_pattern"`
	TemperatureSupport string   `yaml:"temperature_support"`
	Temperature        *float64 `yaml:"temperature"`
}

// DecodeConfig decodes one feature-private YAML subtree. It applies the
// documented defaults and rejects unknown keys, a non-finite or out-of-range
// temperature, a non-positive scan budget, an invalid or oversized model
// pattern, an unknown support value, a supported rule naming a backend in a
// blocked route namespace, an ambiguous rule, and more rules than
// [MaxModelRules]. Errors name the offending field.
//
// Enablement is not part of this subtree: the outer plugins.features[].enabled
// row decides whether the feature is built at all, so an `enabled` key here is
// an unknown key.
func DecodeConfig(n yaml.Node) (Config, error) {
	root := n
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return DefaultConfig(), nil
		}
		root = *root.Content[0]
	}
	switch root.Kind {
	case 0:
		return DefaultConfig(), nil
	case yaml.ScalarNode:
		if root.Tag == "!!null" || root.Value == "" || root.Value == "null" {
			return DefaultConfig(), nil
		}
		return Config{}, fmt.Errorf("%s: config must be a mapping or null", ID)
	case yaml.MappingNode:
		if err := rejectUnknownKeys(&root, "config", "target_temperature", "max_recent_items",
			"max_scan_bytes_per_result", "max_total_scan_bytes", "model_rules"); err != nil {
			return Config{}, err
		}
		if err := rejectUnknownRuleKeys(mappingValue(&root, "model_rules")); err != nil {
			return Config{}, err
		}
		var raw rawConfig
		if err := root.Decode(&raw); err != nil {
			return Config{}, fmt.Errorf("%s: %w", ID, err)
		}
		cfg, err := normalizeConfig(raw)
		if err != nil {
			return Config{}, err
		}
		return cfg.resolve()
	default:
		return Config{}, fmt.Errorf("%s: config must be a mapping or null", ID)
	}
}

// rejectUnknownKeys rejects any mapping key outside allowed. The first name in
// allowed labels the error and is skipped; the rest are the permitted keys.
func rejectUnknownKeys(n *yaml.Node, allowed ...string) error {
	label, keys := allowed[0], allowed[1:]
	for i := 0; i < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(keys, k) {
			return fmt.Errorf("%s: unknown %s key %q", ID, label, k)
		}
	}
	return nil
}

// rejectUnknownRuleKeys rejects unknown keys in every element of model_rules and
// requires each element to be a mapping.
func rejectUnknownRuleKeys(rules *yaml.Node) error {
	if rules == nil || rules.Kind != yaml.SequenceNode {
		return nil
	}
	for i, rule := range rules.Content {
		if rule.Kind != yaml.MappingNode {
			return fmt.Errorf("%s: model_rules[%d] must be a mapping", ID, i)
		}
		if err := rejectUnknownKeys(rule, fmt.Sprintf("model_rules[%d]", i),
			"backend_id", "model_pattern", "temperature_support", "temperature"); err != nil {
			return err
		}
	}
	return nil
}

func mappingValue(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// normalizeConfig applies the documented YAML defaults. A scan budget written
// into the configuration must be positive; only a budget a Go caller left unset
// (zero) falls back to its default, in [Config.resolve].
func normalizeConfig(raw rawConfig) (Config, error) {
	cfg := DefaultConfig()
	if raw.TargetTemperature != nil {
		cfg.TargetTemperature = *raw.TargetTemperature
	}
	limits := []struct {
		name  string
		value *int
		dest  *int
	}{
		{"max_recent_items", raw.MaxRecentItems, &cfg.Limits.MaxRecentItems},
		{"max_scan_bytes_per_result", raw.MaxScanBytesPerResult, &cfg.Limits.MaxScanBytesPerResult},
		{"max_total_scan_bytes", raw.MaxTotalScanBytes, &cfg.Limits.MaxTotalScanBytes},
	}
	for _, limit := range limits {
		if limit.value == nil {
			continue
		}
		if *limit.value < 1 {
			return Config{}, fmt.Errorf("%s: %s must be at least 1", ID, limit.name)
		}
		*limit.dest = *limit.value
	}
	cfg.Rules = make([]ModelRule, 0, len(raw.ModelRules))
	for _, r := range raw.ModelRules {
		cfg.Rules = append(cfg.Rules, ModelRule{
			BackendID:    r.BackendID,
			ModelPattern: r.ModelPattern,
			Support:      TemperatureSupport(r.TemperatureSupport),
			Temperature:  cloneFloat(r.Temperature),
		})
	}
	return cfg, nil
}

// resolve applies the documented defaults for limits a caller left unset,
// compiles every model pattern, validates the configuration, and returns an
// independent copy.
//
// It is the single validation entry point for both the decoder and the bundle
// constructor, because the bundle is reachable from Go callers that never ran
// [DecodeConfig].
func (c Config) resolve() (Config, error) {
	out := Config{TargetTemperature: c.TargetTemperature, Limits: c.Limits.withDefaults(), Rules: make([]ModelRule, len(c.Rules))}
	for i, rule := range c.Rules {
		compiled, err := rule.compile(i)
		if err != nil {
			return Config{}, err
		}
		out.Rules[i] = compiled
	}
	if err := out.validate(); err != nil {
		return Config{}, err
	}
	return out, nil
}

// compile returns an independent copy of the rule with its pattern compiled.
func (r ModelRule) compile(index int) (ModelRule, error) {
	pattern, err := compileModelPattern(r.ModelPattern)
	if err != nil {
		return ModelRule{}, fmt.Errorf("%s: model_rules[%d].model_pattern %q is not a valid RE2 expression: %w",
			ID, index, r.ModelPattern, err)
	}
	r.Temperature = cloneFloat(r.Temperature)
	r.pattern = pattern
	return r, nil
}

// withDefaults fills the scan budgets this feature documents.
func (l Limits) withDefaults() Limits {
	if l.MaxRecentItems == 0 {
		l.MaxRecentItems = DefaultMaxRecentItems
	}
	if l.MaxScanBytesPerResult == 0 {
		l.MaxScanBytesPerResult = DefaultMaxScanBytesPerResult
	}
	if l.MaxTotalScanBytes == 0 {
		l.MaxTotalScanBytes = DefaultMaxTotalScanBytes
	}
	return l
}

// validate checks the whole configuration. Ordering matters only for the errors:
// every invalid configuration is refused before the feature is built.
func (c Config) validate() error {
	if err := validateTemperature("target_temperature", c.TargetTemperature); err != nil {
		return err
	}
	if err := c.Limits.validate(); err != nil {
		return err
	}
	if len(c.Rules) > MaxModelRules {
		return fmt.Errorf("%s: model_rules must have at most %d entries", ID, MaxModelRules)
	}
	seen := make(map[string]int, len(c.Rules))
	for i, rule := range c.Rules {
		if err := rule.validate(i); err != nil {
			return err
		}
		key := rule.BackendID + "\x00" + rule.ModelPattern
		if first, ok := seen[key]; ok {
			return fmt.Errorf("%s: model_rules[%d] repeats the backend and model pattern of model_rules[%d]",
				ID, i, first)
		}
		seen[key] = i
	}
	return nil
}

// validate checks one rule.
func (r ModelRule) validate(index int) error {
	field := fmt.Sprintf("model_rules[%d]", index)
	switch {
	case r.BackendID == "" || strings.TrimSpace(r.BackendID) != r.BackendID:
		return fmt.Errorf("%s: %s.backend_id must be a non-empty exact backend ID", ID, field)
	case len(r.BackendID) > MaxBackendIDBytes:
		return fmt.Errorf("%s: %s.backend_id must be at most %d bytes", ID, field, MaxBackendIDBytes)
	case r.ModelPattern == "":
		return fmt.Errorf("%s: %s.model_pattern is required", ID, field)
	case len(r.ModelPattern) > MaxModelPatternBytes:
		return fmt.Errorf("%s: %s.model_pattern must be at most %d bytes", ID, field, MaxModelPatternBytes)
	}
	switch r.Support {
	case SupportSupported:
		if isBlockedBackend(r.BackendID) {
			return fmt.Errorf("%s: %s.backend_id %q cannot be supported: the feature never injects a temperature into a blocked route namespace (%s)",
				ID, field, r.BackendID, strings.Join(blockedBackendPrefixes, ", "))
		}
	case SupportUnsupported:
	default:
		return fmt.Errorf("%s: %s.temperature_support %q must be %q or %q",
			ID, field, r.Support, SupportSupported, SupportUnsupported)
	}
	if r.Temperature != nil {
		if err := validateTemperature(field+".temperature", *r.Temperature); err != nil {
			return err
		}
	}
	return nil
}

// compileModelPattern compiles one operator pattern. Model patterns are matched
// case-insensitively by documented policy, so the expression is compiled with
// the RE2 inline flag here, once, and never at request time.
func compileModelPattern(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile("(?i)" + pattern)
}

// validateTemperature rejects a non-finite or out-of-range temperature.
func validateTemperature(field string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < MinTemperature || value > MaxTemperature {
		return fmt.Errorf("%s: %s must be a finite number between %g and %g", ID, field, MinTemperature, MaxTemperature)
	}
	return nil
}

// cloneFloat returns an independent copy of v.
func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}
