package runtime

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOmitClientSystemPrompt_OnlyUnchangedClientContent(t *testing.T) {
	sys := func(text string) aipapi.Message {
		return aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(text)}}
	}
	user := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("task")}}
	assistant := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("response")}}
	developer := aipapi.Message{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("developer")}}
	proxy := sys("proxy instruction")
	ambiguous := sys("duplicated by a transform")
	annotated := sys("annotated by a transform")
	call := aipapi.Call{
		Instructions: []aipapi.Message{sys("client instruction"), ambiguous, annotated, developer},
		Messages:     []aipapi.Message{sys("inline client instruction"), user, assistant},
	}
	e := Executor{}
	e.Backends = map[string]execbackend.Backend{"agent": {OmitClientSystemPrompt: true}}
	ctx := e.captureClientSystemPrompt(t.Context(), &call)
	attempt := aipapi.CloneCall(call)
	attempt.Instructions[2].Metadata = map[string]string{"proxy": "owned"}
	annotated = attempt.Instructions[2]
	attempt.Instructions = append(attempt.Instructions, proxy, ambiguous)
	attempt.Messages = append(attempt.Messages, proxy)
	if !omitClientSystemPrompt(&attempt, clientSystemPromptFrom(ctx)) {
		t.Fatal("no client system prompt omitted")
	}
	if want := []aipapi.Message{ambiguous, annotated, developer, proxy, ambiguous}; !reflect.DeepEqual(attempt.Instructions, want) {
		t.Fatalf("instructions = %+v; want %+v", attempt.Instructions, want)
	}
	if want := []aipapi.Message{user, assistant, proxy}; !reflect.DeepEqual(attempt.Messages, want) {
		t.Fatalf("messages = %+v; want %+v", attempt.Messages, want)
	}
	if len(call.Instructions) != 4 || len(call.Messages) != 3 {
		t.Fatal("omission mutated the original call")
	}
}

func TestOmitClientSystemPrompt_OrderedItems(t *testing.T) {
	item := func(role aipapi.Role, text string) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
	}
	system := item(aipapi.RoleSystem, "client system")
	proxy := item(aipapi.RoleSystem, "proxy system")
	user := item(aipapi.RoleUser, "user task")
	assistant := item(aipapi.RoleAssistant, "assistant history")
	client := aipapi.Call{Items: []aipapi.Item{system, user, assistant}}
	e := Executor{}
	e.Backends = map[string]execbackend.Backend{"agent": {OmitClientSystemPrompt: true}}
	ctx := e.captureClientSystemPrompt(t.Context(), &client)
	attempt := aipapi.Call{Items: []aipapi.Item{proxy, system, user, assistant}}
	if !omitClientSystemPrompt(&attempt, clientSystemPromptFrom(ctx)) || !reflect.DeepEqual(attempt.Items, []aipapi.Item{proxy, user, assistant}) {
		t.Fatalf("wrong projection of ordered items: %+v", attempt.Items)
	}
}
