package runtime

import (
	"context"
	"reflect"
	"slices"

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
	attempt.Instructions = omitUnchanged(attempt.Instructions, client.Instructions, samePromptMessage)
	attempt.Messages = omitUnchanged(attempt.Messages, client.Messages, samePromptMessage)
	attempt.Items = omitUnchanged(attempt.Items, client.Items, samePromptItem)
	return before != len(attempt.Instructions)+len(attempt.Messages)+len(attempt.Items)
}

// Only remove unchanged content with an unambiguous count. A transform may
// have added another copy; keep both copies in that case rather than guess.
func omitUnchanged[T any](attempt, client []T, equal func(T, T) bool) []T {
	if len(client) == 0 || len(attempt) == 0 {
		return attempt
	}
	out := make([]T, 0, len(attempt))
	for _, entry := range attempt {
		clientCount := countEqual(client, entry, equal)
		if clientCount == 0 || countEqual(attempt, entry, equal) != clientCount {
			out = append(out, entry)
		}
	}
	return out
}

func countEqual[T any](entries []T, target T, equal func(T, T) bool) int {
	count := 0
	for _, entry := range entries {
		if equal(entry, target) {
			count++
		}
	}
	return count
}

func samePromptMessage(a, b aipapi.Message) bool {
	if a.Role != b.Role || (a.Parts == nil) != (b.Parts == nil) || !slices.EqualFunc(a.Parts, b.Parts, samePromptPart) {
		return false
	}
	a.Parts, b.Parts = nil, nil
	return reflect.DeepEqual(a, b)
}

func samePromptPart(a, b aipapi.Part) bool {
	if a.TextBlob != nil || b.TextBlob != nil {
		if a.TextLen() != b.TextLen() || a.TextSHA256() != b.TextSHA256() {
			return false
		}
		a.Text, b.Text, a.TextBlob, b.TextBlob = "", "", nil, nil
	}
	if a.ContentBlob != nil || b.ContentBlob != nil {
		if a.ContentLen() != b.ContentLen() || a.ContentSHA256() != b.ContentSHA256() {
			return false
		}
		a.Content, b.Content, a.ContentBlob, b.ContentBlob = nil, nil, nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func samePromptItem(a, b aipapi.Item) bool {
	if a.Role != b.Role || a.Kind != b.Kind || (a.Content == nil) != (b.Content == nil) || !slices.EqualFunc(a.Content, b.Content, samePromptContent) {
		return false
	}
	a.Content, b.Content = nil, nil
	return reflect.DeepEqual(a, b)
}

func samePromptContent(a, b aipapi.ContentPart) bool {
	if a.TextBlob != nil || b.TextBlob != nil {
		if a.TextLen() != b.TextLen() || a.TextSHA256() != b.TextSHA256() {
			return false
		}
		a.Text, b.Text, a.TextBlob, b.TextBlob = "", "", nil, nil
	}
	if a.RefusalBlob != nil || b.RefusalBlob != nil {
		if a.RefusalLen() != b.RefusalLen() || a.RefusalSHA256() != b.RefusalSHA256() {
			return false
		}
		a.Refusal, b.Refusal, a.RefusalBlob, b.RefusalBlob = "", "", nil, nil
	}
	if a.FileDataBlob != nil || b.FileDataBlob != nil {
		if a.FileDataLen() != b.FileDataLen() || a.FileDataSHA256() != b.FileDataSHA256() {
			return false
		}
		a.FileData, b.FileData, a.FileDataBlob, b.FileDataBlob = "", "", nil, nil
	}
	return reflect.DeepEqual(a, b)
}
