package frontendconfig

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDecode_StatelessByDefaultKeyIsFrontendSpecific(t *testing.T) {
	t.Parallel()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(`stateless_by_default: true`), &n); err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(n, "openai-legacy"); err == nil || !strings.Contains(err.Error(), `unknown config key "stateless_by_default"`) {
		t.Fatalf("a non-Responses frontend must reject stateless_by_default, got %v", err)
	}
	cfg, err := DecodeOpenAIResponses(n, "openai-responses")
	if err != nil {
		t.Fatalf("the Responses frontend must accept stateless_by_default: %v", err)
	}
	if !cfg.StatelessByDefault {
		t.Fatal("stateless_by_default = false, want true")
	}

	var absent yaml.Node
	if err := yaml.Unmarshal([]byte(`strict_store: true`), &absent); err != nil {
		t.Fatal(err)
	}
	cfg, err = DecodeOpenAIResponses(absent, "openai-responses")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatelessByDefault {
		t.Fatal("omitted stateless_by_default must decode false (current default-store behavior preserved)")
	}
}
