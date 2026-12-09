package frontendconfig

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDecode_LateReasoningIsChatCompletionsOnly(t *testing.T) {
	t.Parallel()
	node := func(src string) yaml.Node {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(src), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	cfg, err := DecodeWithLateReasoningPolicy(node("late_reasoning: keep"), "openai-legacy")
	if err != nil || cfg.LateReasoning != "keep" {
		t.Fatalf("Chat Completions must accept late_reasoning: %+v, %v", cfg, err)
	}
	if _, err := DecodeWithLateReasoningPolicy(node("late_reasoning: inline"), "openai-legacy"); err == nil {
		t.Fatal("an unknown late_reasoning value must fail decoding")
	}
	if _, err := DecodeOpenAIResponses(node("late_reasoning: keep"), "openai-responses"); err == nil || !strings.Contains(err.Error(), `unknown config key "late_reasoning"`) {
		t.Fatalf("other frontends must reject late_reasoning, got %v", err)
	}
}
