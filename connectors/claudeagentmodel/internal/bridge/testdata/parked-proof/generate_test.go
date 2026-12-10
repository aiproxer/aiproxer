package anthropic_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestGenerateParkedProofProducers(t *testing.T) {
	const schema = `{"type":"object","properties":{"file_path":{"type":"string"}},"required":["file_path"]}`
	const user = `{"role":"user","content":"read the file"}`
	const text = `{"role":"assistant","content":"let me look"}`
	const tool = `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01ABC","name":"Read","input":{"file_path":"x"}}]}`
	const inline = `{"role":"assistant","content":[{"type":"text","text":"let me look"},{"type":"tool_use","id":"toolu_01ABC","name":"Read","input":{"file_path":"x"}}]}`
	const result = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01ABC","content":"contents"}]}`
	const itemUser = `{"type":"message","role":"user","content":[{"type":"input_text","text":"read the file"}]}`
	const itemText = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"let me look"}]}`
	const itemTool = `{"type":"function_call","call_id":"toolu_01ABC","name":"Read","arguments":"{\"file_path\":\"x\"}"}`
	const itemResult = `{"type":"function_call_output","call_id":"toolu_01ABC","output":"contents"}`
	type produced struct {
		Wire       json.RawMessage
		Call       *aipapi.Call
		Invocation aipapi.Invocation
	}
	fixture := struct {
		Revision string
		Calls    map[string]produced
	}{Revision: "1607d3c55", Calls: map[string]produced{}}
	for name, messages := range map[string]string{"legacy_fresh": user, "legacy_separate": user + "," + text + "," + tool + "," + result, "legacy_inline": user + "," + inline + "," + result} {
		body := []byte(`{"model":"sonnet","max_tokens":128,"system":"keep the parked instruction","messages":[` + messages + `],"tools":[{"name":"Read","description":"read a file","input_schema":` + schema + `}]}`)
		decoded, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: "anthropic/sonnet"})
		if err != nil {
			t.Fatal(err)
		}
		if decoded.Call.HasItemAuthority() || len(decoded.Call.Instructions) != 1 {
			t.Fatalf("legacy authority: %+v", decoded.Call)
		}
		fixture.Calls[name] = produced{body, decoded.Call, decoded.Call.Invocation}
	}
	for name, items := range map[string]string{"ordered_fresh": itemUser, "ordered_continuation": itemUser + "," + itemText + "," + itemTool + "," + itemResult} {
		body := []byte(`{"model":"sonnet","instructions":"keep the parked instruction","input":[` + items + `],"tools":[{"type":"function","name":"Read","description":"read a file","parameters":` + schema + `}],"store":false}`)
		decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "anthropic/sonnet"})
		if err != nil {
			t.Fatal(err)
		}
		if !decoded.Call.HasItemAuthority() || len(decoded.Call.Instructions) != 1 {
			t.Fatalf("ordered authority: %+v", decoded.Call)
		}
		fixture.Calls[name] = produced{body, decoded.Call, decoded.Call.Invocation}
	}
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var encoded map[string]any
	if err := json.Unmarshal(raw, &encoded); err != nil {
		t.Fatal(err)
	}
	// Omit nil fields: encoding/json otherwise reloads a nil RawMessage as
	// the nonempty bytes "null", changing the tool result's authority.
	var omitNil func(any)
	omitNil = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for key, child := range value {
				if child == nil {
					delete(value, key)
				} else {
					omitNil(child)
				}
			}
		case []any:
			for _, child := range value {
				omitNil(child)
			}
		}
	}
	for _, value := range encoded["Calls"].(map[string]any) {
		omitNil(value.(map[string]any)["Call"])
	}
	out, err := json.MarshalIndent(encoded, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(os.Getenv("PARKED_FIXTURE_OUT"), append(out, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
