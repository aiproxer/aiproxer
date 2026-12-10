package productsmoke

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CapacityPrefixReuse is the only candidate-only configuration delta supported
// by the capacity harness. All fields are explicit; no product defaults apply.
// RetainedBudgetBytes is optional: nil means the rendered YAML omits the
// field (product default zero, memory-only retention).
type CapacityPrefixReuse struct {
	MemoryBudgetBytes   int64  `json:"memory_budget_bytes" yaml:"memory_budget_bytes"`
	RetainedBudgetBytes *int64 `json:"retained_budget_bytes,omitempty" yaml:"retained_budget_bytes,omitempty"`
	MaxEntries          int    `json:"max_entries" yaml:"max_entries"`
	IdleTTL             string `json:"idle_ttl" yaml:"idle_ttl"`
}

// ParseCapacityPrefixReuse accepts exactly one JSON object with three typed,
// positive fields, refusing unknown, duplicate, missing and trailing input.
func ParseCapacityPrefixReuse(raw string) (*CapacityPrefixReuse, error) {
	d := json.NewDecoder(strings.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("prefix_reuse must be a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, errors.New("invalid prefix_reuse field")
		}
		key, ok := token.(string)
		if !ok || (key != "memory_budget_bytes" && key != "retained_budget_bytes" && key != "max_entries" && key != "idle_ttl") {
			return nil, errors.New("unknown prefix_reuse field")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate prefix_reuse field")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, errors.New("invalid prefix_reuse value")
		}
		fields[key] = value
	}
	if _, err := d.Token(); err != nil {
		return nil, errors.New("invalid prefix_reuse object")
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return nil, errors.New("trailing prefix_reuse input")
	}
	rawFields, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var cfg CapacityPrefixReuse
	if err := json.Unmarshal(rawFields, &cfg); err != nil {
		return nil, errors.New("prefix_reuse fields must be integer bytes/entries and a duration string")
	}
	ttl, err := time.ParseDuration(cfg.IdleTTL)
	if len(fields) < 3 || len(fields) > 4 || cfg.MemoryBudgetBytes <= 0 || cfg.MaxEntries <= 0 || err != nil || ttl <= 0 {
		return nil, errors.New("prefix_reuse requires positive memory_budget_bytes, max_entries and idle_ttl")
	}
	if cfg.RetainedBudgetBytes != nil && *cfg.RetainedBudgetBytes < 0 {
		return nil, errors.New("prefix_reuse retained_budget_bytes must be >= 0")
	}
	return &cfg, nil
}

// CapacityConfigIdentity derives both identities and target evidence from actual
// rendered YAML. The full hash retains the existing byte-for-byte contract;
// only ephemeral loopback ports are normalized. Non-target YAML is canonicalized
// after removing exactly server.prefix_reuse, never an operator-selected path.
func CapacityConfigIdentity(raw []byte) (CapacityConfig, error) {
	stable := capacityStableConfig(raw)
	result := CapacityConfig{SHA256: capacityConfigHash(stable), Bytes: int64(len(raw))}
	var config map[string]any
	d := yaml.NewDecoder(bytes.NewReader(stable))
	if err := d.Decode(&config); err != nil {
		return CapacityConfig{}, errors.New("invalid rendered capacity YAML")
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return CapacityConfig{}, errors.New("trailing rendered capacity YAML")
	}
	server, ok := config["server"].(map[string]any)
	if !ok {
		return CapacityConfig{}, errors.New("rendered capacity YAML has no server mapping")
	}
	if target, exists := server["prefix_reuse"]; exists {
		fields, ok := target.(map[string]any)
		if !ok {
			return CapacityConfig{}, errors.New("rendered prefix_reuse must be a mapping")
		}
		for key, value := range fields {
			switch key {
			case "memory_budget_bytes", "retained_budget_bytes", "max_entries":
				switch value.(type) {
				case int, int64, uint64:
				default:
					return CapacityConfig{}, errors.New("rendered prefix_reuse bounds must be integers")
				}
			case "idle_ttl":
				if _, ok := value.(string); !ok {
					return CapacityConfig{}, errors.New("rendered prefix_reuse idle_ttl must be a string")
				}
			}
		}
		data, err := json.Marshal(fields)
		if err != nil {
			return CapacityConfig{}, errors.New("invalid rendered prefix_reuse fields")
		}
		result.PrefixReuse, err = ParseCapacityPrefixReuse(string(data))
		if err != nil {
			return CapacityConfig{}, fmt.Errorf("rendered prefix_reuse: %w", err)
		}
		result.RetainedBudgetBytes = result.PrefixReuse.RetainedBudgetBytes
		// Non-retained identity: identical YAML except the retained field
		// removed, so a retained-only delta keeps this hash equal while
		// every other prefix_reuse field still participates.
		serverClone := make(map[string]any, len(server))
		for k, v := range server {
			serverClone[k] = v
		}
		fieldsClone := make(map[string]any, len(fields))
		for k, v := range fields {
			if k != "retained_budget_bytes" {
				fieldsClone[k] = v
			}
		}
		serverClone["prefix_reuse"] = fieldsClone
		configClone := make(map[string]any, len(config))
		for k, v := range config {
			configClone[k] = v
		}
		configClone["server"] = serverClone
		nonRetained, err := yaml.Marshal(configClone)
		if err != nil {
			return CapacityConfig{}, errors.New("cannot encode non-retained capacity YAML")
		}
		result.NonRetainedSHA256 = capacityConfigHash(nonRetained)
		delete(server, "prefix_reuse")
	} else {
		nonRetained, err := yaml.Marshal(config)
		if err != nil {
			return CapacityConfig{}, errors.New("cannot encode non-retained capacity YAML")
		}
		result.NonRetainedSHA256 = capacityConfigHash(nonRetained)
	}
	nonTarget, err := yaml.Marshal(config)
	if err != nil {
		return CapacityConfig{}, errors.New("cannot encode non-target capacity YAML")
	}
	result.NonTargetSHA256 = capacityConfigHash(nonTarget)
	return result, nil
}

func capacityConfigHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func capacityStableConfig(raw []byte) []byte {
	return capacityLoopbackAddress.ReplaceAll(raw, []byte("loopback:PORT"))
}

var capacityLoopbackAddress = regexp.MustCompile(`(?:127\.0\.0\.1|\[::1\]):\d+`)
