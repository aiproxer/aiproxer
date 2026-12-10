package openairesponses

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/prefixreuse"
)

func TestPrefixResume_MappingStateMatchesCold(t *testing.T) {
	t.Parallel()
	opts := DecodeOptions{RouteSelector: "stub:gpt-4o-mini"}
	turn1 := `{"model":"gpt-4o-mini","input":[` +
		`{"type":"function_call","call_id":"c2","name":"close_agent","namespace":"multi_agent_v1","arguments":"{}"},` +
		`{"type":"function_call","call_id":"c1","name":"read","arguments":"{}"}]}`
	_, seed, err := DecodeCreateRequestResume([]byte(turn1), opts, prefixreuse.VerifiedPrefix{})
	if err != nil {
		t.Fatalf("seed decode: %v", err)
	}
	turn2 := `{"model":"gpt-4o-mini","tools":` + responsesNSDeclForInternalTest +
		`,"input":[` +
		`{"type":"function_call","call_id":"c2","name":"close_agent","namespace":"multi_agent_v1","arguments":"{}"},` +
		`{"type":"function_call","call_id":"c1","name":"read","arguments":"{}"},` +
		`{"type":"function_call","call_id":"c4","name":"close_agent","namespace":"multi_agent_v1","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"hi"}]}`

	cold, err := DecodeCreateRequest([]byte(turn2), opts)
	if err != nil {
		t.Fatalf("cold decode: %v", err)
	}
	prefix := prefixreuse.VerifiedPrefix{Present: true, SourceCount: 4, RetainedSourceCount: len(seed), Items: seed}
	resumed, _, err := DecodeCreateRequestResume([]byte(turn2), opts, prefix)
	if err != nil {
		t.Fatalf("resume decode: %v", err)
	}
	if !reflect.DeepEqual(cold.namespaceTools, resumed.namespaceTools) {
		t.Fatalf("namespace mapping diverged:\ncold:    %+v\nresumed: %+v", cold.namespaceTools, resumed.namespaceTools)
	}
	if !reflect.DeepEqual(cold.Call.Items, resumed.Call.Items) {
		t.Fatalf("items diverged:\ncold:    %+v\nresumed: %+v", cold.Call.Items, resumed.Call.Items)
	}
}

const responsesNSDeclForInternalTest = `[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"close_agent","parameters":{"type":"object"}}]}]`
