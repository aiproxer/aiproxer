package frontendconfig

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	ExposeAipUsageExtensions bool `yaml:"expose_aip_usage_extensions"`
	AllowBodySessionMetadata bool `yaml:"allow_body_session_metadata"`
	NativeSessionHints       bool `yaml:"native_session_hints"`
	// NamespaceTools is the operator policy for OpenAI Responses namespace tool
	// declarations ("project" or "reject"). Only frontends that implement
	// namespace tool projection accept it.
	NamespaceTools   string `yaml:"namespace_tools"`
	StrictTruncation bool   `yaml:"strict_truncation"`
	StrictStore      bool   `yaml:"strict_store"`
	// StatelessByDefault makes the Responses frontend treat an omitted or
	// null store field as store:false for authenticated requests without a
	// previous_response_id: the proxy does not retain the turn and asks the
	// backend to do the same. Explicit store values and continuation chains
	// are unchanged. Only the OpenAI Responses frontend accepts this key.
	StatelessByDefault bool `yaml:"stateless_by_default"`
	StatelessCodex     bool `yaml:"stateless_codex"`
	// LateReasoning is the Chat Completions policy for reasoning that arrives
	// after visible output ("omit", the default, or "keep"). Only the Chat
	// Completions frontend accepts it.
	LateReasoning string `yaml:"late_reasoning"`
}

func Decode(n yaml.Node, id string) (Config, error) {
	return decode(n, id, false, false)
}

// DecodeWithLateReasoningPolicy allows the late_reasoning key for the Chat
// Completions frontend, whose one-message wire shape needs it.
func DecodeWithLateReasoningPolicy(n yaml.Node, id string) (Config, error) {
	return decode(n, id, false, true)
}

// DecodeOpenAIResponses allows OpenAI Responses-specific policies.
func DecodeOpenAIResponses(n yaml.Node, id string) (Config, error) {
	return decode(n, id, true, false)
}

func decode(n yaml.Node, id string, allowResponsesPolicies, allowLateReasoning bool) (Config, error) {
	root := n
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return Config{}, nil
		}
		root = *root.Content[0]
	}
	if root.Kind == 0 || (root.Kind == yaml.ScalarNode && (root.Tag == "!!null" || strings.TrimSpace(root.Value) == "" || root.Value == "null")) {
		return Config{}, nil
	}
	if root.Kind != yaml.MappingNode {
		return Config{}, fmt.Errorf("%s: config must be a mapping or null", id)
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i].Value
		if key == "expose_aip_usage_extensions" {
			continue
		}
		if (allowResponsesPolicies || allowLateReasoning) && (key == "allow_body_session_metadata" || key == "native_session_hints") {
			continue
		}
		if allowResponsesPolicies && (key == "namespace_tools" || key == "strict_truncation" || key == "strict_store" || key == "stateless_by_default" || key == "stateless_codex") {
			continue
		}
		if allowLateReasoning && key == "late_reasoning" {
			continue
		}
		return Config{}, fmt.Errorf("%s: unknown config key %q", id, key)
	}
	var cfg Config
	if err := root.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", id, err)
	}
	if !allowResponsesPolicies && cfg.NamespaceTools != "" {
		return Config{}, fmt.Errorf("%s: unknown config key %q", id, "namespace_tools")
	}
	switch cfg.LateReasoning {
	case "", "omit", "keep":
	default:
		return Config{}, fmt.Errorf("%s: late_reasoning must be %q or %q, got %q", id, "omit", "keep", cfg.LateReasoning)
	}
	switch cfg.NamespaceTools {
	case "", "project", "reject":
	default:
		return Config{}, fmt.Errorf("%s: namespace_tools must be %q or %q, got %q", id, "project", "reject", cfg.NamespaceTools)
	}
	return cfg, nil
}
