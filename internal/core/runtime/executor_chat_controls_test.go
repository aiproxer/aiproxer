package runtime

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func envelopedNameItem(item aipapi.Item, group string, index, count int, origin aipapi.MessageOrigin, role aipapi.Role, name string) aipapi.Item {
	item.MessageEnvelope = &aipapi.MessageEnvelope{GroupID: group, Index: index, Count: count, Origin: origin, Role: role, Name: &name}
	return item
}

func textMessageItem(role aipapi.Role, text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: role, Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

func TestRequestedChatControls_itemEnvelopeNames(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{
			envelopedNameItem(textMessageItem(aipapi.RoleUser, "hello"), "message-v1:1", 0, 1, aipapi.MessageOriginMessages, aipapi.RoleUser, "alice"),
			envelopedNameItem(aipapi.Item{
				Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "bash", Output: "out"},
			}, "message-v1:2", 0, 1, aipapi.MessageOriginMessages, aipapi.RoleTool, "toolname"),
			textMessageItem(aipapi.RoleUser, "unnamed has no envelope"),
		},
	}
	fields := requestedChatControls(call)
	require.NotZero(t, fields&chatParticipantName, "enveloped participant name must be requested")
	require.NotZero(t, fields&chatToolName, "enveloped tool name must be requested")

	unnamed := aipapi.Call{Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "hello")}}
	require.Zero(t, requestedChatControls(unnamed)&(chatParticipantName|chatToolName))
}

func TestChatControlDrop_itemEnvelopeNames(t *testing.T) {
	t.Parallel()

	build := func() aipapi.Call {
		return aipapi.Call{
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
			Messages: []aipapi.Message{
				{Role: aipapi.RoleUser, Name: new("legacy"), Parts: []aipapi.Part{aipapi.TextPart("legacy hello")}},
			},
			Items: []aipapi.Item{
				envelopedNameItem(textMessageItem(aipapi.RoleDeveloper, "dev instructions"), "message-v1:dev", 0, 2, aipapi.MessageOriginMessages, aipapi.RoleDeveloper, "dev"),
				envelopedNameItem(textMessageItem(aipapi.RoleDeveloper, "more dev"), "message-v1:dev", 1, 2, aipapi.MessageOriginMessages, aipapi.RoleDeveloper, "dev"),
				envelopedNameItem(textMessageItem(aipapi.RoleUser, "hello"), "message-v1:user", 0, 1, aipapi.MessageOriginMessages, aipapi.RoleUser, "alice"),
			},
		}
	}

	t.Run("name-incapable backend drops envelope names and logs the loss", func(t *testing.T) {
		t.Parallel()
		call := build()
		originalEnvelope := call.Items[2].MessageEnvelope
		fields := requestedChatControls(call).unsupported(execbackend.GenerationControlSupport{MessageNames: false})
		require.NotZero(t, fields&chatParticipantName)

		fields.dropFrom(&call)

		for i, item := range call.Items {
			require.Nilf(t, item.MessageEnvelope.Name, "envelope name survived drop at items[%d]", i)
		}
		require.Nil(t, call.Messages[0].Name, "legacy name must drop with the same semantics")
		require.Equal(t, aipapi.RoleSystem, call.Items[0].Role, "clientChat developer item must become system when its name drops")
		require.Equal(t, aipapi.RoleSystem, call.Items[0].MessageEnvelope.Role)
		require.NotNil(t, originalEnvelope.Name, "drop must clone envelopes, not mutate the caller's")
		require.Equal(t, "alice", *originalEnvelope.Name)

		projection := generationControlProjection{chat: fields}
		require.Contains(t, projection.actualLossesForCall(call), diag.DegradedChatMessageName)
		require.Error(t, projection.reject())
	})

	t.Run("name-capable backend preserves participant envelope names", func(t *testing.T) {
		t.Parallel()
		call := build()
		fields := requestedChatControls(call).unsupported(execbackend.GenerationControlSupport{MessageNames: true})
		require.Zero(t, fields&chatParticipantName, "capable backend must not request participant name drop")

		fields.dropFrom(&call)

		require.NotNil(t, call.Items[2].MessageEnvelope.Name)
		require.Equal(t, "alice", *call.Items[2].MessageEnvelope.Name)
		require.NotNil(t, call.Messages[0].Name, "legacy participant name preserved for capable backend")
	})
}

func TestChatControls_itemEnvelopeNameRoutedToBackend(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		messageName bool
		wantName    *string
	}{
		{name: "incapable drops and logs", messageName: false},
		{name: "capable preserves", messageName: true, wantName: new("alice")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			var opened *aipapi.Call
			ex := TestExecutor()
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			require.NoError(t, err)
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			ex.Log = slog.New(slog.NewJSONHandler(&logs, nil))
			ex.Backends = map[string]execbackend.Backend{
				"target": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					ResolveGenerationControlSupport: func(_ context.Context, _ aipapi.Call, _ routing.AttemptCandidate) execbackend.GenerationControlSupport {
						return execbackend.GenerationControlSupport{MessageNames: tc.messageName}
					},
					Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						captured := call
						opened = &captured
						return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
					},
				},
			}
			name := "alice"
			call := &aipapi.Call{
				Route: aipapi.RouteIntent{Selector: "target:test-model"},
				Items: []aipapi.Item{
					{
						Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
						Content:         []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
						MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "message-v1:name", Index: 0, Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleUser, Name: &name},
					},
				},
				Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
			}

			stream, err := ex.Execute(t.Context(), call)
			require.NoError(t, err)
			_, err = aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			require.NotNil(t, opened)
			require.Len(t, opened.Messages, 1, "legacy backend must receive the projected message")
			if tc.wantName == nil {
				require.Nil(t, opened.Messages[0].Name, "enveloped name must not reach a name-incapable backend")
				require.Equal(t, 1, strings.Count(logs.String(), `"msg":"protocol_field_degraded"`), logs.String())
				require.Contains(t, logs.String(), `"field":"messages.name"`)
			} else {
				require.NotNil(t, opened.Messages[0].Name)
				require.Equal(t, *tc.wantName, *opened.Messages[0].Name)
				require.NotContains(t, logs.String(), `"field":"messages.name"`)
			}
		})
	}
}
