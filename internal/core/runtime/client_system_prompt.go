package runtime

import (
	"context"
	"reflect"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type clientSystemPromptKey struct{}

func (e *Executor) captureClientSystemPrompt(ctx context.Context, call *aipapi.Call) context.Context {
	for _, backend := range e.Backends {
		if backend.OmitClientSystemPrompt {
			prompt := aipapi.Call{
				Instructions: systemMessages(call.Instructions),
				Messages:     systemMessages(call.Messages),
			}
			for _, item := range call.Items {
				if item.Kind == aipapi.ItemKindMessage && item.Role == aipapi.RoleSystem {
					prompt.Items = append(prompt.Items, item)
				}
			}
			if len(prompt.Instructions)+len(prompt.Messages)+len(prompt.Items) != 0 {
				return context.WithValue(ctx, clientSystemPromptKey{}, aipapi.CloneCall(prompt))
			}
			break
		}
	}
	return ctx
}

func systemMessages(messages []aipapi.Message) []aipapi.Message {
	var out []aipapi.Message
	for _, message := range messages {
		if message.Role == aipapi.RoleSystem && len(message.Metadata) == 0 {
			out = append(out, message)
		}
	}
	return out
}

func clientSystemPromptFrom(ctx context.Context) aipapi.Call {
	prompt, _ := ctx.Value(clientSystemPromptKey{}).(aipapi.Call)
	return prompt
}

func omitClientSystemPrompt(attempt *aipapi.Call, client aipapi.Call) bool {
	before := len(attempt.Instructions) + len(attempt.Messages) + len(attempt.Items)
	attempt.Instructions = omitUnchanged(attempt.Instructions, client.Instructions)
	attempt.Messages = omitUnchanged(attempt.Messages, client.Messages)
	attempt.Items = omitUnchanged(attempt.Items, client.Items)
	return before != len(attempt.Instructions)+len(attempt.Messages)+len(attempt.Items)
}

// Only remove unchanged content with an unambiguous count. A transform may
// have added another copy; keep both copies in that case rather than guess.
func omitUnchanged[T any](attempt, client []T) []T {
	if len(client) == 0 || len(attempt) == 0 {
		return attempt
	}
	out := make([]T, 0, len(attempt))
	for _, entry := range attempt {
		clientCount := countEqual(client, entry)
		if clientCount == 0 || countEqual(attempt, entry) != clientCount {
			out = append(out, entry)
		}
	}
	return out
}

func countEqual[T any](entries []T, target T) int {
	count := 0
	for _, entry := range entries {
		if reflect.DeepEqual(entry, target) {
			count++
		}
	}
	return count
}
